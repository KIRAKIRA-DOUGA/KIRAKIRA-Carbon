// Package testsupport provides in-process fixtures for Carbon's black-box
// acceptance tests: an in-memory Rosales Job API (JobQueue) and a small S3
// GetObject/PutObject endpoint (S3Fixture).
package testsupport

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

// Route is the Job API path prefix.
const Route = "/video/asset/carbon/jobs"

// fixtureFields is the exact key set of a job fixture.
var fixtureFields = []string{
	"jobId", "assetId", "tier", "sourceKey", "sourceSize", "sourceEtag", "outputPrefix",
}

// RealNowMs returns the wall-clock time in Unix milliseconds.
func RealNowMs() int64 {
	return time.Now().UnixMilli()
}

// Event is one entry of the queue's event log.
type Event struct {
	Kind    string
	Job     map[string]any // set for "claimed" and "result_committed"
	Result  map[string]any // set for result_* events
	JobID   string         // set for "renewed" and "*_rejected"
	LeaseID string         // set for "renewed" and "*_rejected"
}

// DispatchCall records one invocation of the handler's dispatch hook. Tier is
// nil when the request carried no X-Carbon-Tier header (or the action is not
// claim), mirroring Python's dispatch(action, body) call without tier=.
type DispatchCall struct {
	Action string
	Body   any
	Tier   *string
}

// DispatchFunc has the signature of JobQueue.Dispatch. Install one with
// SetDispatch to emulate patch.object(queue, "dispatch", ...).
type DispatchFunc func(action string, body any, tier *string) (int, any)

// QueueOptions configures NewJobQueue. A zero LeaseSeconds means 30.
type QueueOptions struct {
	LeaseSeconds            float64
	FailResultsBeforeCommit int
	FailResultsAfterCommit  int
	// Issuer, when set, serves the credentials action for a live lease.
	Issuer CredentialIssuer
	// COSBucket and COSRegion make the queue's fixtures COS jobs.
	COSBucket string
	COSRegion string
}

// CredentialIssuer returns the credentials response body for a live lease.
type CredentialIssuer func(lease map[string]any) map[string]any

// JobQueue is an in-memory Rosales Job API. All methods are goroutine-safe.
type JobQueue struct {
	Token   string
	leaseMs int64

	mu          sync.Mutex
	changed     chan struct{}
	order       []string
	jobs        map[string]map[string]any
	leases      map[string]map[string]any
	receipts    map[[2]string]map[string]any
	attempts    map[string]int
	queuedAfter map[string]int64
	done        map[string]bool
	events      []Event
	now         func() int64

	failBefore int
	failAfter  int
	issuer     CredentialIssuer
	cosBucket  string
	cosRegion  string

	dispatchMu sync.Mutex
	override   DispatchFunc
	calls      []DispatchCall
}

// NewJobQueue builds a queue holding the given fixtures, in order.
func NewJobQueue(jobs []map[string]any, token string, opts QueueOptions) (*JobQueue, error) {
	seconds := opts.LeaseSeconds
	if seconds == 0 {
		seconds = 30
	}
	q := &JobQueue{
		Token:       token,
		leaseMs:     int64(seconds * 1000),
		changed:     make(chan struct{}),
		jobs:        map[string]map[string]any{},
		leases:      map[string]map[string]any{},
		receipts:    map[[2]string]map[string]any{},
		attempts:    map[string]int{},
		queuedAfter: map[string]int64{},
		done:        map[string]bool{},
		failBefore:  opts.FailResultsBeforeCommit,
		failAfter:   opts.FailResultsAfterCommit,
		issuer:      opts.Issuer,
		cosBucket:   opts.COSBucket,
		cosRegion:   opts.COSRegion,
	}
	if q.leaseMs < 1 {
		return nil, errors.New("lease duration must be positive")
	}
	if (opts.COSBucket == "") != (opts.COSRegion == "") {
		return nil, errors.New("COS requires a bucket and region")
	}
	for _, job := range jobs {
		if err := q.Enqueue(job); err != nil {
			return nil, err
		}
	}
	return q, nil
}

// MustJobQueue is NewJobQueue that panics on error.
func MustJobQueue(jobs []map[string]any, token string, opts QueueOptions) *JobQueue {
	q, err := NewJobQueue(jobs, token, opts)
	if err != nil {
		panic(err)
	}
	return q
}

