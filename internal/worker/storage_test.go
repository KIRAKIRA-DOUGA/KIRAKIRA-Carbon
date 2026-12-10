// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/testsupport"
)

type s3TestClient func(*http.Request) (*http.Response, error)

func (f s3TestClient) Do(request *http.Request) (*http.Response, error) { return f(request) }

const cosTestBucket = "carbon-cos-test-1234567890"
const cosTestRegion = "ap-singapore"

func TestCOSLeaseUsesSingleVirtualHostedBucket(t *testing.T) {
	storage := NewStorage(config.Settings{RosalesCredentials: true})
	lease, err := storage.forLease(&api.LeaseCredentials{
		COSBucket: cosTestBucket,
		COSRegion: cosTestRegion,
		Source:    api.TemporaryCredentials{AccessKeyID: "read-key", SecretAccessKey: "test", SessionToken: "read-token"},
		Output:    api.TemporaryCredentials{AccessKeyID: "write-key", SecretAccessKey: "test", SessionToken: "write-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	probe := func(key, accessKey, token string) func(*s3.Options) {
		return func(options *s3.Options) {
			options.HTTPClient = s3TestClient(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme != "https" || r.URL.Host != cosTestBucket+".cos."+cosTestRegion+".myqcloud.com" ||
					r.URL.Path != "/"+key {
					t.Errorf("request URL = %s", r.URL)
				}
				auth := r.Header.Get("Authorization")
				if !strings.Contains(auth, "Credential="+accessKey+"/") || !strings.Contains(auth, "/"+cosTestRegion+"/s3/") ||
					r.Header.Get("X-Amz-Security-Token") != token {
					t.Error("request used incorrect signing credentials")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
			})
		}
	}
	const sourceKey = "source/asset/input"
	source, err := lease.source.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(lease.sourceBucket), Key: aws.String(sourceKey),
	}, probe(sourceKey, "read-key", "read-token"))
	if err != nil {
		t.Fatal(err)
	}
	_ = source.Body.Close()
	const outputKey = "dash/asset/output.mp4"
	if _, err := lease.playback.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(lease.dashBucket), Key: aws.String(outputKey), Body: strings.NewReader("video"),
	}, probe(outputKey, "write-key", "write-token")); err != nil {
		t.Fatal(err)
	}
}

func TestCOSCredentialRefreshRejectsStorageDrift(t *testing.T) {
	for _, c := range []struct{ name, bucket, region string }{
		{"same target", cosTestBucket, cosTestRegion},
		{"bucket change", "other-bucket-1234567890", cosTestRegion},
		{"region change", cosTestBucket, "ap-hongkong"},
		{"provider change", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			storage, err := NewStorage(config.Settings{RosalesCredentials: true}).forLease(&api.LeaseCredentials{
				COSBucket: cosTestBucket, COSRegion: cosTestRegion,
				Output: api.TemporaryCredentials{Expires: time.Now().Add(time.Minute)},
			})
			if err != nil {
				t.Fatal(err)
			}
			initial := storage.playback
			expires := time.Now().Add(time.Hour)
			err = storage.refreshPlaybackCredentials(func() (*api.LeaseCredentials, error) {
				return &api.LeaseCredentials{
					COSBucket: c.bucket, COSRegion: c.region, Output: api.TemporaryCredentials{Expires: expires},
				}, nil
			}, uploadCredentialRefreshWindow)
			if c.name == "same target" {
				if err != nil || storage.playback == initial || !storage.playbackExpiry.Equal(expires) {
					t.Fatalf("refresh did not replace the credentials: %v", err)
				}
				return
			}
			var jobErr *JobFailure
			if !errors.As(err, &jobErr) || jobErr.Code != "storage_access" || jobErr.Retryable || storage.playback != initial {
				t.Fatalf("drift = %v, want permanent storage_access and existing client", err)
			}
		})
	}
}

const testUploadName = "video.mp4"

var testUploadJob = api.Job{JobID: "job", OutputPrefix: "dash/example/job/"}

func startUploadFixture(t *testing.T) (*Storage, *testsupport.S3Fixture) {
	t.Helper()
	fixture := testsupport.NewS3Fixture()
	server := httptest.NewServer(fixture.Handler())
	t.Cleanup(server.Close)
	return NewStorage(config.Settings{
		R2Endpoint: server.URL, R2DashBucket: testsupport.DashBucket, HTTPTimeout: 8 * time.Second,
		Playback: config.R2Credentials{AccessKey: testsupport.PlaybackID, SecretKey: "fixture-secret"},
	}), fixture
}

