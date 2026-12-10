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
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
)

const (
	downloadChunk                 = 256 * 1024
	uploadPartSize                = 64 << 20
	maxUploadSize                 = 8 << 30
	maxUploadRetries              = 3
	uploadCredentialRefreshWindow = 10 * time.Minute
)

// Storage downloads sources from the private bucket and uploads DASH output.
type Storage struct {
	settings     config.Settings
	sourceBucket string
	dashBucket   string
	cosRegion    string
	// source and playback are nil when Rosales issues per-lease credentials.
	source         *s3.Client
	playback       *s3.Client
	playbackExpiry time.Time
	timeout        time.Duration
	minRate        int64
	grace          time.Duration
}

// forLease returns a copy that authenticates with the lease's temporary credentials.
// With static credentials (credentials nil) it returns s unchanged.
func (s *Storage) forLease(credentials *api.LeaseCredentials) (*Storage, error) {
	if credentials == nil {
		return s, nil
	}
	lease := *s
	if credentials.COSRegion != "" {
		lease.cosRegion = credentials.COSRegion
		lease.sourceBucket = credentials.COSBucket
		lease.dashBucket = credentials.COSBucket
	} else if s.settings.R2Endpoint == "" || s.sourceBucket == "" || s.dashBucket == "" {
		return nil, &api.Error{Code: "missing_r2_configuration"}
	}
	lease.source = lease.newLeaseClient(credentials.Source)
	lease.setPlaybackCredentials(credentials.Output)
	return &lease, nil
}

func (s *Storage) setPlaybackCredentials(credentials api.TemporaryCredentials) {
	s.playback = s.newLeaseClient(credentials)
	s.playbackExpiry = credentials.Expires
}

func (s *Storage) newLeaseClient(keys api.TemporaryCredentials) *s3.Client {
	if s.cosRegion != "" {
		endpoint := s.settings.COSEndpoint(s.cosRegion)
		return newS3ClientAt(s.settings, endpoint, s.cosRegion, false, keys.AccessKeyID, keys.SecretAccessKey, keys.SessionToken)
	}
	return newS3ClientWithToken(s.settings, keys.AccessKeyID, keys.SecretAccessKey, keys.SessionToken)
}

func (s *Storage) refreshPlaybackCredentials(refresh func() (*api.LeaseCredentials, error), minimumTTL time.Duration) error {
	if s.playbackExpiry.IsZero() || time.Until(s.playbackExpiry) >= minimumTTL {
		return nil
	}
	if refresh == nil {
		return failure("storage_access", true)
	}
	credentials, err := refresh()
	if err != nil {
		return err
	}
	if credentials == nil {
		return LeaseLost{}
	}
	return s.updatePlaybackCredentials(credentials)
}

func (s *Storage) updatePlaybackCredentials(credentials *api.LeaseCredentials) error {
	if credentials.COSRegion != s.cosRegion || (s.cosRegion != "" && credentials.COSBucket != s.dashBucket) {
		return failure("storage_access", false)
	}
	s.setPlaybackCredentials(credentials.Output)
	return nil
}

func newS3Client(settings config.Settings, keys config.R2Credentials) *s3.Client {
	return newS3ClientWithToken(settings, keys.AccessKey, keys.SecretKey, "")
}

func newS3ClientWithToken(settings config.Settings, accessKey, secretKey, sessionToken string) *s3.Client {
	return newS3ClientAt(settings, settings.R2Endpoint, "auto", true, accessKey, secretKey, sessionToken)
}

func newS3ClientAt(settings config.Settings, endpoint, region string, pathStyle bool, accessKey, secretKey, sessionToken string) *s3.Client {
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
		Region:                     region,
		BaseEndpoint:               aws.String(endpoint),
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken),
		UsePathStyle:               pathStyle,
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

// checkedUpload polls check on every read so uploads stop promptly when the lease is lost.
type checkedUpload struct {
	stream io.ReadSeeker
	check  func() error
	idle   *idleTimer
	mu     sync.Mutex
	err    error
	done   bool
}

func (c *checkedUpload) Read(buffer []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return 0, io.EOF
	}
	if err := c.check(); err != nil {
		c.err = err
		return 0, err
	}
	c.idle.touch()
	n, err := c.stream.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

func (c *checkedUpload) Seek(offset int64, whence int) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return 0, io.ErrClosedPipe
	}
	return c.stream.Seek(offset, whence)
}

func (c *checkedUpload) finish() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A transport may keep reading after an early error response. Stop it before seeking for a retry.
	c.done = true
	return c.err
}

func contentType(name string) string {
	if strings.HasSuffix(name, ".mpd") {
		return "application/dash+xml"
	}
	return "video/mp4"
}