// SetNow replaces the queue clock (Unix milliseconds); nil restores the wall
// clock. This replaces patching tests.mock_job_api.now_ms.
func (q *JobQueue) SetNow(now func() int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.now = now
}

// NowMs returns the queue clock.
func (q *JobQueue) NowMs() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.nowLocked()
}

func (q *JobQueue) nowLocked() int64 {
	if q.now != nil {
		return q.now()
	}
	return RealNowMs()
}

// Enqueue adds a fixture; it fails for invalid or duplicate fixtures.
func (q *JobQueue) Enqueue(job map[string]any) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !ValidFixture(job) {
		return errors.New("invalid or duplicate job fixture")
	}
	id, _ := job["jobId"].(string)
	if _, ok := q.jobs[id]; ok {
		return errors.New("invalid or duplicate job fixture")
	}
	q.jobs[id] = maps.Clone(job)
	q.order = append(q.order, id)
	return nil
}

// ValidFixture reports whether job is an acceptable queue fixture: exactly the
// fixture fields, an outputPrefix ending in /<tier>/, and a job that the
// worker's parser accepts once claim() appends a 32-character lease id.
func ValidFixture(job map[string]any) bool {
	if job == nil || len(job) != len(fixtureFields) {
		return false
	}
	for _, field := range fixtureFields {
		if _, ok := job[field]; !ok {
			return false
		}
	}
	prefix, ok := job["outputPrefix"].(string)
	if !ok || !strings.HasSuffix(prefix, "/"+fmt.Sprint(job["tier"])+"/") {
		return false
	}
	leaseID := strings.Repeat("0", 32)
	leased := maps.Clone(job)
	leased["outputPrefix"] = prefix + leaseID + "/"
	leased["leaseId"] = leaseID
	leased["leaseUntil"] = 1
	data, err := json.Marshal(leased)
	if err != nil {
		return false
	}
	_, err = api.ParseJobJSON(data)
	return err == nil
}

func (q *JobQueue) recordLocked(event Event) {
	q.events = append(q.events, event)
	close(q.changed)
	q.changed = make(chan struct{})
}

// Events returns a copy of the event log.
func (q *JobQueue) Events() []Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.events)
}

// WaitFor blocks until predicate(events) is true or timeout expires. It
// returns a copy of the events when the predicate held, otherwise nil. The
// predicate runs with the queue locked and must not call queue methods or
// retain the slice.
func (q *JobQueue) WaitFor(predicate func([]Event) bool, timeout time.Duration) []Event {
	ok := waitUntil(&q.mu, &q.changed, func() bool { return predicate(q.events) }, timeout)
	if !ok {
		return nil
	}
	return q.Events()
}

// Expire simulates server-side loss of the active lease. With requeue false
// the job is also marked done so it is never claimed again.
func (q *JobQueue) Expire(jobID string, requeue bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	lease, ok := q.leases[jobID]
	if !ok {
		return fmt.Errorf("no lease for %q", jobID)
	}
	lease["leaseUntil"] = q.nowLocked()
	if !requeue {
		q.done[jobID] = true
	}
	return nil
}

// Job returns a copy of the queued fixture.
func (q *JobQueue) Job(jobID string) (map[string]any, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	job, ok := q.jobs[jobID]
	return maps.Clone(job), ok
}

// JobCount returns the number of fixtures in the queue (including done ones).
func (q *JobQueue) JobCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.jobs)
}

// Lease returns a copy of the current lease record for jobID.
func (q *JobQueue) Lease(jobID string) (map[string]any, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lease, ok := q.leases[jobID]
	return maps.Clone(lease), ok
}

// LeaseUntil returns the leaseUntil of the current lease for jobID.
func (q *JobQueue) LeaseUntil(jobID string) (int64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lease, ok := q.leases[jobID]
	if !ok {
		return 0, false
	}
	until, _ := lease["leaseUntil"].(int64)
	return until, true
}

// Done returns the sorted ids of jobs that will never be claimed again.
func (q *JobQueue) Done() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Sorted(maps.Keys(q.done))
}

// QueuedAfter returns the retry backoff deadline for jobID.
func (q *JobQueue) QueuedAfter(jobID string) (int64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	value, ok := q.queuedAfter[jobID]
	return value, ok
}

// AttemptCount returns how many times jobID has been claimed.
func (q *JobQueue) AttemptCount(jobID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.attempts[jobID]
}