func makeLargeUpload(t *testing.T, tail []byte) string {
	t.Helper()
	dir := t.TempDir()
	file, err := os.Create(filepath.Join(dir, testUploadName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write([]byte{0xaa}); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt(tail, uploadPartSize); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMultipartUploadRetriesPartAndRefreshesCredentials(t *testing.T) {
	storage, fixture := startUploadFixture(t)
	fixture.SetTemporaryPartFailures(2, 1)
	tail := []byte("next part")
	dir := makeLargeUpload(t, tail)
	expires := time.Now().Add(time.Hour)
	for _, token := range []string{"initial", "renewed"} {
		fixture.AddGrant(token, testsupport.Grant{
			AccessKey: testsupport.PlaybackID, Bucket: testsupport.DashBucket, Prefix: testUploadJob.OutputPrefix, Expires: expires,
		})
	}
	makeCredentials := func(token string) api.TemporaryCredentials {
		return api.TemporaryCredentials{AccessKeyID: testsupport.PlaybackID, SecretAccessKey: "fixture-secret", SessionToken: token, Expires: expires}
	}
	storage.setPlaybackCredentials(makeCredentials("initial"))
	refreshes := 0
	refresh := func() (*api.LeaseCredentials, error) {
		refreshes++
		return &api.LeaseCredentials{Output: makeCredentials("renewed")}, nil
	}
	advancedClock := false
	check := func() error {
		if !advancedClock && len(fixture.MultipartCalls()) > 0 {
			// Model approaching credential expiry between creating the upload and sending a part.
			storage.playbackExpiry = time.Now().Add(9 * time.Minute)
			advancedClock = true
		}
		return nil
	}
	keys, err := storage.Upload(testUploadJob, dir, []string{testUploadName}, check, refresh)
	key := testUploadJob.OutputPrefix + testUploadName
	if err != nil || !slices.Equal(keys, []string{key}) {
		t.Fatalf("upload = %v, %v", keys, err)
	}
	if refreshes != 1 {
		t.Errorf("refreshed credentials %d times, want 1", refreshes)
	}
	want := []testsupport.MultipartCall{
		{Action: "create", Token: "initial"},
		{Action: "part", PartNumber: 1, Size: uploadPartSize, Token: "renewed"},
		{Action: "part", PartNumber: 2, Size: int64(len(tail)), Token: "renewed"},
		{Action: "part", PartNumber: 2, Size: int64(len(tail)), Token: "renewed"},
		{Action: "complete", Token: "renewed"},
	}
	calls := fixture.MultipartCalls()
	for i := range calls {
		if calls[i].Action != "part" {
			calls[i].Size = 0
		}
	}
	if !slices.Equal(calls, want) {
		t.Errorf("multipart calls = %v, want %v", calls, want)
	}
	if out, ok := fixture.Output(key); !ok || len(out.Data) != uploadPartSize+len(tail) ||
		out.ContentType != "video/mp4" || out.Data[0] != 0xaa || !bytes.Equal(out.Data[uploadPartSize:], tail) {
		t.Error("completed object did not contain both parts")
	}
}

func TestMultipartUploadAbortsOnLostLeaseDuringPart(t *testing.T) {
	storage, fixture := startUploadFixture(t)
	dir := makeLargeUpload(t, []byte{0xff})
	check := func() error {
		for _, call := range fixture.MultipartCalls() {
			if call.Action == "part" {
				return LeaseLost{}
			}
		}
		return nil
	}
	if _, err := storage.Upload(testUploadJob, dir, []string{testUploadName}, check, nil); !errors.As(err, new(LeaseLost)) {
		t.Fatalf("upload returned %v, want lease lost", err)
	}
	var actions []string
	for _, call := range fixture.MultipartCalls() {
		actions = append(actions, call.Action)
	}
	if !slices.Equal(actions, []string{"create", "part", "abort"}) {
		t.Errorf("multipart actions = %v", actions)
	}
	if _, ok := fixture.Output(testUploadJob.OutputPrefix + testUploadName); ok {
		t.Error("cancelled multipart upload produced an object")
	}
}

func TestPutObjectRewindsOnTemporaryFailure(t *testing.T) {
	storage, fixture := startUploadFixture(t)
	fixture.SetTemporaryPutFailures(1)
	dir := t.TempDir()
	body := []byte("the full DASH payload")
	if err := os.WriteFile(filepath.Join(dir, testUploadName), body, 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := storage.Upload(testUploadJob, dir, []string{testUploadName}, func() error { return nil }, nil)
	key := testUploadJob.OutputPrefix + testUploadName
	if err != nil || !slices.Equal(keys, []string{key}) {
		t.Fatalf("upload = %v, %v", keys, err)
	}
	if out, ok := fixture.Output(key); !ok || !bytes.Equal(out.Data, body) {
		t.Error("retry did not send the complete file")
	}
	if len(fixture.MultipartCalls()) != 0 {
		t.Error("small file used multipart upload")
	}
}
