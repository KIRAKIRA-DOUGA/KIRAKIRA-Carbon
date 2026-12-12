// SPDX-License-Identifier: AGPL-3.0-only

// Package worker claims Carbon jobs, encodes them and reports results.
package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

var logMu sync.Mutex

// Field is one structured log field.
type Field struct {
	Key   string
	Value any
}

// Log prints one JSON event line to stdout. Field order is stable.
func Log(stage, outcome string, job *api.Job, start *time.Time, fields ...Field) {
	all := []Field{{"stage", stage}, {"outcome", outcome}}
	all = append(all, fields...)
	if job != nil {
		all = append(all, Field{"jobId", job.JobID}, Field{"tier", job.Tier})
	}
	if start != nil {
		all = append(all, Field{"elapsedMs", int64(math.Round(float64(time.Since(*start)) / float64(time.Millisecond)))})
	}
	line := []byte{'{'}
	for index, field := range all {
		if index > 0 {
			line = append(line, ", "...)
		}
		key, _ := json.Marshal(field.Key)
		value, err := json.Marshal(field.Value)
		if err != nil {
			value = []byte("null")
		}
		line = append(line, key...)
		line = append(line, ": "...)
		line = append(line, value...)
	}
	line = append(line, '}', '\n')
	logMu.Lock()
	defer logMu.Unlock()
	_, _ = os.Stdout.Write(asciiJSON(line))
}

// asciiJSON escapes non-ASCII characters like Python's json.dumps(ensure_ascii=True).
func asciiJSON(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for _, char := range string(data) {
		switch {
		case char < 0x80:
			out = append(out, byte(char))
		case char <= 0xFFFF:
			out = append(out, []byte(`\u`+hex4(char))...)
		default:
			char -= 0x10000
			out = append(out, []byte(`\u`+hex4(0xD800+(char>>10))+`\u`+hex4(0xDC00+(char&0x3FF)))...)
		}
	}
	return out
}

func hex4(value rune) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[value>>12&15], digits[value>>8&15], digits[value>>4&15], digits[value&15]})
}

func errorReason(err error) string {
	switch {
	case errors.As(err, new(LeaseLost)), errors.As(err, new(Stopping)):
		return ""
	}
	return err.Error()
}

// stage logs the start and end of a named step.
func stage(name string, job api.Job, run func() error) error {
	start := time.Now()
	Log(name, "started", &job, nil)
	err := run()
	if err != nil {
		Log(name, "interrupted", &job, &start, Field{"code", errorCode(err)}, Field{"reason", errorReason(err)})
		return err
	}
	Log(name, "completed", &job, &start)
	return nil
}

// Lease renews the job lease in the background and reports whether it is still held.
type Lease struct {
	job      api.Job
	client   *api.Client
	stop     <-chan struct{}
	interval time.Duration

	mu       sync.Mutex
	deadline time.Time
	lost     bool
	err      error

	finished chan struct{}
	done     chan struct{}
}

func startLease(job api.Job, client *api.Client, stop <-chan struct{}, interval time.Duration) *Lease {
	lease := &Lease{
		job: job, client: client, stop: stop, interval: interval,
		deadline: api.LeaseDeadline(job.LeaseUntil),
		finished: make(chan struct{}), done: make(chan struct{}),
	}
	go lease.renew()
	return lease
}

func (l *Lease) close() {
	close(l.finished)
	select {
	case <-l.done:
	case <-time.After(time.Second):
	}
}