// SetDispatch installs a replacement for Dispatch used by the HTTP handler;
// nil restores the default. The replacement may call q.Dispatch.
func (q *JobQueue) SetDispatch(fn DispatchFunc) {
	q.dispatchMu.Lock()
	defer q.dispatchMu.Unlock()
	q.override = fn
}

// Calls returns every dispatch invocation made by the HTTP handler.
func (q *JobQueue) Calls() []DispatchCall {
	q.dispatchMu.Lock()
	defer q.dispatchMu.Unlock()
	return slices.Clone(q.calls)
}

// ResetCalls clears the recorded dispatch invocations.
func (q *JobQueue) ResetCalls() {
	q.dispatchMu.Lock()
	defer q.dispatchMu.Unlock()
	q.calls = nil
}

func (q *JobQueue) handlerDispatch(action string, body any, tier *string) (int, any) {
	q.dispatchMu.Lock()
	q.calls = append(q.calls, DispatchCall{Action: action, Body: body, Tier: tier})
	fn := q.override
	q.dispatchMu.Unlock()
	if fn == nil {
		fn = q.Dispatch
	}
	return fn(action, body, tier)
}

func errorBody(code string) map[string]any {
	return map[string]any{"error": code}
}

// Dispatch handles one decoded API request and returns (status, body); a nil
// body means an empty response.
func (q *JobQueue) Dispatch(action string, rawBody any, tier *string) (int, any) {
	body, ok := rawBody.(map[string]any)
	if !ok {
		return 400, errorBody("invalid_request")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.nowLocked()
	if action == "claim" {
		return q.claimLocked(body, now, tier)
	}
	jobID, ok1 := body["jobId"].(string)
	leaseID, ok2 := body["leaseId"].(string)
	if !ok1 || !ok2 {
		return 400, errorBody("invalid_request")
	}
	receipt, hasReceipt := q.receipts[[2]string{jobID, leaseID}]
	if action == "result" && hasReceipt && jsonEqual(receipt, body) {
		q.recordLocked(Event{Kind: "result_replayed", Result: body})
		return 204, nil
	}
	lease := q.leases[jobID]
	if lease == nil || leaseID != lease["leaseId"] || (action != "release" && lease["leaseUntil"].(int64) <= now) {
		q.recordLocked(Event{Kind: action + "_rejected", JobID: jobID, LeaseID: leaseID})
		return 409, errorBody("stale_lease")
	}
	if action == "credentials" {
		if !hasExactKeys(body, "jobId", "leaseId") || q.issuer == nil {
			return 400, errorBody("invalid_request")
		}
		q.recordLocked(Event{Kind: "credentials_issued", JobID: jobID, LeaseID: leaseID})
		credentials := q.issuer(maps.Clone(lease))
		if q.cosBucket == "" {
			return 200, credentials
		}
		if credentials == nil {
			return 500, errorBody("credentials_unavailable")
		}
		credentials = maps.Clone(credentials)
		credentials["storageProvider"] = "cos"
		credentials["bucket"] = q.cosBucket
		credentials["region"] = q.cosRegion
		return 200, credentials
	}
	if action == "renew" {
		if !hasExactKeys(body, "jobId", "leaseId") {
			return 400, errorBody("invalid_request")
		}
		lease["leaseUntil"] = now + q.leaseMs
		q.recordLocked(Event{Kind: "renewed", JobID: jobID, LeaseID: leaseID})
		return 200, map[string]any{"leaseUntil": lease["leaseUntil"]}
	}
	if action == "release" {
		if !hasExactKeys(body, "jobId", "leaseId") {
			return 400, errorBody("invalid_request")
		}
		delete(q.leases, jobID)
		q.attempts[jobID]--
		q.recordLocked(Event{Kind: "released", JobID: jobID, LeaseID: leaseID})
		return 204, nil
	}
	return q.resultLocked(body, lease, now)
}

func (q *JobQueue) claimLocked(body map[string]any, now int64, tier *string) (int, any) {
	var preferred string
	var supportsCOS bool
	for key, value := range body {
		var ok bool
		switch key {
		case "sourceKey":
			preferred, ok = value.(string)
		case "cos":
			supportsCOS, ok = value.(bool)
		}
		if !ok {
			return 400, errorBody("invalid_request")
		}
	}
	if q.cosBucket != "" && !supportsCOS {
		return 204, nil
	}
	tiers := []string{media.BaseTier, "720p", "1080p"}
	if tier != nil {
		tiers = strings.Split(*tier, ",")
		for _, candidate := range tiers {
			if !media.IsTier(candidate) {
				return 400, errorBody("invalid_request")
			}
		}
	}
	candidates := slices.Clone(q.order)
	rank := func(id string) int {
		job := q.jobs[id]
		jobTier := job["tier"].(string)
		if jobTier == media.BaseTier {
			return 0
		}
		if preferred != "" && job["sourceKey"] == preferred {
			return 1
		}
		return 2 + slices.Index(tiers, jobTier)
	}
	slices.SortStableFunc(candidates, func(a, b string) int { return rank(a) - rank(b) })
	for _, jobID := range candidates {
		job := q.jobs[jobID]
		if !slices.Contains(tiers, job["tier"].(string)) {
			continue
		}
		if q.done[jobID] || q.queuedAfter[jobID] > now {
			continue
		}
		if lease := q.leases[jobID]; lease != nil && lease["leaseUntil"].(int64) > now {
			continue
		}
		leaseID := newLeaseID()
		leased := maps.Clone(job)
		leased["outputPrefix"] = fmt.Sprint(job["outputPrefix"]) + leaseID + "/"
		leased["leaseId"] = leaseID
		leased["leaseUntil"] = now + q.leaseMs
		q.leases[jobID] = leased
		q.attempts[jobID]++
		q.recordLocked(Event{Kind: "claimed", Job: maps.Clone(leased)})
		return 200, maps.Clone(leased)
	}
	return 204, nil
}

func newLeaseID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40 // UUID version 4, like uuid.uuid4().hex
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

// ValidResult reports whether body is a well-formed result for lease.
func ValidResult(body map[string]any, lease map[string]any) bool {
	status := body["status"]
	switch status {
	case "skipped":
		return hasExactKeys(body, "jobId", "leaseId", "status", "reason") &&
			fmt.Sprint(lease["tier"]) != string(media.BaseTier) && body["reason"] == "source_resolution"
	case "failed":
		if !hasExactKeys(body, "jobId", "leaseId", "status", "error") {
			return false
		}
		failure, ok := body["error"].(map[string]any)
		if !ok || !hasExactKeys(failure, "code", "retryable") {
			return false
		}
		code, ok := failure["code"].(string)
		_, isBool := failure["retryable"].(bool)
		return ok && code != "" && isBool
	case "ready":
	default:
		return false
	}
	if !hasExactKeys(body, "jobId", "leaseId", "status", "durationMs", "manifestKey", "objectKeys") {
		return false
	}
	prefix := fmt.Sprint(lease["outputPrefix"])
	manifestKey := prefix + "manifest-" + fmt.Sprint(lease["tier"]) + ".mpd"
	keys, ok := body["objectKeys"].([]any)
	if !isPositiveInteger(body["durationMs"]) || body["manifestKey"] != manifestKey ||
		!ok || len(keys) < 2 || keys[len(keys)-1] != manifestKey {
		return false
	}
	seen := map[string]bool{}
	for i, raw := range keys {
		key, ok := raw.(string)
		if !ok || seen[key] {
			return false
		}
		seen[key] = true
		if i == len(keys)-1 {
			continue
		}
		rest, found := strings.CutPrefix(key, prefix)
		if !found || strings.Contains(rest, "/") || !strings.HasSuffix(key, ".mp4") {
			return false
		}
	}
	return true
}

func (q *JobQueue) resultLocked(body map[string]any, lease map[string]any, now int64) (int, any) {
	if !ValidResult(body, lease) {
		return 400, errorBody("invalid_result")
	}
	if q.failBefore > 0 {
		q.failBefore--
		q.recordLocked(Event{Kind: "result_unavailable", Result: body})
		return 503, errorBody("temporary_unavailable")
	}
	jobID := lease["jobId"].(string)
	leaseID := lease["leaseId"].(string)
	q.receipts[[2]string{jobID, leaseID}] = body
	delete(q.leases, jobID)
	retryable := false
	if body["status"] == "failed" {
		retryable, _ = body["error"].(map[string]any)["retryable"].(bool)
	}
	attempt := q.attempts[jobID]
	if retryable && attempt < 3 {
		q.queuedAfter[jobID] = now + 1000*int64(attempt)
	} else {
		q.done[jobID] = true
	}
	q.recordLocked(Event{Kind: "result_committed", Result: body, Job: maps.Clone(lease)})
	if q.failAfter > 0 {
		q.failAfter--
		q.recordLocked(Event{Kind: "result_response_lost", Result: body})
		return 503, errorBody("temporary_unavailable")
	}
	return 204, nil
}

func hasExactKeys(m map[string]any, keys ...string) bool {
	if len(m) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := m[key]; !ok {
			return false
		}
	}
	return true
}

