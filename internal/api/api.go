// SPDX-License-Identifier: AGPL-3.0-only

// Package api is the Rosales Job API client.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

// Path is the Rosales route prefix for Carbon jobs.
const Path = "/video/asset/carbon/jobs"

const (
	maxSafeInteger  = 1<<53 - 1
	maxResponseSize = 16 * 1024
	sourcePrefix    = "source/"
	outputPrefix    = "dash/"
)

var (
	identifier  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	etagPattern = regexp.MustCompile(`^[\x21\x23-\x7e]{1,128}$`)
)

// Error is a Job API failure. Temporary errors may be retried.
type Error struct {
	Code      string
	Temporary bool
}

func (e *Error) Error() string { return e.Code }

// ErrorCode returns the machine-readable code used in logs.
func (e *Error) ErrorCode() string { return e.Code }

// ETagValue strips quotes from an ETag and validates it.
func ETagValue(value string) (string, error) {
	if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
		value = value[1 : len(value)-1]
	}
	if !etagPattern.MatchString(value) {
		return "", errors.New("ETag")
	}
	return value, nil
}

// LeaseDeadline converts a Unix millisecond lease expiry to a local monotonic deadline.
func LeaseDeadline(leaseUntil int64) time.Time {
	return time.Now().Add(time.Until(time.UnixMilli(leaseUntil)))
}

// Job is a claimed transcoding job.
type Job struct {
	JobID        string
	AssetID      string
	Tier         string
	SourceKey    string
	SourceSize   int64
	SourceETag   string
	LeaseID      string
	LeaseUntil   int64
	OutputPrefix string
}

// strictInt accepts JSON integers only (no floats, strings or booleans).
func strictInt(raw json.RawMessage, name string) (int64, error) {
	// json.Number also decodes quoted strings; require a bare JSON number token.
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] < '0' || trimmed[0] > '9' {
		return 0, errors.New(name)
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, errors.New(name)
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return 0, errors.New(name)
	}
	value, err := number.Int64()
	if err != nil || value <= 0 || value > maxSafeInteger {
		return 0, errors.New(name)
	}
	return value, nil
}

func stringField(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", errors.New(name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errors.New(name)
	}
	return value, nil
}

func identifierField(fields map[string]json.RawMessage, name string) (string, error) {
	value, err := stringField(fields, name)
	if err != nil || !identifier.MatchString(value) {
		return "", errors.New(name)
	}
	return value, nil
}