func temporaryUploadError(err error) bool {
	var response *awshttp.ResponseError
	if errors.As(err, &response) {
		status := response.HTTPStatusCode()
		return status == 408 || status == 429 || (status >= 500 && status < 600)
	}
	var sendErr *smithyhttp.RequestSendError
	return errors.As(err, &sendErr) || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (s *Storage) sendUploadBody(stream io.ReadSeeker, check func() error, send func(context.Context, io.ReadSeeker) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := newIdleTimer(cancel, s.timeout)
	defer idle.stop()
	body := &checkedUpload{stream: stream, check: check, idle: idle}
	err := send(ctx, body)
	if checkErr := body.finish(); checkErr != nil {
		return checkErr
	}
	return err
}

func (s *Storage) uploadBody(stream io.ReadSeeker, check, ensureCredentials func() error, send func(context.Context, io.ReadSeeker) error) error {
	for attempt := 0; ; attempt++ {
		if err := check(); err != nil {
			return err
		}
		if err := ensureCredentials(); err != nil {
			return err
		}
		if _, err := stream.Seek(0, io.SeekStart); err != nil {
			return err
		}
		err := s.sendUploadBody(stream, check, send)
		if checkErr := check(); checkErr != nil {
			return checkErr
		}
		if err == nil || !temporaryUploadError(err) || attempt == maxUploadRetries {
			return err
		}
		time.Sleep(250 * time.Millisecond << attempt)
	}
}

func (s *Storage) putObject(key, mediaType string, file *os.File, size int64, check, ensureCredentials func() error) error {
	return s.uploadBody(file, check, ensureCredentials, func(ctx context.Context, body io.ReadSeeker) error {
		_, err := s.playback.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        aws.String(s.dashBucket),
			Key:           aws.String(key),
			Body:          body,
			ContentLength: aws.Int64(size),
			ContentType:   aws.String(mediaType),
		}, s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
		return err
	})
}

func (s *Storage) uploadMultipart(job api.Job, key, mediaType string, file *os.File, size int64, check, ensureCredentials func() error) error {
	if err := ensureCredentials(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	bucket, objectKey := aws.String(s.dashBucket), aws.String(key)
	createCtx, cancelCreate := context.WithTimeout(context.Background(), s.timeout)
	created, err := s.playback.CreateMultipartUpload(createCtx, &s3.CreateMultipartUploadInput{
		Bucket: bucket, Key: objectKey, ContentType: aws.String(mediaType),
	})
	cancelCreate()
	if err != nil {
		return err
	}
	uploadID := created.UploadId
	if aws.ToString(uploadID) == "" {
		return failure("storage_unavailable", true)
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		start := time.Now()
		abortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.playback.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
			Bucket: bucket, Key: objectKey, UploadId: uploadID,
		})
		var missing *types.NoSuchUpload
		if err != nil && !errors.As(err, &missing) {
			Log("upload", "abort_failed", &job, &start)
		}
	}()

	parts := make([]types.CompletedPart, 0, (size+uploadPartSize-1)/uploadPartSize)
	for offset, partNumber := int64(0), int32(1); offset < size; offset, partNumber = offset+uploadPartSize, partNumber+1 {
		length := min(size-offset, uploadPartSize)
		reader := io.NewSectionReader(file, offset, length)
		var part *s3.UploadPartOutput
		err := s.uploadBody(reader, check, ensureCredentials, func(ctx context.Context, body io.ReadSeeker) error {
			var err error
			part, err = s.playback.UploadPart(ctx, &s3.UploadPartInput{
				Bucket: bucket, Key: objectKey, UploadId: uploadID, PartNumber: aws.Int32(partNumber),
				Body: body, ContentLength: aws.Int64(length),
			}, s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
			return err
		})
		if err != nil {
			return err
		}
		if aws.ToString(part.ETag) == "" {
			return failure("storage_unavailable", true)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(partNumber), ETag: part.ETag})
	}
	if err := check(); err != nil {
		return err
	}
	if err := ensureCredentials(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	completeCtx, cancelComplete := context.WithTimeout(context.Background(), s.timeout)
	defer cancelComplete()
	_, err = s.playback.CompleteMultipartUpload(completeCtx, &s3.CompleteMultipartUploadInput{
		Bucket: bucket, Key: objectKey, UploadId: uploadID, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if checkErr := check(); checkErr != nil {
		return checkErr
	}
	completed = err == nil
	return err
}

func (s *Storage) uploadOne(job api.Job, output, name string, check func() error, refresh func() (*api.LeaseCredentials, error)) (string, error) {
	key := job.OutputPrefix + name
	file, err := os.Open(filepath.Join(output, name))
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	minimumTTL := s.timeout
	if size >= uploadPartSize {
		minimumTTL = uploadCredentialRefreshWindow
	}
	ensureCredentials := func() error { return s.refreshPlaybackCredentials(refresh, minimumTTL) }
	switch {
	case size > maxUploadSize:
		return "", failure("output_too_large", false)
	case size >= uploadPartSize:
		err = s.uploadMultipart(job, key, contentType(name), file, size, check, ensureCredentials)
	default:
		err = s.putObject(key, contentType(name), file, size, check, ensureCredentials)
	}
	if err != nil {
		var operationErr *smithy.OperationError
		if errors.As(err, &operationErr) {
			return "", storageFailure(err, false)
		}
		return "", err
	}
	return key, nil
}

// Upload uploads names from output in order and returns their object keys.
func (s *Storage) Upload(job api.Job, output string, names []string, check func() error, refresh func() (*api.LeaseCredentials, error)) ([]string, error) {
	keys := make([]string, 0, len(names))
	for _, name := range names {
		if err := check(); err != nil {
			return nil, err
		}
		key, err := s.uploadOne(job, output, name, check, refresh)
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
