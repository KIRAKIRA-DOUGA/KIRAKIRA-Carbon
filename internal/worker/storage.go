// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
)

const downloadChunk = 256 * 1024

// Storage downloads sources from the private bucket and uploads DASH output.
type Storage struct {
	settings     config.Settings
	sourceBucket string
	dashBucket   string
	// source and playback are nil when Rosales issues per-lease credentials.
	source   *s3.Client
	playback *s3.Client
	timeout  time.Duration
	minRate  int64
	grace    time.Duration
}

// forLease returns a copy that authenticates with the lease's temporary credentials.
// With static credentials (credentials nil) it returns s unchanged.
func (s *Storage) forLease(credentials *api.LeaseCredentials) *Storage {
	if credentials == nil {
		return s
	}
	lease := *s
	lease.source = newS3ClientWithToken(s.settings, credentials.Source.AccessKeyID, credentials.Source.SecretAccessKey, credentials.Source.SessionToken)
	lease.playback = newS3ClientWithToken(s.settings, credentials.Output.AccessKeyID, credentials.Output.SecretAccessKey, credentials.Output.SessionToken)
	return &lease
}

func newS3Client(settings config.Settings, keys config.R2Credentials) *s3.Client {
	return newS3ClientWithToken(settings, keys.AccessKey, keys.SecretKey, "")
}

func newS3ClientWithToken(settings config.Settings, accessKey, secretKey, sessionToken string) *s3.Client {
	dialer := &net.Dialer{Timeout: settings.HTTPTimeout}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   settings.HTTPTimeout,
		ResponseHeaderTimeout: settings.HTTPTimeout,
		ExpectContinueTimeout: time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return s3.New(s3.Options{
		Region:                     "auto",
		BaseEndpoint:               aws.String(settings.R2Endpoint),
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken),
		UsePathStyle:               true,
		HTTPClient:                 &http.Client{Transport: transport},
		RetryMaxAttempts:           1,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

// NewStorage builds separate clients for the read-only source and write-only DASH credentials.
func NewStorage(settings config.Settings) *Storage {
	storage := &Storage{
		settings:     settings,
		sourceBucket: settings.R2SourceBucket,
		dashBucket:   settings.R2DashBucket,
		timeout:      settings.HTTPTimeout,
		minRate:      settings.MinDownloadRate,
		grace:        settings.DownloadGrace,
	}
	if !settings.RosalesCredentials {
		storage.source = newS3Client(settings, settings.Source)
		storage.playback = newS3Client(settings, settings.Playback)
	}
	return storage
}

func storageFailure(err error, downloading bool) error {
	var response *awshttp.ResponseError
	if !errors.As(err, &response) {
		return failure("storage_unavailable", true)
	}
	status := response.HTTPStatusCode()
	code := ""
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code = apiErr.ErrorCode()
	}
	if downloading && (status == 412 || code == "PreconditionFailed") {
		return failure("source_mismatch", false)
	}
	if downloading && (code == "NoSuchKey" || code == "NotFound" || code == "404" || (code == "" && status == 404)) {
		return failure("source_not_found", false)
	}
	detail := fmt.Sprintf("HTTP %d %s", status, code)
	if status == 408 || status == 429 || status >= 500 {
		return &JobFailure{Code: "storage_unavailable", Retryable: true, Detail: detail}
	}
	return &JobFailure{Code: "storage_access", Retryable: true, Detail: detail}
}

// idleTimer cancels a context when no progress is reported for the timeout.
type idleTimer struct {
	timer *time.Timer
	limit time.Duration
}

func newIdleTimer(cancel context.CancelFunc, limit time.Duration) *idleTimer {
	return &idleTimer{time.AfterFunc(limit, cancel), limit}
}

func (t *idleTimer) touch() { t.timer.Reset(t.limit) }
func (t *idleTimer) stop()  { t.timer.Stop() }

// Download streams the source object to destination, verifying its size and ETag.
func (s *Storage) Download(job api.Job, destination string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := newIdleTimer(cancel, s.timeout)
	defer idle.stop()
	response, err := s.source.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String(s.sourceBucket),
		Key:     aws.String(job.SourceKey),
		IfMatch: aws.String(`"` + job.SourceETag + `"`),
	})
	if err != nil {
		return storageFailure(err, true)
	}
	defer response.Body.Close()
	etag, err := api.ETagValue(aws.ToString(response.ETag))
	if err != nil {
		return failure("source_mismatch", false)
	}
	if response.ContentLength == nil || *response.ContentLength != job.SourceSize || etag != job.SourceETag {
		return failure("source_mismatch", false)
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer output.Close()
	buffer := make([]byte, downloadChunk)
	var total int64
	started := time.Now()
	for {
		// A trickling connection never trips the idle timer; judge the average rate after a grace window.
		if s.minRate > 0 {
			if elapsed := time.Since(started); elapsed >= s.grace && float64(total) < float64(s.minRate)*elapsed.Seconds() {
				rate := int64(float64(total) / elapsed.Seconds())
				return &JobFailure{Code: "slow_network", Retryable: true, Detail: fmt.Sprintf("%d B/s after %ds", rate, int(elapsed.Seconds()))}
			}
		}
		if err := check(); err != nil {
			return err
		}
		idle.touch()
		// Read returns whatever arrived so the rate check runs often even on a trickling link.
		count, readErr := response.Body.Read(buffer)
		if count > 0 {
			total += int64(count)
			if total > job.SourceSize {
				return failure("source_mismatch", false)
			}
			if err := check(); err != nil {
				return err
			}
			if _, err := output.Write(buffer[:count]); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			return failure("storage_unavailable", true)
		}
	}
	if total != job.SourceSize {
		return failure("storage_unavailable", true)
	}
	if err := output.Close(); err != nil {
		return err
	}
	return check()
}

// checkedFile polls check on every read so uploads stop promptly when the lease is lost.
type checkedFile struct {
	file  *os.File
	check func() error
	idle  *idleTimer
	mu    sync.Mutex
	err   error
}

func (c *checkedFile) Read(buffer []byte) (int, error) {
	if err := c.check(); err != nil {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		return 0, err
	}
	c.idle.touch()
	return c.file.Read(buffer)
}

func (c *checkedFile) Seek(offset int64, whence int) (int64, error) {
	return c.file.Seek(offset, whence)
}

func (c *checkedFile) checkErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func contentType(name string) string {
	if strings.HasSuffix(name, ".mpd") {
		return "application/dash+xml"
	}
	return "video/mp4"
}

func (s *Storage) uploadOne(job api.Job, output, name string, check func() error) (string, error) {
	key := job.OutputPrefix + name
	path := filepath.Join(output, name)
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := newIdleTimer(cancel, s.timeout)
	defer idle.stop()
	body := &checkedFile{file: file, check: check, idle: idle}
	_, err = s.playback.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.dashBucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(info.Size()),
		ContentType:   aws.String(contentType(name)),
	}, s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
	if checkErr := body.checkErr(); checkErr != nil {
		return "", checkErr
	}
	if err != nil {
		return "", storageFailure(err, false)
	}
	return key, nil
}

// Upload uploads names from output in order and returns their object keys.
func (s *Storage) Upload(job api.Job, output string, names []string, check func() error) ([]string, error) {
	keys := make([]string, 0, len(names))
	for _, name := range names {
		if err := check(); err != nil {
			return nil, err
		}
		key, err := s.uploadOne(job, output, name, check)
		if err != nil {
			return nil, err
		}
		if err := check(); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}