// isPositiveInteger mirrors Python's `type(v) is int and v > 0` for decoded
// JSON: integer literals only (no fraction/exponent, no booleans).
func isPositiveInteger(v any) bool {
	switch n := v.(type) {
	case json.Number:
		s := string(n)
		if s == "" || strings.ContainsAny(s, ".eE-") {
			return false
		}
		return strings.Trim(s, "0") != ""
	case int:
		return n > 0
	case int64:
		return n > 0
	}
	return false
}

func jsonEqual(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// DecodeJSON decodes a single JSON value, keeping numbers as json.Number and
// rejecting trailing data.
func DecodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return value, nil
}

// Handler returns the HTTP handler serving the job API.
func (q *JobQueue) Handler() http.Handler {
	actions := map[string]string{
		Route + "/claim":       "claim",
		Route + "/renew":       "renew",
		Route + "/release":     "release",
		Route + "/result":      "result",
		Route + "/credentials": "credentials",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Unsupported method", http.StatusNotImplemented)
			return
		}
		action, ok := actions[r.RequestURI]
		if !ok {
			respondJSON(w, 404, errorBody("unknown_route"))
			return
		}
		auth := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+q.Token)) != 1 {
			respondJSON(w, 403, errorBody("forbidden"))
			return
		}
		length, err := strconv.Atoi(strings.TrimSpace(r.Header.Get("Content-Length")))
		if err != nil || length <= 0 || length > 16*1024*1024 {
			respondJSON(w, 400, errorBody("invalid_json"))
			return
		}
		data := make([]byte, length)
		n, _ := io.ReadFull(r.Body, data)
		body, err := DecodeJSON(data[:n])
		if err != nil {
			respondJSON(w, 400, errorBody("invalid_json"))
			return
		}
		var tier *string
		if values := r.Header.Values("X-Carbon-Tier"); action == "claim" && len(values) > 0 {
			tier = &values[0]
		}
		status, response := q.handlerDispatch(action, body, tier)
		respondJSON(w, status, response)
	})
}