func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// Check returns an error once the worker is stopping or the lease is gone.
func (l *Lease) Check() error {
	if stopped(l.stop) {
		return Stopping{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	if l.lost || !time.Now().Before(l.deadline) {
		return LeaseLost{}
	}
	return nil
}

func (l *Lease) renew() {
	defer close(l.done)
	delay := l.interval
	for !stopped(l.stop) {
		l.mu.Lock()
		remaining := time.Until(l.deadline)
		l.mu.Unlock()
		if remaining <= 0 {
			return
		}
		wait := min(delay, max(50*time.Millisecond, remaining/3))
		select {
		case <-l.finished:
			return
		case <-l.stop:
			return
		case <-time.After(wait):
		}
		l.mu.Lock()
		expired := !time.Now().Before(l.deadline)
		l.mu.Unlock()
		if stopped(l.stop) || expired {
			return
		}
		start := time.Now()
		leaseUntil, err := l.client.Renew(l.job)
		if err != nil {
			var apiErr *api.Error
			if errors.As(err, &apiErr) && apiErr.Temporary {
				Log("renew", "retry", &l.job, &start, Field{"code", apiErr.Code})
				delay = min(l.interval, time.Second)
				continue
			}
			l.mu.Lock()
			l.err = err
			l.mu.Unlock()
			return
		}
		if leaseUntil == 0 {
			l.markLost(start)
			return
		}
		renewed := api.LeaseDeadline(leaseUntil)
		if !renewed.After(time.Now()) {
			l.markLost(start)
			return
		}
		l.mu.Lock()
		l.deadline = renewed
		l.mu.Unlock()
		delay = l.interval
		Log("renew", "renewed", &l.job, &start)
	}
}

func (l *Lease) markLost(start time.Time) {
	l.mu.Lock()
	l.lost = true
	l.mu.Unlock()
	Log("renew", "lease_lost", &l.job, &start)
}

// Worker is the claim/encode/report loop.
type Worker struct {
	settings  config.Settings
	stop      <-chan struct{}
	client    *api.Client
	storage   *Storage
	cachedJob *api.Job
	// encoderFailed stops the loop after the hardware encoder broke mid-job.
	encoderFailed bool
	// slowNode stops the loop after this node downloaded a source too slowly to be worth keeping.
	slowNode bool
}

// SlowNode is returned by Run after the node was rejected for a too slow network.
type SlowNode struct{}

func (SlowNode) Error() string { return "slow_network" }

// ErrorCode is the stable machine-readable failure code.
func (SlowNode) ErrorCode() string { return "slow_network" }

// rejectNode asks the cluster (best effort) to move this instance to another node.
func (w *Worker) rejectNode(reason string) {
	if w.settings.NodeRejectURL == "" {
		Log("worker", "slow_node", nil, nil, Field{"reallocate", "not_configured"})
		return
	}
	start := time.Now()
	body := strings.NewReader(fmt.Sprintf(`{"reason":%q}`, "carbon: "+reason))
	request, err := http.NewRequest(http.MethodPost, w.settings.NodeRejectURL, body)
	status := 0
	if err == nil {
		request.Header.Set("Metadata", "true")
		request.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
		var response *http.Response
		if response, err = client.Do(request); err == nil {
			status = response.StatusCode
			response.Body.Close()
		}
	}
	Log("worker", "slow_node", nil, &start, Field{"reallocate", status})
}

// New creates a worker that stops when stop is closed.
func New(settings config.Settings, stop <-chan struct{}) *Worker {
	return &Worker{
		settings: settings,
		stop:     stop,
		client:   api.NewClient(settings.RosalesURL, settings.Token, settings.HTTPTimeout, settings.Tiers),
		storage:  NewStorage(settings),
	}
}

func sameSource(a, b api.Job) bool {
	return a.AssetID == b.AssetID && a.SourceKey == b.SourceKey && a.SourceSize == b.SourceSize && a.SourceETag == b.SourceETag
}

func randomSuffix(length int) string {
	buffer := make([]byte, length)
	_, _ = rand.Read(buffer)
	for index, value := range buffer {
		buffer[index] = scratchAlphabet[int(value)%len(scratchAlphabet)]
	}
	return string(buffer)
}

func mapEncodeError(err error, disk *DiskBudget) error {
	var invalidVideo *media.InvalidVideo
	var invalidOutput *media.InvalidOutput
	var durationLimit *media.VideoDurationLimit
	switch {
	case errors.As(err, &invalidVideo):
		if diskErr := disk.check(true); diskErr != nil {
			return diskErr
		}
		return failure("invalid_video", false)
	case errors.As(err, &invalidOutput):
		if diskErr := disk.check(true); diskErr != nil {
			return diskErr
		}
		return failure("invalid_output", true)
	case errors.As(err, &durationLimit):
		return failure("source_duration_limit", false)
	case errors.As(err, new(*media.EncoderUnavailable)):
		// The node, not the source, is broken: let another node retry the job.
		return failure("encoder_unavailable", true)
	}
	return err
}

// leaseCredentials asks Rosales for short-lived storage credentials of the current lease.
// Temporary API failures are retried briefly and then reported as a retryable storage failure.
func (w *Worker) leaseCredentials(job api.Job, check func() error) (*api.LeaseCredentials, error) {
	if !w.settings.RosalesCredentials {
		return nil, nil
	}
	for attempt := 0; ; attempt++ {
		if err := check(); err != nil {
			return nil, err
		}
		start := time.Now()
		credentials, err := w.client.Credentials(job)
		if err == nil {
			if credentials == nil {
				return nil, LeaseLost{}
			}
			Log("credentials", "issued", &job, &start)
			return credentials, nil
		}
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || !apiErr.Temporary {
			return nil, err
		}
		if attempt == 2 {
			return nil, failure("storage_unavailable", true)
		}
		Log("credentials", "retry", &job, &start, Field{"code", apiErr.Code}, Field{"attempt", attempt + 1})
		select {
		case <-w.stop:
			return nil, Stopping{}
		case <-time.After(time.Duration(500*(1<<attempt)) * time.Millisecond):
		}
	}
}

// A batch owns one scratch directory until the final independent upload finishes.
type encodeBatch struct {
	leases   []*Lease
	work     string
	outcomes map[string]media.Outcome
}

func (batch *encodeBatch) cleanup() {
	if batch.work != "" {
		os.RemoveAll(batch.work)
		batch.work = ""
	}
}

func (w *Worker) transcode(job api.Job, lease *Lease, start time.Time, cacheRoot string, batch *encodeBatch) (map[string]any, error) {
	settings := w.settings
	if job.SourceSize > settings.MaxSourceBytes {
		return nil, failure("source_too_large", false)
	}
	checkLease := func() error {
		if err := lease.Check(); err != nil {
			return err
		}
		if time.Since(start) >= settings.MaxJobDuration {
			return failure("job_timeout", false)
		}
		return nil
	}
	if outcome, ok := batch.outcomes[job.Tier]; ok {
		return w.uploadTier(job, filepath.Join(batch.work, "dash"), outcome, checkLease)
	}
	work, err := makeScratch(settings.WorkDir, "job-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if batch.work != work {
			os.RemoveAll(work)
		}
	}()
	source := filepath.Join(cacheRoot, "source")
	output := filepath.Join(work, "dash")
	if err := os.Mkdir(output, 0o700); err != nil {
		return nil, err
	}
	disk := newDiskBudget(output, settings.MaxOutputBytes, settings.MinFreeBytes)
	check := func() error {
		if err := checkLease(); err != nil {
			return err
		}
		return disk.check(false)
	}

	if err := check(); err != nil {
		return nil, err
	}
	if w.cachedJob != nil && sameSource(job, *w.cachedJob) {
		if err := disk.preflight(0); err != nil {
			return nil, err
		}
		Log("download", "cache_hit", &job, nil)
	} else {
		w.cachedJob = nil
		if err := os.Remove(source); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err := disk.preflight(job.SourceSize); err != nil {
			return nil, err
		}
		err := stage("download", job, func() error {
			credentials, err := w.leaseCredentials(job, check)
			if err != nil {
				return err
			}
			partial := source + ".part"
			defer os.Remove(partial)
			leaseStorage := w.storage.forLease(credentials)
			if err := leaseStorage.Download(job, partial, check); err != nil {
				return err
			}
			if err := os.Rename(partial, source); err != nil {
				return err
			}
			cached := job
			w.cachedJob = &cached
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	tiers := []string{job.Tier}
	for _, other := range batch.leases {
		if other != lease && other.Check() == nil {
			tiers = append(tiers, other.job.Tier)
		}
	}
	// Only the first attempt may fan out. On failure subsequent leases use the source cache.
	batch.leases = nil
	var outcomes map[string]media.Outcome
	err = stage("encode", job, func() error {
		opts := media.EncodeOptions{Check: check, MaxDurationSeconds: settings.MaxSourceSeconds, Video: settings.Video}
		var encodeErr error
		outcomes, encodeErr = media.EncodeTiers(source, output, tiers, opts)
		if encodeErr == nil {
			encodeErr = disk.check(true)
		}
		if encodeErr != nil && len(tiers) > 1 && lease.Check() == nil && time.Since(start) < settings.MaxJobDuration {
			// Batch output may exceed the shared disk cap or the GPU session limit.
			// Never publish partial files from an interrupted FFmpeg invocation.
			Log("encode", "single_fallback", &job, nil, Field{"tiers", tiers}, Field{"code", ErrorCode(encodeErr)})
			if err := os.RemoveAll(output); err != nil {
				return err
			}
			if err := os.Mkdir(output, 0o700); err != nil {
				return err
			}
			outcomes, encodeErr = media.EncodeTiers(source, output, tiers[:1], opts)
		}
		if encodeErr != nil {
			if errors.As(encodeErr, new(*media.EncoderUnavailable)) {
				w.encoderFailed = true
			}
			return mapEncodeError(encodeErr, disk)
		}
		if err := check(); err != nil {
			return err
		}
		return disk.check(true)
	})
	if err != nil {
		return nil, err
	}
	if len(outcomes) > 1 {
		batch.work = work
		batch.outcomes = outcomes
	}
	return w.uploadTier(job, output, outcomes[job.Tier], check)
}

func (w *Worker) uploadTier(job api.Job, output string, outcome media.Outcome, check func() error) (map[string]any, error) {
	if outcome.Skipped {
		return map[string]any{"status": "skipped", "reason": "source_resolution"}, nil
	}
	if outcome.Duration <= 0 {
		return nil, failure("invalid_output", true)
	}
	names := append([]string(nil), outcome.Files...)
	sort.Strings(names)
	names = append(names, "manifest-"+job.Tier+".mpd")
	var keys []string
	err := stage("upload", job, func() error {
		// Fetch fresh credentials after encoding so their TTL only has to cover the upload.
		refreshCredentials := func() (*api.LeaseCredentials, error) { return w.leaseCredentials(job, check) }
		credentials, err := refreshCredentials()
		if err != nil {
			return err
		}
		leaseStorage := w.storage.forLease(credentials)
		var uploadErr error
		keys, uploadErr = leaseStorage.Upload(job, output, names, check, refreshCredentials)
		return uploadErr
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"status":      "ready",
		"durationMs":  max(1, int64(math.RoundToEven(outcome.Duration*1000))),
		"manifestKey": keys[len(keys)-1],
		"objectKeys":  keys,
	}, nil
}

func (w *Worker) report(job api.Job, result map[string]any, lease *Lease) (bool, error) {
	if err := lease.Check(); err != nil {
		return false, err
	}
	for attempt := 0; attempt < 5; attempt++ {
		// A prior request may have committed. Only replay that exact result; Rosales fences stale writes.
		if stopped(w.stop) {
			return false, Stopping{}
		}
		start := time.Now()
		committed, err := w.client.Result(job, result)
		if err == nil {
			return committed, nil
		}
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || !apiErr.Temporary || attempt == 4 {
			return false, err
		}
		Log("report", "retry", &job, &start, Field{"code", apiErr.Code}, Field{"attempt", attempt + 1})
		select {
		case <-w.stop:
		case <-time.After(time.Duration(250*(1<<attempt)) * time.Millisecond):
		}
	}
	panic("unreachable result retry state")
}

func (w *Worker) handle(job api.Job, started time.Time, cacheRoot string) error {
	return w.handleBatch([]api.Job{job}, started, cacheRoot)
}

func (w *Worker) handleBatch(jobs []api.Job, started time.Time, cacheRoot string) error {
	leases := make([]*Lease, len(jobs))
	for i, job := range jobs {
		leases[i] = startLease(job, w.client, w.stop, w.settings.RenewInterval)
	}
	batch := &encodeBatch{leases: leases}
	defer batch.cleanup()
	var firstErr error
	for i, lease := range leases {
		if batch.leases != nil {
			batch.leases = leases[i:]
		}
		if err := w.handleLease(lease, started, cacheRoot, batch); err != nil && firstErr == nil {
			firstErr = err
		}
		lease.close()
	}
	return firstErr
}

func (w *Worker) handleLease(lease *Lease, started time.Time, cacheRoot string, batch *encodeBatch) (err error) {
	job := lease.job
	outcome := "abandoned"
	code := ""
	defer func() {
		var fields []Field
		if code != "" {
			fields = append(fields, Field{"code", code})
		}
		Log("job", outcome, &job, &started, fields...)
	}()

	run := func() error {
		if err := lease.Check(); err != nil {
			return err
		}
		result, err := w.transcode(job, lease, started, cacheRoot, batch)
		if err != nil {
			var jobFailure *JobFailure
			switch {
			case errors.As(err, &jobFailure):
			case isLocalError(err):
				jobFailure = localFailure(err)
			default:
				return err
			}
			code = jobFailure.Code
			if jobFailure.Code == "slow_network" {
				w.slowNode = true
			}
			result = map[string]any{"status": "failed", "error": map[string]any{"code": jobFailure.Code, "retryable": jobFailure.Retryable}}
		}
		return stage("report", job, func() error {
			committed, err := w.report(job, result, lease)
			if err != nil {
				return err
			}
			if !committed {
				return LeaseLost{}
			}
			outcome = result["status"].(string)
			return nil
		})
	}
	err = run()
	var apiErr *api.Error
	switch {
	case err == nil:
	case errors.As(err, new(LeaseLost)):
		outcome = "lease_lost"
		err = nil
	case errors.As(err, new(Stopping)):
		outcome = "stopping"
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if releaseErr := w.client.Release(ctx, job); releaseErr != nil {
			Log("release", "failed", &job, &start, Field{"code", ErrorCode(releaseErr)})
		}
		err = nil
	case errors.As(err, &apiErr):
		code = apiErr.Code
	}
	return err
}

// isLocalError reports whether err is an operating-system I/O failure.
func isLocalError(err error) bool {
	var pathErr *os.PathError
	var linkErr *os.LinkError
	var syscallErr *os.SyscallError
	return errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &syscallErr)
}

// Run claims and processes jobs until the job limit is reached, stop is closed or the queue is empty with polling disabled.
func (w *Worker) Run() error {
	release, err := openWorkspace(w.settings.WorkDir)
	if err != nil {
		return err
	}
	defer release()
	cacheRoot, err := makeScratch(w.settings.WorkDir, "source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cacheRoot)
	w.cachedJob = nil
	if !w.settings.SkipStartupProbe && (w.settings.Video.Encoder == media.EncoderNVENCAV1 || w.settings.RequireNVENC) {
		// Probe before claiming so a node without a working NVENC never takes a lease.
		start := time.Now()
		if err := media.ProbeEncoder(w.settings.Video, cacheRoot, 60*time.Second); err != nil {
			Log("startup", "failed", nil, &start, Field{"code", ErrorCode(err)}, Field{"encoder", w.settings.Video.Encoder}, Field{"reason", err.Error()})
			return err
		}
		Log("startup", "encoder_ready", nil, &start, Field{"encoder", w.settings.Video.Encoder}, Field{"profile", w.settings.Video.NVENCProfile})
	}
	Log("worker", "started", nil, nil)
	handled := 0
	for !stopped(w.stop) {
		if w.settings.MaxJobs > 0 && handled >= w.settings.MaxJobs {
			Log("worker", "job_limit", nil, nil, Field{"handled", handled})
			break
		}
		started := time.Now()
		preferred := ""
		if w.cachedJob != nil {
			preferred = w.cachedJob.SourceKey
		}
		limit := 3
		if w.settings.MaxJobs > 0 {
			limit = min(limit, w.settings.MaxJobs-handled)
		}
		if len(w.settings.Tiers) > 0 {
			limit = min(limit, len(w.settings.Tiers))
		}
		jobs, err := w.client.ClaimBatch(preferred, limit)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			Log("claim", "empty", nil, &started)
			if w.settings.IdlePollInterval == 0 {
				break
			}
			select {
			case <-w.stop:
			case <-time.After(w.settings.IdlePollInterval):
			}
			continue
		}
		handled += len(jobs)
		for i := range jobs {
			Log("claim", "claimed", &jobs[i], &started, Field{"batchSize", len(jobs)})
		}
		if err := w.handleBatch(jobs, time.Now(), cacheRoot); err != nil {
			return err
		}
		if stopped(w.stop) {
			break
		}
		if w.slowNode {
			// The job was already reported as a retryable failure, so another node picks it up.
			w.rejectNode("source download too slow")
			return SlowNode{}
		}
		if w.encoderFailed {
			return &media.EncoderUnavailable{}
		}
	}
	Log("worker", "stopped", nil, nil)
	return nil
}
