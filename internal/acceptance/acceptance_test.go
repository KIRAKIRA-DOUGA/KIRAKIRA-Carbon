// Package acceptance holds Carbon's black-box acceptance tests. Each test runs the compiled
// worker (./cmd/carbon) as a subprocess against the in-memory Job API and S3
// fixtures from internal/testsupport, with real FFmpeg encodes.
//
// Run with: go test ./internal/acceptance -timeout 30m -v
package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/testsupport"
)

const (
	token          = "carbon-local-acceptance-token-0000"
	sourceSecret   = "carbon-local-source-secret"
	playbackSecret = "carbon-local-playback-secret"
	mpdNS          = "urn:mpeg:dash:schema:mpd:2011"
	baseTier       = "540p"
)

var workerBinary string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "go env GOMOD: %v\n", err)
		return 1
	}
	root := filepath.Dir(strings.TrimSpace(string(gomod)))
	dir, err := os.MkdirTemp("", "carbon-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	name := "carbon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	workerBinary = filepath.Join(dir, name)
	build := exec.Command("go", "build", "-o", workerBinary, "./cmd/carbon")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building worker: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// ---------------------------------------------------------------------------
// Fixtures

type suite struct {
	t    *testing.T
	root string
	work string
}

func newSuite(t *testing.T) *suite {
	t.Helper()
	root, err := os.MkdirTemp("", "carbon-acceptance-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(root) })
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	return &suite{t: t, root: root, work: work}
}

// removeAll retries briefly because Windows may hold handles of a process
// that has just been killed.
func removeAll(path string) {
	for range 50 {
		if err := os.RemoveAll(path); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type sampleOptions struct {
	size    string
	rate    int
	seconds float64
	audio   bool
	sar     string
}

func (s *suite) makeSample(name string, o sampleOptions) []byte {
	s.t.Helper()
	path := filepath.Join(s.root, name)
	seconds := strconv.FormatFloat(o.seconds, 'f', -1, 64)
	args := []string{
		"-hide_banner", "-v", "error", "-nostdin", "-f", "lavfi",
		"-i", fmt.Sprintf("testsrc2=size=%s:rate=%d:duration=%s", o.size, o.rate, seconds),
	}
	if o.audio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+seconds)
	}
	if o.sar != "" {
		args = append(args, "-vf", "setsar="+o.sar)
	}
	args = append(args, "-c:v", "mpeg4", "-q:v", "5")
	if o.audio {
		args = append(args, "-c:a", "aac", "-shortest")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
		s.t.Fatalf("ffmpeg sample: %v\n%s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.t.Fatal(err)
	}
	return data
}

func makeJob(jobID, tier, key string, data []byte, overrides map[string]any) map[string]any {
	assetID := strings.Repeat("a", 32)
	job := map[string]any{
		"jobId":        jobID,
		"assetId":      assetID,
		"tier":         tier,
		"sourceKey":    key,
		"sourceSize":   len(data),
		"sourceEtag":   testsupport.ETag(data),
		"outputPrefix": fmt.Sprintf("dash/%s/%s/%s/", assetID, strings.Repeat("b", 32), tier),
	}
	for k, v := range overrides {
		job[k] = v
	}
	return job
}

func newQueue(t *testing.T, jobs []map[string]any, opts testsupport.QueueOptions) *testsupport.JobQueue {
	t.Helper()
	queue, err := testsupport.NewJobQueue(jobs, token, opts)
	if err != nil {
		t.Fatal(err)
	}
	return queue
}

func serve(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	url, shutdown, err := testsupport.RunningServer(handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shutdown)
	return url, shutdown
}

func post(t *testing.T, baseURL, action string, body any, bearer string) int {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+testsupport.Route+"/"+action, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+bearer)
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

// ---------------------------------------------------------------------------
// Worker subprocess

type worker struct {
	t       *testing.T
	cmd     *exec.Cmd
	logfile string
	done    chan struct{}
	err     error
}

func (s *suite) worker(jobsURL, s3URL, name string, overrides map[string]string) *worker {
	s.t.Helper()
	if name == "" {
		name = "worker"
	}
	env := map[string]string{
		"NO_PROXY":                      "127.0.0.1,localhost",
		"no_proxy":                      "127.0.0.1,localhost",
		"ROSALES_BASE_URL":              jobsURL,
		"ROSALES_WORKER_TOKEN":          token,
		"R2_ENDPOINT_URL":               s3URL,
		"R2_SOURCE_BUCKET":              testsupport.SourceBucket,
		"R2_DASH_BUCKET":                testsupport.DashBucket,
		"R2_SOURCE_ACCESS_KEY_ID":       testsupport.SourceID,
		"R2_SOURCE_SECRET_ACCESS_KEY":   sourceSecret,
		"R2_PLAYBACK_ACCESS_KEY_ID":     testsupport.PlaybackID,
		"R2_PLAYBACK_SECRET_ACCESS_KEY": playbackSecret,
		"CARBON_ALLOW_LOCAL_HTTP":       "true",
		"CARBON_COS_ENDPOINT_TEMPLATE":  "",
		"CARBON_R2_CREDENTIALS":         "static",
		"VIDEO_UPLOAD_STORAGE_PROVIDER": "",
		"CARBON_WORK_DIR":               s.work,
		"CARBON_MAX_SOURCE_BYTES":       strconv.Itoa(64 * 1024 * 1024),
		"CARBON_MAX_OUTPUT_BYTES":       strconv.Itoa(64 * 1024 * 1024),
		"CARBON_MIN_FREE_BYTES":         strconv.Itoa(1024 * 1024),
		"CARBON_MAX_SOURCE_SECONDS":     "60",
		"CARBON_MAX_JOB_SECONDS":        "90",
		"CARBON_MAX_JOBS":               "",
		"CARBON_TIER":                   "",
		"CARBON_IDLE_POLL_SECONDS":      "0",
		"CARBON_SKIP_STARTUP_PROBE":     "false",
		"CARBON_RENEW_SECONDS":          "0.2",
		"CARBON_HTTP_TIMEOUT_SECONDS":   "5",
	}
	for k, v := range overrides {
		env[k] = v
	}
	environ := os.Environ()
	// Deterministic order; exec deduplicates keys, keeping the last value.
	for _, k := range slices.Sorted(maps.Keys(env)) {
		environ = append(environ, k+"="+env[k])
	}
	logfile := filepath.Join(s.root, name+".log")
	log, err := os.Create(logfile)
	if err != nil {
		s.t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(workerBinary)
	cmd.Env = environ
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = workerSysProcAttr()
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	w := &worker{t: s.t, cmd: cmd, logfile: logfile, done: make(chan struct{})}
	go func() {
		w.err = cmd.Wait()
		close(w.done)
	}()
	s.t.Cleanup(w.Kill)
	return w
}

func (w *worker) exited() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// Kill terminates the worker if it is still running and waits for it.
func (w *worker) Kill() {
	if !w.exited() {
		_ = w.cmd.Process.Kill()
	}
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		w.t.Errorf("worker did not exit after kill")
	}
}

// Wait waits for the worker to exit and returns its exit code; it fails the
// test with the log when the timeout expires.
func (w *worker) Wait(timeout time.Duration) int {
	w.t.Helper()
	select {
	case <-w.done:
	case <-time.After(timeout):
		w.t.Fatalf("worker still running after %v\n%s", timeout, w.Log())
	}
	var exit *exec.ExitError
	if errors.As(w.err, &exit) {
		return exit.ExitCode()
	}
	if w.err != nil {
		w.t.Fatalf("worker wait: %v", w.err)
	}
	return 0
}

func (w *worker) expectExit(code int, timeout time.Duration) {
	w.t.Helper()
	if got := w.Wait(timeout); got != code {
		w.t.Fatalf("worker exit code = %d, want %d\n%s", got, code, w.Log())
	}
}

func (w *worker) Log() string {
	data, _ := os.ReadFile(w.logfile)
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

func (w *worker) tail(n int) string {
	lines := strings.Split(strings.TrimRight(w.Log(), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// records parses every log line as a JSON object, like the Python suite.
func (w *worker) records() []map[string]any {
	w.t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(w.Log(), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.UseNumber()
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			w.t.Fatalf("non-JSON log line %q: %v", line, err)
		}
		out = append(out, record)
	}
	return out
}

func (w *worker) assertCredentialsRedacted() {
	w.t.Helper()
	log := w.Log()
	for _, secret := range []string{token, sourceSecret, playbackSecret, "X-Amz-Signature"} {
		if strings.Contains(log, secret) {
			w.t.Errorf("log contains %q", secret)
		}
	}
}

func (s *suite) waitForEvents(queue *testsupport.JobQueue, predicate func([]testsupport.Event) bool,
	w *worker, timeout time.Duration) []testsupport.Event {
	s.t.Helper()
	if timeout == 0 {
		timeout = 35 * time.Second
	}
	events := queue.WaitFor(predicate, timeout)
	if events == nil {
		s.t.Fatalf("missing Job API event\n%s", w.tail(20))
	}
	return events
}

func (s *suite) taskDirs() []string {
	entries, err := os.ReadDir(s.work)
	if err != nil {
		s.t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs
}

func (s *suite) waitForCleanup(w *worker) {
	s.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for len(s.taskDirs()) > 0 {
		if time.Now().After(deadline) {
			s.t.Fatalf("task directory still present %v\n%s", s.taskDirs(), w.Log())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Event helpers

func count(events []testsupport.Event, kind string) int {
	n := 0
	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func ofKind(events []testsupport.Event, kind string) []testsupport.Event {
	var out []testsupport.Event
	for _, e := range events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func claimedIDs(events []testsupport.Event) []string {
	var ids []string
	for _, e := range ofKind(events, "claimed") {
		ids = append(ids, e.Job["jobId"].(string))
	}
	return ids
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// ---------------------------------------------------------------------------
// MPD parsing

type xmlNode struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Children []xmlNode  `xml:",any"`
	Text     string     `xml:",chardata"`
}

func (n *xmlNode) is(local string) bool {
	return n.XMLName.Space == mpdNS && n.XMLName.Local == local
}

func (n *xmlNode) attr(name string) (string, bool) {
	for _, a := range n.Attrs {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

func (n *xmlNode) find(local string) *xmlNode {
	for i := range n.Children {
		if n.Children[i].is(local) {
			return &n.Children[i]
		}
	}
	return nil
}

func (n *xmlNode) findAll(local string) []*xmlNode {
	var out []*xmlNode
	for i := range n.Children {
		if n.Children[i].is(local) {
			out = append(out, &n.Children[i])
		}
	}
	return out
}

// iter returns n and all its descendants named local, in document order.
func (n *xmlNode) iter(local string) []*xmlNode {
	var out []*xmlNode
	if n.is(local) {
		out = append(out, n)
	}
	for i := range n.Children {
		out = append(out, n.Children[i].iter(local)...)
	}
	return out
}

func requireAttr(t *testing.T, n *xmlNode, name string) string {
	t.Helper()
	value, ok := n.attr(name)
	if !ok {
		t.Fatalf("<%s> lacks attribute %q", n.XMLName.Local, name)
	}
	return value
}

func requireInt(t *testing.T, n *xmlNode, name string) int {
	t.Helper()
	value, err := strconv.Atoi(requireAttr(t, n, name))
	if err != nil {
		t.Fatalf("<%s %s>: %v", n.XMLName.Local, name, err)
	}
	return value
}

func parseRange(t *testing.T, value string) (int, int) {
	t.Helper()
	a, b, ok := strings.Cut(value, "-")
	start, err1 := strconv.Atoi(a)
	end, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil {
		t.Fatalf("invalid byte range %q", value)
	}
	return start, end
}

func slice(data []byte, start, end int) []byte {
	start = min(max(start, 0), len(data))
	end = min(max(end, start), len(data))
	return data[start:end]
}

// ---------------------------------------------------------------------------
// assert_ready

type readyOptions struct {
	audio        bool
	multiSegment bool
	shortEdge    int
}

func sortedEqual(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func assertReady(t *testing.T, job, result map[string]any, storage *testsupport.S3Fixture, o readyOptions) {
	t.Helper()
	if result["status"] != "ready" {
		t.Fatalf("status = %v, want ready (result %v)", result["status"], result)
	}
	tier := str(job["tier"])
	prefix := str(job["outputPrefix"])
	manifestKey := prefix + "manifest-" + tier + ".mpd"
	if result["manifestKey"] != manifestKey {
		t.Fatalf("manifestKey = %v, want %s", result["manifestKey"], manifestKey)
	}
	manifest, ok := storage.Output(manifestKey)
	if !ok {
		t.Fatalf("manifest %s was not uploaded", manifestKey)
	}
	if manifest.ContentType != "application/dash+xml" {
		t.Errorf("manifest Content-Type = %q", manifest.ContentType)
	}
	var mpd xmlNode
	if err := xml.Unmarshal(manifest.Data, &mpd); err != nil {
		t.Fatalf("parsing MPD: %v\n%s", err, manifest.Data)
	}
	if !mpd.is("MPD") {
		t.Fatalf("root element = %v", mpd.XMLName)
	}
	if typ, _ := mpd.attr("type"); typ != "static" {
		t.Errorf("MPD type = %q, want static", typ)
	}
	if templates := mpd.iter("SegmentTemplate"); len(templates) > 0 {
		t.Errorf("MPD contains %d SegmentTemplate elements", len(templates))
	}
	representations := mpd.iter("Representation")
	want := 1
	if o.audio {
		want = 2
	}
	if len(representations) != want {
		t.Fatalf("got %d representations, want %d\n%s", len(representations), want, manifest.Data)
	}
	expected := []string{manifestKey}
	for _, rep := range representations {
		repID := requireAttr(t, rep, "id")
		codec := requireAttr(t, rep, "codecs")
		video := repID == tier
		index := 1
		if video {
			index = 0
			if !strings.HasPrefix(codec, "av01") {
				t.Errorf("video codec = %q", codec)
			}
			short := min(requireInt(t, rep, "width"), requireInt(t, rep, "height"))
			wantShort := o.shortEdge
			if wantShort == 0 {
				wantShort = map[string]int{"540p": 176, "720p": 720, "1080p": 1080}[tier]
			}
			if short != wantShort {
				t.Errorf("video short edge = %d, want %d", short, wantShort)
			}
		} else {
			if repID != "audio" {
				t.Errorf("representation id = %q, want audio", repID)
			}
			if strings.ToLower(codec) != "opus" {
				t.Errorf("audio codec = %q", codec)
			}
		}
		baseURL := rep.find("BaseURL")
		if baseURL == nil {
			t.Fatalf("representation %s lacks BaseURL", repID)
		}
		wantName := fmt.Sprintf("media-%s-%d.mp4", tier, index)
		if baseURL.Text != wantName {
			t.Fatalf("BaseURL = %q, want %q", baseURL.Text, wantName)
		}
		key := prefix + baseURL.Text
		media, ok := storage.Output(key)
		if !ok {
			t.Fatalf("media %s was not uploaded", key)
		}
		if media.ContentType != "video/mp4" {
			t.Errorf("%s Content-Type = %q", key, media.ContentType)
		}
		expected = append(expected, key)
		data := media.Data
		segmentList := rep.find("SegmentList")
		if segmentList == nil {
			t.Fatalf("representation %s lacks SegmentList", repID)
		}
		initialization := segmentList.find("Initialization")
		if initialization == nil {
			t.Fatalf("SegmentList of %s lacks Initialization", repID)
		}
		initStart, initEnd := parseRange(t, requireAttr(t, initialization, "range"))
		if initStart != 0 {
			t.Errorf("Initialization range starts at %d", initStart)
		}
		init := slice(data, 0, initEnd+1)
		if string(slice(init, 4, 8)) != "ftyp" {
			t.Errorf("%s init does not start with ftyp", key)
		}
		if !bytes.Contains(init, []byte("moov")) {
			t.Errorf("%s init lacks moov", key)
		}
		fourcc := "Opus"
		if video {
			fourcc = "av01"
		}
		if !bytes.Contains(init, []byte(fourcc)) {
			t.Errorf("%s init lacks %s", key, fourcc)
		}
		entries := segmentList.findAll("SegmentURL")
		if _, ok := segmentList.attr("duration"); ok {
			t.Errorf("%s SegmentList keeps a nominal duration", key)
		}
		timeline := segmentList.find("SegmentTimeline")
		if timeline == nil {
			t.Fatalf("%s SegmentList lacks SegmentTimeline", key)
		}
		timescale := requireInt(t, segmentList, "timescale")
		var durations []int
		for _, s := range timeline.findAll("S") {
			d := requireInt(t, s, "d")
			repeat := 0
			if _, ok := s.attr("r"); ok {
				repeat = requireInt(t, s, "r")
			}
			for range repeat + 1 {
				durations = append(durations, d)
			}
		}
		if len(durations) != len(entries) {
			t.Errorf("%s timeline has %d segments, ranges have %d", key, len(durations), len(entries))
		}
		if video && o.multiSegment && len(durations) > 0 {
			// The first cut lands on the forced keyframe at six seconds.
			if got := float64(durations[0]) / float64(timescale); got < 5.9 || got > 6.1 {
				t.Errorf("first segment lasts %.3fs, want about 6s", got)
			}
		}
		position := initEnd + 1
		for _, entry := range entries {
			start, end := parseRange(t, requireAttr(t, entry, "mediaRange"))
			if start != position {
				t.Errorf("%s mediaRange starts at %d, want %d", key, start, position)
			}
			if string(slice(data, start+4, start+8)) != "moof" {
				t.Errorf("%s segment at %d does not start with moof", key, start)
			}
			position = end + 1
		}
		if position != len(data) {
			t.Errorf("%s ranges end at %d, file has %d bytes", key, position, len(data))
		}
		minEntries := 0
		if video && o.multiSegment {
			minEntries = 1
		}
		if len(entries) <= minEntries {
			t.Errorf("%s has %d segments, want > %d", key, len(entries), minEntries)
		}
	}
	var uploaded []string
	for _, key := range storage.Uploads() {
		if strings.HasPrefix(key, prefix) {
			uploaded = append(uploaded, key)
		}
	}
	if len(uploaded) == 0 || uploaded[len(uploaded)-1] != manifestKey {
		t.Errorf("manifest was not uploaded last: %v", uploaded)
	}
	if !sortedEqual(uploaded, expected) {
		t.Errorf("uploaded = %v, want %v", uploaded, expected)
	}
	rawKeys, _ := result["objectKeys"].([]any)
	var objectKeys []string
	for _, k := range rawKeys {
		objectKeys = append(objectKeys, str(k))
	}
	if !sortedEqual(objectKeys, expected) {
		t.Errorf("objectKeys = %v, want %v", objectKeys, expected)
	}
	if len(objectKeys) == 0 || objectKeys[len(objectKeys)-1] != manifestKey {
		t.Errorf("objectKeys does not end with the manifest: %v", objectKeys)
	}
}

func committed(events []testsupport.Event) map[string]testsupport.Event {
	out := map[string]testsupport.Event{}
	for _, e := range ofKind(events, "result_committed") {
		out[str(e.Job["jobId"])] = e
	}
	return out
}

func failure(code string, retryable bool) map[string]any {
	return map[string]any{"code": code, "retryable": retryable}
}

// ---------------------------------------------------------------------------
// Tests

func TestEnqueueDuringEmptyReplyRunsOnNextStart(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("wake.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	key := "source/wake-upload"
	storage := testsupport.NewS3Fixture()
	storage.SetSource(key, data)
	queue := newQueue(t, nil, testsupport.QueueOptions{})
	job := makeJob("wake", "540p", key, data, nil)

	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	// Enqueue after the claim decision but before the worker receives HTTP 204.
	queue.SetDispatch(func(action string, body any, tier *string) (int, any) {
		status, response := queue.Dispatch(action, body, tier)
		if status == 204 && action == "claim" && queue.JobCount() == 0 {
			if err := queue.Enqueue(job); err != nil {
				t.Error(err)
			}
		}
		return status, response
	})
	first := s.worker(jobsURL, s3URL, "idle", nil)
	first.expectExit(0, 15*time.Second)
	calls := queue.Calls()
	if len(calls) != 1 || calls[0].Action != "claim" || calls[0].Tier != nil ||
		!reflect.DeepEqual(calls[0].Body, map[string]any{}) {
		t.Fatalf("dispatch calls = %+v, want exactly one claim {}", calls)
	}
	queue.SetDispatch(nil)
	if d := storage.Downloads(); len(d) > 0 {
		t.Errorf("unexpected downloads %v", d)
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
	if _, ok := queue.Job("wake"); !ok {
		t.Fatal("wake job was not enqueued")
	}

	second := s.worker(jobsURL, s3URL, "woken", nil)
	second.expectExit(0, 30*time.Second)
	s.waitForCleanup(second)
	commits := ofKind(queue.Events(), "result_committed")
	if len(commits) != 1 {
		t.Fatalf("got %d commits, want 1", len(commits))
	}
	assertReady(t, commits[0].Job, commits[0].Result, storage, readyOptions{})
}

func TestJobLimitLeavesSecondJobQueued(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	key := "source/job-limit-upload"
	storage := testsupport.NewS3Fixture()
	storage.SetSource(key, data)
	jobs := []map[string]any{makeJob("first", "540p", key, data, nil), makeJob("second", "540p", key, data, nil)}
	queue := newQueue(t, jobs, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", map[string]string{"CARBON_MAX_JOBS": "1"})
	w.expectExit(0, 30*time.Second)
	s.waitForCleanup(w)
	found := false
	for _, record := range w.records() {
		if len(record) == 3 && record["stage"] == "worker" && record["outcome"] == "job_limit" &&
			record["handled"] == json.Number("1") {
			found = true
		}
	}
	if !found {
		t.Errorf("missing job_limit log record\n%s", w.Log())
	}

	events := queue.Events()
	if ids := claimedIDs(events); !slices.Equal(ids, []string{"first"}) {
		t.Errorf("claimed = %v, want [first]", ids)
	}
	commits := ofKind(events, "result_committed")
	if len(commits) != 1 {
		t.Fatalf("got %d commits, want 1", len(commits))
	}
	assertReady(t, commits[0].Job, commits[0].Result, storage, readyOptions{})
	if done := queue.Done(); !slices.Equal(done, []string{"first"}) {
		t.Errorf("done = %v, want [first]", done)
	}
	if second, _ := queue.Job("second"); !reflect.DeepEqual(second, jobs[1]) {
		t.Errorf("second job = %v, want %v", second, jobs[1])
	}
	if _, ok := queue.Lease("second"); ok {
		t.Error("second job is leased")
	}
}

func TestTierWorkerLeavesOtherTiersQueued(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	key := "source/scoped-tier-upload"
	storage := testsupport.NewS3Fixture()
	storage.SetSource(key, data)
	other := makeJob("other-tier", "720p", key, data, nil)
	matching := makeJob("matching-tier", baseTier, key, data, nil)
	queue := newQueue(t, []map[string]any{other, matching}, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", map[string]string{"CARBON_TIER": baseTier})
	w.expectExit(0, 30*time.Second)

	events := queue.Events()
	if ids := claimedIDs(events); !slices.Equal(ids, []string{"matching-tier"}) {
		t.Errorf("claimed = %v, want [matching-tier]", ids)
	}
	commits := ofKind(events, "result_committed")
	if len(commits) != 1 {
		t.Fatalf("got %d commits, want 1", len(commits))
	}
	assertReady(t, commits[0].Job, commits[0].Result, storage, readyOptions{})
	if done := queue.Done(); !slices.Equal(done, []string{"matching-tier"}) {
		t.Errorf("done = %v, want [matching-tier]", done)
	}
	if _, ok := queue.Lease("other-tier"); ok {
		t.Error("other-tier job is leased")
	}
}

func TestUnavailableClaimAPIExitsAfterOneRequest(t *testing.T) {
	s := newSuite(t)
	queue := newQueue(t, nil, testsupport.QueueOptions{})
	storage := testsupport.NewS3Fixture()
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	queue.SetDispatch(func(string, any, *string) (int, any) {
		return 503, map[string]any{"error": "unavailable"}
	})
	w := s.worker(jobsURL, s3URL, "", nil)
	w.expectExit(1, 15*time.Second)
	calls := queue.Calls()
	if len(calls) != 1 || calls[0].Action != "claim" || calls[0].Tier != nil ||
		!reflect.DeepEqual(calls[0].Body, map[string]any{}) {
		t.Fatalf("dispatch calls = %+v, want exactly one claim {}", calls)
	}
	if d := storage.Downloads(); len(d) > 0 {
		t.Errorf("unexpected downloads %v", d)
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
}

func TestRealDashAudioSilentHighTiersAndReportRetry(t *testing.T) {
	s := newSuite(t)
	audioData := s.makeSample("audio.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 7.25, audio: true})
	silentData := s.makeSample("silent.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	highData := s.makeSample("high.mp4", sampleOptions{size: "1920x1080", rate: 4, seconds: 1, audio: true})
	storage := testsupport.NewS3Fixture()
	silentKey := "source/upload-b/无声 01.mp4"
	storage.SetSource("source/upload-a", audioData)
	storage.SetSource(silentKey, silentData)
	storage.SetSource("source/upload-c", highData)
	jobs := []map[string]any{
		makeJob("audio", "540p", "source/upload-a", audioData, nil),
		makeJob("silent", "540p", silentKey, silentData, nil),
		makeJob("high-base", "540p", "source/upload-c", highData, nil),
		makeJob("skip", "1080p", "source/upload-a", audioData, nil),
		makeJob("720p", "720p", "source/upload-c", highData, nil),
		makeJob("1080p", "1080p", "source/upload-c", highData, nil),
	}
	queue := newQueue(t, jobs, testsupport.QueueOptions{FailResultsBeforeCommit: 1, FailResultsAfterCommit: 1})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", nil)
	events := s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "result_committed") == len(jobs)
	}, w, 100*time.Second)
	w.expectExit(0, 15*time.Second)
	s.waitForCleanup(w)
	w.assertCredentialsRedacted()

	results := committed(events)
	assertReady(t, results["audio"].Job, results["audio"].Result, storage,
		readyOptions{audio: true, multiSegment: true})
	assertReady(t, results["high-base"].Job, results["high-base"].Result, storage,
		readyOptions{audio: true, shortEdge: 540})
	for _, id := range []string{"silent", "720p", "1080p"} {
		assertReady(t, results[id].Job, results[id].Result, storage, readyOptions{})
	}
	skipped := results["skip"]
	if skipped.Result["status"] != "skipped" || skipped.Result["reason"] != "source_resolution" {
		t.Errorf("skip result = %v", skipped.Result)
	}
	for _, key := range storage.Uploads() {
		if strings.HasPrefix(key, str(skipped.Job["outputPrefix"])) {
			t.Errorf("skipped job uploaded %s", key)
		}
	}
	var firstAttempt []string
	for _, e := range events {
		if e.Result != nil && e.Result["jobId"] == "audio" {
			firstAttempt = append(firstAttempt, e.Kind)
		}
	}
	wantAttempt := []string{"result_unavailable", "result_committed", "result_response_lost", "result_replayed"}
	if !slices.Equal(firstAttempt, wantAttempt) {
		t.Errorf("audio result events = %v, want %v", firstAttempt, wantAttempt)
	}
	var downloaded []string
	for _, d := range storage.Downloads() {
		source, _ := storage.Source(d.Key)
		if d.IfMatch == nil || *d.IfMatch != testsupport.ETag(source) {
			t.Errorf("download of %s used If-Match %v", d.Key, d.IfMatch)
		}
		downloaded = append(downloaded, d.Key)
	}
	// 540p jobs go first even when a higher tier matches the cached source. The high source is
	// then reused for its other tiers, while the skipped audio source needs a second download.
	wantDownloads := []string{"source/upload-a", silentKey, "source/upload-c", "source/upload-a"}
	if !slices.Equal(downloaded, wantDownloads) {
		t.Errorf("downloads = %v, want %v", downloaded, wantDownloads)
	}
}

func TestRestartReclaimsAndRejectsOldLease(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/restart-upload", data)
	storage.AllowGet.Clear()
	t.Cleanup(storage.AllowGet.Set)
	queue := newQueue(t, []map[string]any{makeJob("restart", "540p", "source/restart-upload", data, nil)},
		testsupport.QueueOptions{LeaseSeconds: 3})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	if status := post(t, jobsURL, "claim", map[string]any{}, "wrong"); status != 403 {
		t.Fatalf("claim with wrong token = %d, want 403", status)
	}
	first := s.worker(jobsURL, s3URL, "first", nil)
	events := s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "renewed") > 0
	}, first, 0)
	if !storage.WaitForDownloads(1, 15*time.Second) {
		t.Fatalf("no download\n%s", first.Log())
	}
	original := ofKind(events, "claimed")[0].Job
	first.Kill()
	orphaned := s.taskDirs()
	if len(orphaned) == 0 {
		t.Fatal("killed worker left no task directories")
	}
	// The scheduler restarts a worker node when the interrupted lease is eligible again.
	if until, ok := queue.LeaseUntil("restart"); ok {
		time.Sleep(time.Duration(max(0, until-testsupport.RealNowMs())) * time.Millisecond)
	}

	second := s.worker(jobsURL, s3URL, "second", nil)
	events = s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "claimed") == 2
	}, second, 0)
	replacement := ofKind(events, "claimed")[1].Job
	if replacement["jobId"] != original["jobId"] {
		t.Errorf("replacement job = %v, want %v", replacement["jobId"], original["jobId"])
	}
	if replacement["leaseId"] == original["leaseId"] {
		t.Error("replacement reused the lease id")
	}
	if replacement["outputPrefix"] == original["outputPrefix"] {
		t.Error("replacement reused the output prefix")
	}
	for _, name := range orphaned {
		if _, err := os.Stat(filepath.Join(s.work, name)); err == nil {
			t.Errorf("orphaned directory %s still exists", name)
		}
	}
	identity := map[string]any{"jobId": "restart", "leaseId": original["leaseId"]}
	if status := post(t, jobsURL, "renew", identity, token); status != 409 {
		t.Errorf("stale renew = %d, want 409", status)
	}
	stale := map[string]any{
		"jobId": "restart", "leaseId": original["leaseId"], "status": "failed",
		"error": failure("invalid_video", false),
	}
	if status := post(t, jobsURL, "result", stale, token); status != 409 {
		t.Errorf("stale result = %d, want 409", status)
	}
	storage.AllowGet.Set()
	events = s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "result_committed") > 0
	}, second, 0)
	finished := ofKind(events, "result_committed")[0].Result
	assertReady(t, replacement, finished, storage, readyOptions{})
	for _, key := range storage.Uploads() {
		if strings.HasPrefix(key, str(original["outputPrefix"])) {
			t.Errorf("stale lease uploaded %s", key)
		}
	}
	s.waitForCleanup(second)
}

func TestLostLeaseTerminatesActiveFFmpeg(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "1280x720", rate: 30, seconds: 15})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/lease-lost-upload", data)
	queue := newQueue(t, []map[string]any{makeJob("lease-lost", "720p", "source/lease-lost-upload", data, nil)},
		testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())
	pattern := filepath.Join(s.work, "job-*", "dash", "media-720p-*.mp4")

	w := s.worker(jobsURL, s3URL, "", nil)
	s.waitForEvents(queue, func(records []testsupport.Event) bool {
		if len(records) == 0 || records[len(records)-1].Kind != "renewed" {
			return false
		}
		matches, _ := filepath.Glob(pattern)
		return len(matches) > 0 && len(storage.Uploads()) == 0
	}, w, 0)
	if err := queue.Expire("lease-lost", false); err != nil {
		t.Fatal(err)
	}
	s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "renew_rejected") > 0
	}, w, 0)
	s.waitForCleanup(w)
	found := false
	for _, record := range w.records() {
		if record["stage"] == "encode" && record["outcome"] == "interrupted" && record["code"] == "LeaseLost" {
			found = true
		}
	}
	if !found {
		t.Errorf("missing encode interrupted LeaseLost record\n%s", w.Log())
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
	w.Kill()
	for _, e := range queue.Events() {
		if strings.HasPrefix(e.Kind, "result") {
			t.Errorf("unexpected %s event", e.Kind)
		}
	}
}

func TestBadSourceIntegrityAndInvalidContainer(t *testing.T) {
	s := newSuite(t)
	storage := testsupport.NewS3Fixture()
	data := []byte("this object is neither a video container nor a supported playlist")
	for _, key := range []string{"source/bad-etag", "source/bad-size", "source/invalid"} {
		storage.SetSource(key, data)
	}
	jobs := []map[string]any{
		makeJob("etag", "540p", "source/bad-etag", data, map[string]any{"sourceEtag": testsupport.ETag([]byte("different"))}),
		makeJob("size", "540p", "source/bad-size", data, map[string]any{"sourceSize": len(data) + 1}),
		makeJob("invalid", "540p", "source/invalid", data, nil),
	}
	queue := newQueue(t, jobs, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", nil)
	events := s.waitForEvents(queue, func(records []testsupport.Event) bool {
		return count(records, "result_committed") == 3
	}, w, 0)
	s.waitForCleanup(w)
	results := committed(events)
	for id, e := range results {
		if e.Result["status"] != "failed" {
			t.Errorf("%s status = %v", id, e.Result["status"])
		}
		if failure, _ := e.Result["error"].(map[string]any); failure["retryable"] != false {
			t.Errorf("%s error = %v, want non-retryable", id, e.Result["error"])
		}
	}
	for id, code := range map[string]string{"invalid": "invalid_video", "etag": "source_mismatch", "size": "source_mismatch"} {
		failure, _ := results[id].Result["error"].(map[string]any)
		if failure["code"] != code {
			t.Errorf("%s error = %v, want code %s", id, results[id].Result["error"], code)
		}
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
}

func TestTransientStorageFailureIsRequeued(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/retry-upload", data)
	storage.SetFailGetCount(1)
	queue := newQueue(t, []map[string]any{makeJob("network", "540p", "source/retry-upload", data, nil)},
		testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	frozen := testsupport.RealNowMs()
	queue.SetNow(func() int64 { return frozen })
	first := s.worker(jobsURL, s3URL, "first-attempt", nil)
	first.expectExit(0, 15*time.Second)
	if n := count(queue.Events(), "result_committed"); n != 1 {
		t.Fatalf("got %d commits after first attempt, want 1\n%s", n, first.Log())
	}
	after, ok := queue.QueuedAfter("network")
	if !ok {
		t.Fatal("job was not requeued with a backoff")
	}
	queue.SetNow(func() int64 { return after })
	retry := s.worker(jobsURL, s3URL, "retry", nil)
	retry.expectExit(0, 30*time.Second)
	s.waitForCleanup(retry)
	queue.SetNow(nil)

	commits := ofKind(queue.Events(), "result_committed")
	if len(commits) != 2 {
		t.Fatalf("got %d commits, want 2", len(commits))
	}
	failed, success := commits[0], commits[1]
	if failed.Result["status"] != "failed" ||
		!reflect.DeepEqual(failed.Result["error"], failure("storage_unavailable", true)) {
		t.Errorf("first result = %v", failed.Result)
	}
	if failed.Job["outputPrefix"] == success.Job["outputPrefix"] {
		t.Error("retry reused the output prefix")
	}
	assertReady(t, success.Job, success.Result, storage, readyOptions{})
}

func TestInputDiskOutputAndProcessingLimits(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/limits-upload", data)
	job := makeJob("limits", "540p", "source/limits-upload", data, nil)
	cases := []struct {
		variable, value, code string
		retryable             bool
		downloads             int // -1: not checked
	}{
		{"CARBON_MAX_SOURCE_BYTES", "1", "source_too_large", false, 0},
		{"CARBON_MAX_SOURCE_SECONDS", "0.01", "source_duration_limit", false, 1},
		{"CARBON_MIN_FREE_BYTES", "9223372036854775808", "disk_space", true, 0}, // 2**63
		{"CARBON_MAX_OUTPUT_BYTES", "1", "output_too_large", false, 1},
		{"CARBON_MAX_JOB_SECONDS", "0.000001", "job_timeout", false, -1},
	}
	s3URL, _ := serve(t, storage.Handler())
	for _, c := range cases {
		t.Run(c.variable, func(t *testing.T) {
			sub := &suite{t: t, root: s.root, work: s.work}
			initial := len(storage.Downloads())
			queue := newQueue(t, []map[string]any{job}, testsupport.QueueOptions{})
			jobsURL, shutdown := serve(t, queue.Handler())
			defer shutdown()
			w := sub.worker(jobsURL, s3URL, c.code, map[string]string{c.variable: c.value})
			events := sub.waitForEvents(queue, func(records []testsupport.Event) bool {
				return count(records, "result_committed") > 0
			}, w, 0)
			sub.waitForCleanup(w)
			w.Kill()
			result := ofKind(events, "result_committed")[0].Result
			if result["status"] != "failed" || !reflect.DeepEqual(result["error"], failure(c.code, c.retryable)) {
				t.Errorf("result = %v, want failed %s retryable=%v", result, c.code, c.retryable)
			}
			if c.downloads >= 0 {
				if got := len(storage.Downloads()) - initial; got != c.downloads {
					t.Errorf("downloads = %d, want %d", got, c.downloads)
				}
			}
		})
	}
	if u := storage.Uploads(); len(u) > 0 {
		t.Errorf("unexpected uploads %v", u)
	}
}

func TestShutdownSignalStopsClaimingAndCleansCurrentJob(t *testing.T) {
	s := newSuite(t)
	data := s.makeSample("sample.mp4", sampleOptions{size: "320x180", rate: 12, seconds: 1})
	storage := testsupport.NewS3Fixture()
	storage.SetSource("source/stop-upload", data)
	storage.AllowGet.Clear()
	t.Cleanup(storage.AllowGet.Set)
	queue := newQueue(t, []map[string]any{
		makeJob("one", "540p", "source/stop-upload", data, nil),
		makeJob("two", "540p", "source/stop-upload", data, nil),
	}, testsupport.QueueOptions{})
	jobsURL, _ := serve(t, queue.Handler())
	s3URL, _ := serve(t, storage.Handler())

	w := s.worker(jobsURL, s3URL, "", nil)
	if !storage.WaitForDownloads(1, 15*time.Second) {
		t.Fatalf("no download\n%s", w.Log())
	}
	if err := sendShutdownSignal(w.cmd.Process); err != nil {
		t.Fatalf("sending shutdown signal: %v", err)
	}
	storage.AllowGet.Set()
	w.expectExit(0, 20*time.Second)
	s.waitForCleanup(w)
	if ids := claimedIDs(queue.Events()); !slices.Equal(ids, []string{"one"}) {
		t.Errorf("claimed = %v, want [one]", ids)
	}
	if count(queue.Events(), "released") != 1 || queue.AttemptCount("one") != 0 {
		t.Errorf("current job was not released without counting an attempt: %v", queue.Events())
	}
}

func TestShutdownSignalInterruptsIdlePoll(t *testing.T) {
	s := newSuite(t)
	claimed := make(chan struct{}, 1)
	jobsURL, _ := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		claimed <- struct{}{}
	}))
	s3URL, _ := serve(t, testsupport.NewS3Fixture().Handler())
	w := s.worker(jobsURL, s3URL, "", map[string]string{"CARBON_IDLE_POLL_SECONDS": "60"})
	select {
	case <-claimed:
	case <-time.After(15 * time.Second):
		t.Fatalf("no claim request\n%s", w.Log())
	}
	if err := sendShutdownSignal(w.cmd.Process); err != nil {
		t.Fatalf("sending shutdown signal: %v", err)
	}
	w.expectExit(0, 5*time.Second)
}