func respondJSON(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	data, err := json.Marshal(body)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// waitUntil blocks until cond (evaluated with mu held) is true or timeout
// expires, re-evaluating whenever *ch is closed and replaced. It returns the
// final value of cond, like Python's Condition.wait_for.
func waitUntil(mu *sync.Mutex, ch *chan struct{}, cond func() bool, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		mu.Lock()
		if cond() {
			mu.Unlock()
			return true
		}
		wake := *ch
		mu.Unlock()
		select {
		case <-wake:
		case <-timer.C:
			mu.Lock()
			defer mu.Unlock()
			return cond()
		}
	}
}

// Gate is a goroutine-safe equivalent of Python's threading.Event.
type Gate struct {
	mu  sync.Mutex
	ch  chan struct{}
	set bool
}

// NewGate returns a gate that is initially set (open) or cleared.
func NewGate(set bool) *Gate {
	g := &Gate{ch: make(chan struct{})}
	if set {
		g.Set()
	}
	return g
}

// Set opens the gate and releases all waiters.
func (g *Gate) Set() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.set {
		close(g.ch)
		g.set = true
	}
}

// Clear closes the gate so that subsequent Wait calls block.
func (g *Gate) Clear() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.set {
		g.ch = make(chan struct{})
		g.set = false
	}
}

// IsSet reports whether the gate is open.
func (g *Gate) IsSet() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.set
}

// Wait blocks until the gate is set or timeout expires and reports whether
// the gate was set.
func (g *Gate) Wait(timeout time.Duration) bool {
	g.mu.Lock()
	ch := g.ch
	g.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return g.IsSet()
	}
}

// RunningServer serves handler on 127.0.0.1 with an ephemeral port. It
// returns the base URL (http://127.0.0.1:PORT) and an idempotent shutdown
// function that closes the listener and all connections.
func RunningServer(handler http.Handler) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	server := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			_ = server.Close()
			<-done
		})
	}
	return "http://" + listener.Addr().String(), shutdown, nil
}
