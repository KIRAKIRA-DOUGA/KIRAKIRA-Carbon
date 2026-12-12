package acceptance

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/testsupport"
)

const tempAccessKey = "carbon-temp-access"

func randomSecret(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// issuer emulates Rosales: per lease it registers a read grant for the source object and a
// write grant for the output prefix. sourceTTL < 0 issues an already expired source credential.
type issuer struct {
	storage   *testsupport.S3Fixture
	sourceTTL time.Duration
	secrets   []string
}

func (i *issuer) issue(lease map[string]any) map[string]any {
	grant := func(g testsupport.Grant, ttl time.Duration) map[string]any {
		secret, token := randomSecret("tmp-secret-"), randomSecret("tmp-token-")
		i.secrets = append(i.secrets, secret, token)
		g.AccessKey, g.Expires = tempAccessKey, time.Now().Add(ttl)
		i.storage.AddGrant(token, g)
		return map[string]any{
			"accessKeyId": tempAccessKey, "secretAccessKey": secret, "sessionToken": token,
			"expiresAt": g.Expires.UnixMilli(),
		}
	}
	sourceTTL := i.sourceTTL
	if sourceTTL == 0 {
		sourceTTL = time.Minute
	}
	return map[string]any{
		"source": grant(testsupport.Grant{Bucket: testsupport.SourceBucket, Object: str(lease["sourceKey"])}, sourceTTL),
		"output": grant(testsupport.Grant{Bucket: testsupport.DashBucket, Prefix: str(lease["outputPrefix"])}, time.Minute),
	}
}

// rosalesCredentials removes the long-lived R2 keys from the worker environment.
var rosalesCredentials = map[string]string{
	"CARBON_R2_CREDENTIALS":         "rosales",
	"R2_SOURCE_ACCESS_KEY_ID":       "",
	"R2_SOURCE_SECRET_ACCESS_KEY":   "",
	"R2_PLAYBACK_ACCESS_KEY_ID":     "",
	"R2_PLAYBACK_SECRET_ACCESS_KEY": "",
}

func withOverrides(base map[string]string, extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func assertNoSecrets(t *testing.T, w *worker, secrets []string) {
	t.Helper()
	w.assertCredentialsRedacted()
	log := w.Log()
	for _, secret := range append(secrets, "Bearer ", "X-Amz-Security-Token", "X-Amz-Credential") {
		if strings.Contains(log, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
}

func TestSharedDecodeWithSeparateCredentials(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("joint.mp4", sampleOptions{size: "1920x1080", rate: 4, seconds: 2, audio: true})
	const key = "source/shared-upload"
	storage := testsupport.NewS3Fixture()
	storage.SetSource(key, data)
	grants := &issuer{storage: storage}
	var jobs []map[string]any
	for _, tier := range []string{"540p", "720p", "1080p"} {
		jobs = append(jobs, makeJob(tier, tier, key, data, nil))
	}
	queue := newQueue(t, jobs, testsupport.QueueOptions{Issuer: grants.issue})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	w := s.worker(jobsURL, s3URL, "", rosalesCredentials)
	w.expectExit(0, 90*time.Second)
	s.waitForCleanup(w)
	events := queue.Events()
	results := committed(events)
	if len(storage.Downloads()) != 1 || count(events, "credentials_issued") != 4 || len(results) != 3 || strings.Contains(w.Log(), "single_fallback") {
		t.Fatalf("expected one download and three independent uploads: %s", w.Log())
	}
	for tier, result := range results {
		profile, ok := media.Profile(tier)
		if !ok {
			t.Fatalf("unexpected tier %q", tier)
		}
		assertReady(t, result.Job, result.Result, storage, readyOptions{audio: tier == media.BaseTier, shortEdge: profile.ShortEdge})
	}
	assertNoSecrets(t, w, grants.secrets)

	// Choose a disk cap between the largest single output and the batch total.
	// This forces the real worker to discard the batch and retry on cached input.
	largest, total := 0, 0
	for _, result := range results {
		size := 0
		for _, name := range storage.Uploads() {
			if strings.HasPrefix(name, str(result.Job["outputPrefix"])) {
				file, _ := storage.Output(name)
				size += len(file.Data)
			}
		}
		largest = max(largest, size)
		total += size
	}
	retry := newQueue(t, jobs, testsupport.QueueOptions{Issuer: grants.issue})
	retryURL, _ := serve(t, retry.Handler())
	limited := s.worker(retryURL, s3URL, "fallback", withOverrides(rosalesCredentials, map[string]string{
		"CARBON_MAX_OUTPUT_BYTES": strconv.Itoa((largest + total) / 2),
	}))
	limited.expectExit(0, 90*time.Second)
	s.waitForCleanup(limited)
	retried := committed(retry.Events())
	if !strings.Contains(limited.Log(), "single_fallback") || len(storage.Downloads()) != 2 || len(retried) != 3 {
		t.Fatalf("expected single-tier fallback on cached source: %s", limited.Log())
	}
	for tier, result := range retried {
		if result.Result["status"] != "ready" {
			t.Errorf("%s fallback failed: %v", tier, result.Result)
		}
	}
}

func TestTemporaryCredentialsProduceReadyWithoutStaticKeys(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("audio.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 7.25, audio: true})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/temp-upload", data)
	grants := &issuer{storage: storage}
	queue := newQueue(t, []map[string]any{makeJob("temp", "540p", "source/temp-upload", data, nil)},
		testsupport.QueueOptions{Issuer: grants.issue, FailResultsAfterCommit: 1})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", withOverrides(rosalesCredentials, map[string]string{"CARBON_MAX_JOBS": "1"}))
	w.expectExit(0, 60*time.Second)
	s.waitForCleanup(w)
	events := queue.Events()
	if n := count(events, "credentials_issued"); n != 2 {
		t.Errorf("credentials issued %d times, want 2 (download and upload)", n)
	}
	commits := ofKind(events, "result_committed")
	if len(commits) != 1 {
		t.Fatalf("got %d commits, want 1\n%s", len(commits), w.Log())
	}
	assertReady(t, commits[0].Job, commits[0].Result, storage, readyOptions{audio: true, multiSegment: true})
	// The lost response is replayed with the identical payload and accepted idempotently.
	if count(events, "result_replayed") != 1 {
		t.Errorf("result was not replayed idempotently: %v", events)
	}
	assertNoSecrets(t, w, grants.secrets)
}

func TestExpiredSourceCredentialIsRetryableStorageFailure(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/expired-upload", data)
	grants := &issuer{storage: storage, sourceTTL: -time.Second}
	queue := newQueue(t, []map[string]any{makeJob("expired", "540p", "source/expired-upload", data, nil)},
		testsupport.QueueOptions{Issuer: grants.issue})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", withOverrides(rosalesCredentials, map[string]string{"CARBON_MAX_JOBS": "1"}))
	w.expectExit(0, 30*time.Second)
	s.waitForCleanup(w)
	commits := ofKind(queue.Events(), "result_committed")
	if len(commits) != 1 || commits[0].Result["status"] != "failed" ||
		!jsonEqualMap(commits[0].Result["error"], failure("storage_access", true)) {
		t.Fatalf("result = %v, want failed storage_access retryable", commits)
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
	assertNoSecrets(t, w, grants.secrets)
}

func TestFailedUploadNeverReportsReady(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/put-upload", data)
	storage.SetFailPutCount(1)
	grants := &issuer{storage: storage}
	queue := newQueue(t, []map[string]any{makeJob("put", "540p", "source/put-upload", data, nil)},
		testsupport.QueueOptions{Issuer: grants.issue})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", withOverrides(rosalesCredentials, map[string]string{"CARBON_MAX_JOBS": "1"}))
	w.expectExit(0, 30*time.Second)
	commits := ofKind(queue.Events(), "result_committed")
	if len(commits) != 1 || commits[0].Result["status"] != "failed" ||
		!jsonEqualMap(commits[0].Result["error"], failure("storage_access", true)) {
		t.Fatalf("result = %v, want failed storage_access retryable", commits)
	}
}

func TestSlowDownloadRequeuesJobAndRejectsNode(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "1280x720", rate: 30, seconds: 4})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/slow-upload", data)
	storage.SetThrottle(20 * 1024) // 20 KB/s, far below the 1 MB/s floor
	queue := newQueue(t, []map[string]any{makeJob("slow", "540p", "source/slow-upload", data, nil)}, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	rejected := make(chan string, 1)
	rejectURL, _ := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case rejected <- r.Header.Get("Metadata"):
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	w := s.worker(jobsURL, s3URL, "", map[string]string{
		"CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND": strconv.Itoa(1 << 20),
		"CARBON_DOWNLOAD_GRACE_SECONDS":        "1",
		"CARBON_NODE_REJECT_URL":               rejectURL + "/v1/reallocate",
	})
	w.expectExit(4, 30*time.Second)
	s.waitForCleanup(w)
	commits := ofKind(queue.Events(), "result_committed")
	if len(commits) != 1 || !jsonEqualMap(commits[0].Result["error"], failure("slow_network", true)) {
		t.Fatalf("result = %v, want failed slow_network retryable", commits)
	}
	if _, ok := queue.QueuedAfter("slow"); !ok {
		t.Error("slow job was not requeued for another node")
	}
	select {
	case header := <-rejected:
		if header != "true" {
			t.Errorf("reallocate request Metadata header = %q", header)
		}
	default:
		t.Error("node was not asked to reallocate")
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
}

func TestStaticKeysRejectedInRosalesCredentialMode(t *testing.T) {
	s := newSuite(t)
	queue := newQueue(t, nil, testsupport.QueueOptions{})
	storage := testsupport.NewS3Fixture()
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	w := s.worker(jobsURL, s3URL, "", map[string]string{"CARBON_R2_CREDENTIALS": "rosales"})
	w.expectExit(1, 15*time.Second)
	if calls := queue.Calls(); len(calls) != 0 {
		t.Fatalf("worker with long-lived keys contacted Rosales: %v", calls)
	}
}

func TestRequiredNVENCFailsFastBeforeClaim(t *testing.T) {
	s := newSuite(t)
	if err := media.ProbeEncoder(media.VideoEncoding{Encoder: media.EncoderNVENCAV1}, s.work, 30*time.Second); err == nil {
		t.Skip("this host has a working av1_nvenc; the no-GPU path cannot be exercised here")
	}
	queue := newQueue(t, nil, testsupport.QueueOptions{})
	storage := testsupport.NewS3Fixture()
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	start := time.Now()
	w := s.worker(jobsURL, s3URL, "", map[string]string{
		"CARBON_VIDEO_ENCODER": media.EncoderNVENCAV1, "CARBON_REQUIRE_NVENC": "true",
	})
	w.expectExit(3, 60*time.Second)
	if calls := queue.Calls(); len(calls) != 0 {
		t.Fatalf("worker without NVENC claimed work: %v", calls)
	}
	found := false
	for _, record := range w.records() {
		if record["stage"] == "startup" && record["outcome"] == "failed" && record["code"] == "nvenc_unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing structured startup failure\n%s", w.Log())
	}
	t.Logf("failed fast in %v", time.Since(start))
	s.waitForCleanup(w)
}

func TestRequireNVENCRejectsCPUEncoder(t *testing.T) {
	s := newSuite(t)
	queue := newQueue(t, nil, testsupport.QueueOptions{})
	storage := testsupport.NewS3Fixture()
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	w := s.worker(jobsURL, s3URL, "", map[string]string{"CARBON_REQUIRE_NVENC": "true"})
	w.expectExit(1, 15*time.Second)
	if calls := queue.Calls(); len(calls) != 0 {
		t.Fatalf("silent CPU fallback: worker claimed with libsvtav1: %v", calls)
	}
}

// TestNVENCDashAndLeaseLoss runs only on a host with a working av1_nvenc (CARBON_TEST_NVENC=1),
// for example inside the GPU image: it checks real NVENC AV1 DASH integrity and that a lost
// lease kills the hardware encode without uploading.
func TestNVENCDashAndLeaseLoss(t *testing.T) {
	if os.Getenv("CARBON_TEST_NVENC") != "1" {
		t.Skip("set CARBON_TEST_NVENC=1 on an NVENC AV1 host")
	}
	s := newSuite(t)
	nvenc := map[string]string{"CARBON_VIDEO_ENCODER": media.EncoderNVENCAV1, "CARBON_REQUIRE_NVENC": "true"}
	audio := s.makeSample("audio.mp4", sampleOptions{size: "1920x1080", rate: 30, seconds: 7.25, audio: true})
	long := s.makeSample("long.mp4", sampleOptions{size: "1920x1080", rate: 60, seconds: 40})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/nvenc-a", audio)
	storage.SetSource("source/nvenc-b", long)

	queue := newQueue(t, []map[string]any{
		makeJob("base", "540p", "source/nvenc-a", audio, nil),
		makeJob("hd", "1080p", "source/nvenc-a", audio, nil),
	}, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	w := s.worker(jobsURL, s3URL, "ready", nvenc)
	w.expectExit(0, 120*time.Second)
	results := committed(queue.Events())
	assertReady(t, results["base"].Job, results["base"].Result, storage, readyOptions{audio: true, multiSegment: true, shortEdge: 540})
	assertReady(t, results["hd"].Job, results["hd"].Result, storage, readyOptions{shortEdge: 1080})

	lost := newQueue(t, []map[string]any{makeJob("lost", "1080p", "source/nvenc-b", long, nil)}, testsupport.QueueOptions{})
	lostURL, _ := serve(t, lost.Handler())
	before := len(storage.Uploads())
	w = s.worker(lostURL, s3URL, "lost", nvenc)
	s.waitForEvents(lost, func(records []testsupport.Event) bool { return count(records, "renewed") > 0 }, w, 0)
	if err := lost.Expire("lost", false); err != nil {
		t.Fatal(err)
	}
	s.waitForEvents(lost, func(records []testsupport.Event) bool { return count(records, "renew_rejected") > 0 }, w, 0)
	s.waitForCleanup(w)
	if len(storage.Uploads()) != before {
		t.Error("stale lease uploaded output")
	}
	for _, e := range lost.Events() {
		if strings.HasPrefix(e.Kind, "result") {
			t.Errorf("stale lease reported %s", e.Kind)
		}
	}
}

func jsonEqualMap(a any, b map[string]any) bool {
	m, ok := a.(map[string]any)
	if !ok || len(m) != len(b) {
		return false
	}
	for k, v := range b {
		if m[k] != v {
			return false
		}
	}
	return true
}