func validSourceKey(key string) bool {
	if !utf8.ValidString(key) || len(key) == 0 || len(key) > 1024 || !strings.HasPrefix(key, sourcePrefix) {
		return false
	}
	for _, char := range key {
		if char < 32 || char == 127 {
			return false
		}
	}
	if strings.Contains(key, `\`) {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validOutputPrefix(prefix, leaseID string) bool {
	components := strings.Split(prefix, "/")
	if utf8.RuneCountInString(prefix) > 900 || len(components) < 3 || !strings.HasPrefix(prefix, outputPrefix) {
		return false
	}
	if components[len(components)-2] != leaseID || components[len(components)-1] != "" {
		return false
	}
	for _, part := range components[:len(components)-1] {
		if !identifier.MatchString(part) {
			return false
		}
	}
	return true
}

// ParseJob validates a claim response object.
func ParseJob(fields map[string]json.RawMessage) (Job, error) {
	var job Job
	var err error
	if job.JobID, err = identifierField(fields, "jobId"); err != nil {
		return Job{}, err
	}
	if job.AssetID, err = identifierField(fields, "assetId"); err != nil {
		return Job{}, err
	}
	if job.LeaseID, err = identifierField(fields, "leaseId"); err != nil {
		return Job{}, err
	}
	if job.Tier, err = stringField(fields, "tier"); err != nil || !media.IsTier(job.Tier) {
		return Job{}, errors.New("tier")
	}
	if job.SourceSize, err = strictInt(fields["sourceSize"], "sourceSize"); err != nil {
		return Job{}, err
	}
	if job.SourceKey, err = stringField(fields, "sourceKey"); err != nil || !validSourceKey(job.SourceKey) {
		return Job{}, errors.New("sourceKey")
	}
	etag, err := stringField(fields, "sourceEtag")
	if err != nil {
		return Job{}, err
	}
	if job.OutputPrefix, err = stringField(fields, "outputPrefix"); err != nil || !validOutputPrefix(job.OutputPrefix, job.LeaseID) {
		return Job{}, errors.New("outputPrefix")
	}
	if job.SourceETag, err = ETagValue(etag); err != nil {
		return Job{}, err
	}
	if job.LeaseUntil, err = strictInt(fields["leaseUntil"], "leaseUntil"); err != nil {
		return Job{}, err
	}
	return job, nil
}

// ParseJobJSON validates a raw claim response body.
func ParseJobJSON(data []byte) (Job, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return Job{}, errors.New("invalid job")
	}
	return ParseJob(fields)
}

// LeaseFields identifies the job lease in requests.
func (job Job) LeaseFields() map[string]any {
	return map[string]any{"jobId": job.JobID, "leaseId": job.LeaseID}
}

// Client talks to the Rosales Job API.
type Client struct {
	BaseURL string
	Token   string
	Tiers   []string
	HTTP    *http.Client
}

// NewClient builds a client that never follows redirects and ignores proxy settings.
func NewClient(baseURL, token string, timeout time.Duration, tiers []string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		BaseURL: baseURL,
		Token:   token,
		Tiers:   slices.Clone(tiers),
		HTTP: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func temporaryStatus(status int) bool {
	return status == 408 || status == 429 || (status >= 500 && status < 600)
}

// post sends one Job API request and returns the status and decoded JSON object.
func (c *Client) post(ctx context.Context, action string, body map[string]any) (int, map[string]json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, &Error{Code: "invalid_request"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+Path+"/"+action, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, &Error{Code: "network", Temporary: true}
	}
	request.Header.Set("Authorization", "Bearer "+c.Token)
	request.Header.Set("Content-Type", "application/json")
	if action == "claim" && len(c.Tiers) != 0 {
		request.Header.Set("X-Carbon-Tier", strings.Join(c.Tiers, ","))
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return 0, nil, &Error{Code: "network", Temporary: true}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == 204:
		return 204, nil, nil
	case response.StatusCode == 200:
		raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
		if err != nil {
			return 0, nil, &Error{Code: "network", Temporary: true}
		}
		if len(raw) > maxResponseSize {
			return 0, nil, &Error{Code: "invalid_response"}
		}
		var parsed map[string]json.RawMessage
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
			return 0, nil, &Error{Code: "invalid_response"}
		}
		return 200, parsed, nil
	case response.StatusCode == 409:
		return 409, nil, nil
	case response.StatusCode >= 300:
		// Redirects are never followed; they surface as permanent configuration errors.
		return 0, nil, &Error{Code: fmt.Sprintf("http_%d", response.StatusCode), Temporary: temporaryStatus(response.StatusCode)}
	default:
		return 0, nil, &Error{Code: "invalid_response"}
	}
}

// Claim leases the next job, preferring sourceKey when it is not empty. It returns nil when the queue is empty.
func (c *Client) Claim(sourceKey string) (*Job, error) {
	jobs, err := c.ClaimBatch(sourceKey, 1)
	if err != nil || len(jobs) == 0 {
		return nil, err
	}
	return &jobs[0], nil
}

// ClaimBatch accepts a legacy single job or a bounded set of distinct leases for one source.
func (c *Client) ClaimBatch(sourceKey string, limit int) ([]Job, error) {
	invalid := &Error{Code: "invalid_claim"}
	if limit < 1 || limit > 3 {
		return nil, invalid
	}
	body := map[string]any{}
	if limit > 1 {
		body["maxTiers"] = limit
	}
	if sourceKey != "" {
		body["sourceKey"] = sourceKey
	}
	status, fields, err := c.post(context.Background(), "claim", body)
	if err != nil {
		return nil, err
	}
	if status == 204 {
		return nil, nil
	}
	if status != 200 {
		return nil, invalid
	}
	rows := []map[string]json.RawMessage{fields}
	if raw, ok := fields["jobs"]; ok {
		if json.Unmarshal(raw, &rows) != nil || len(rows) < 2 || len(rows) > limit {
			return nil, invalid
		}
	}
	var jobs []Job
	for _, row := range rows {
		job, err := ParseJob(row)
		if err != nil || (len(c.Tiers) > 0 && !slices.Contains(c.Tiers, job.Tier)) {
			return nil, invalid
		}
		for _, prev := range jobs {
			if job.JobID == prev.JobID || job.LeaseID == prev.LeaseID || job.Tier == prev.Tier ||
				job.SourceKey != prev.SourceKey || job.AssetID != prev.AssetID || job.SourceETag != prev.SourceETag || job.SourceSize != prev.SourceSize {
				return nil, invalid
			}
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// Renew extends the lease. It returns 0 when the lease is gone.
func (c *Client) Renew(job Job) (int64, error) {
	status, fields, err := c.post(context.Background(), "renew", job.LeaseFields())
	if err != nil {
		return 0, err
	}
	if status == 409 {
		return 0, nil
	}
	if status == 200 {
		if value, err := strictInt(fields["leaseUntil"], "leaseUntil"); err == nil {
			return value, nil
		}
	}
	return 0, &Error{Code: "invalid_renewal"}
}

// Release returns the current lease to the queue. A stale lease needs no further cleanup.
func (c *Client) Release(ctx context.Context, job Job) error {
	status, _, err := c.post(ctx, "release", job.LeaseFields())
	if err != nil {
		return err
	}
	if status != 204 && status != 409 {
		return &Error{Code: "invalid_release_response"}
	}
	return nil
}

// TemporaryCredentials is one short-lived object storage credential scoped to the current lease.
type TemporaryCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time
}

// String keeps credentials out of logs and error messages.
func (TemporaryCredentials) String() string { return "TemporaryCredentials{redacted}" }

// GoString keeps credentials out of %#v output.
func (c TemporaryCredentials) GoString() string { return c.String() }

// LeaseCredentials holds the source read and DASH write credentials of one lease.
type LeaseCredentials struct {
	// Source may only read the job's sourceKey.
	Source TemporaryCredentials
	// Output may only write objects under the job's outputPrefix.
	Output TemporaryCredentials
}

func parseTemporaryCredentials(raw json.RawMessage) (TemporaryCredentials, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return TemporaryCredentials{}, errors.New("credentials")
	}
	var credentials TemporaryCredentials
	for name, target := range map[string]*string{
		"accessKeyId": &credentials.AccessKeyID, "secretAccessKey": &credentials.SecretAccessKey,
		"sessionToken": &credentials.SessionToken,
	} {
		value, err := stringField(fields, name)
		if err != nil || value == "" || len(value) > 4096 || strings.ContainsFunc(value, func(r rune) bool { return r <= 32 || r >= 127 }) {
			return TemporaryCredentials{}, errors.New(name)
		}
		*target = value
	}
	expires, err := strictInt(fields["expiresAt"], "expiresAt")
	if err != nil {
		return TemporaryCredentials{}, err
	}
	credentials.Expires = time.UnixMilli(expires)
	return credentials, nil
}

// Credentials requests short-lived storage credentials for the job's lease. It returns nil when the lease is gone.
func (c *Client) Credentials(job Job) (*LeaseCredentials, error) {
	status, fields, err := c.post(context.Background(), "credentials", job.LeaseFields())
	if err != nil {
		return nil, err
	}
	if status == 409 {
		return nil, nil
	}
	if status == 200 {
		source, errSource := parseTemporaryCredentials(fields["source"])
		output, errOutput := parseTemporaryCredentials(fields["output"])
		if errSource == nil && errOutput == nil {
			credentials := &LeaseCredentials{Source: source, Output: output}
			if fields["storageProvider"] == nil {
				return credentials, nil
			}
			provider, providerErr := stringField(fields, "storageProvider")
			if providerErr == nil && provider == "r2" {
				return credentials, nil
			}
		}
	}
	return nil, &Error{Code: "invalid_credentials"}
}

// Result reports a job result. It returns false when the lease is stale.
func (c *Client) Result(job Job, result map[string]any) (bool, error) {
	body := job.LeaseFields()
	for key, value := range result {
		body[key] = value
	}
	status, _, err := c.post(context.Background(), "result", body)
	if err != nil {
		return false, err
	}
	if status != 204 && status != 409 {
		return false, &Error{Code: "invalid_result_response"}
	}
	return status == 204, nil
}
