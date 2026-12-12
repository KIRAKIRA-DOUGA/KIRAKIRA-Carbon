// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func claimed(overrides map[string]any) map[string]any {
	leaseID := strings.Repeat("0", 32)
	job := map[string]any{
		"jobId": "prefixes", "assetId": strings.Repeat("a", 32), "tier": "540p",
		"sourceKey": "source/上传/画面 01.mp4", "sourceSize": 6, "sourceEtag": `"0123456789abcdef"`,
		"leaseId": leaseID, "leaseUntil": 1775000000000,
		"outputPrefix": "dash/" + strings.Repeat("a", 32) + "/" + strings.Repeat("b", 32) + "/540p/" + leaseID + "/",
	}
	for key, value := range overrides {
		job[key] = value
	}
	return job
}

func parse(t *testing.T, fields map[string]any) (Job, error) {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return ParseJobJSON(data)
}

func TestClaimBatch(t *testing.T) {
	first := claimed(nil)
	second := claimed(map[string]any{"jobId": "second", "tier": "720p", "leaseId": "new", "outputPrefix": "dash/720p/new/"})
	for _, tc := range []struct {
		name     string
		response any
		want     int
	}{
		{"legacy", first, 1},
		{"joint", map[string]any{"jobs": []any{first, second}}, 2},
		{"duplicate", map[string]any{"jobs": []any{first, first}}, 0},
		{"different source", map[string]any{"jobs": []any{claimed(map[string]any{"sourceSize": 100}), second}}, 0},
		{"over limit", map[string]any{"jobs": []any{first, second, first}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]int
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["maxTiers"] != 2 {
					t.Errorf("claim body: %v %v", body, err)
				}
				json.NewEncoder(w).Encode(tc.response)
			}))
			defer server.Close()
			jobs, err := NewClient(server.URL, "token", time.Second, nil).ClaimBatch("", 2)
			if len(jobs) != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("jobs=%v err=%v", jobs, err)
			}
		})
	}
}

func TestParseJobRequiresSeparateSourceAndDashPrefixes(t *testing.T) {
	job, err := parse(t, claimed(nil))
	if err != nil || job.SourceKey != "source/上传/画面 01.mp4" || job.SourceETag != "0123456789abcdef" {
		t.Fatalf("valid job rejected: %+v %v", job, err)
	}
	for _, key := range []string{"dash/movie.mp4", "/source/movie.mp4", "source/", "source/file/",
		"source//file", "source/./file", "source/../file", `source/dir\file`, "source/a\x01b"} {
		if _, err := parse(t, claimed(map[string]any{"sourceKey": key})); err == nil {
			t.Errorf("sourceKey %q accepted", key)
		}
	}
	leaseID := strings.Repeat("0", 32)
	for _, base := range []string{"source/540p/", "/dash/540p/", "dash-other/540p/", "dash/../540p/"} {
		if _, err := parse(t, claimed(map[string]any{"outputPrefix": base + leaseID + "/"})); err == nil {
			t.Errorf("outputPrefix %q accepted", base)
		}
	}
	if _, err := parse(t, claimed(map[string]any{"outputPrefix": "dash/", "leaseId": "dash"})); err == nil {
		t.Error("bare dash/ prefix accepted")
	}
}

func TestParseJobRejectsLooseTypes(t *testing.T) {
	for name, overrides := range map[string]map[string]any{
		"float size":      {"sourceSize": 6.5},
		"string size":     {"sourceSize": "6"},
		"bool size":       {"sourceSize": true},
		"zero size":       {"sourceSize": 0},
		"unsafe size":     {"sourceSize": float64(1 << 54)},
		"float lease":     {"leaseUntil": 1.5},
		"tier":            {"tier": "480p"},
		"job id":          {"jobId": "bad id"},
		"etag":            {"sourceEtag": `"bad etag"`},
		"etag quote":      {"sourceEtag": `"a"b"`},
		"missing etag":    {"sourceEtag": nil},
		"long source key": {"sourceKey": "source/" + strings.Repeat("x", 1024)},
	} {
		if _, err := parse(t, claimed(overrides)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestClaimValidatesReturnedTier(t *testing.T) {
	for _, tier := range []string{"540p", "720p", "1080p"} {
		t.Run(tier, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Carbon-Tier") != "540p,720p" || r.Header.Get("Authorization") != "Bearer token" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_ = json.NewEncoder(w).Encode(claimed(map[string]any{"tier": tier,
					"outputPrefix": "dash/a/b/" + tier + "/" + strings.Repeat("0", 32) + "/"}))
			}))
			defer server.Close()
			client := NewClient(server.URL, "token", time.Second, []string{"540p", "720p"})
			job, err := client.Claim("")
			if tier == "1080p" {
				var apiErr *Error
				if !errors.As(err, &apiErr) || apiErr.Code != "invalid_claim" {
					t.Fatalf("expected invalid_claim, got %v", err)
				}
			} else if err != nil || job.Tier != tier {
				t.Fatalf("expected %s, got %+v, %v", tier, job, err)
			}
		})
	}
}

func TestClaimSendsSourcePreference(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		want := map[string]any{"sourceKey": "source/example"}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !maps.Equal(body, want) {
			t.Errorf("claim body = %v, %v, want %v", body, err, want)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := NewClient(server.URL, "token", time.Second, nil)
	if job, err := client.Claim("source/example"); err != nil || job != nil {
		t.Fatalf("claim = %v, %v, want no job", job, err)
	}
}

func TestPostStatusMapping(t *testing.T) {
	cases := []struct {
		status    int
		code      string
		temporary bool
	}{
		{302, "http_302", false},
		{400, "http_400", false},
		{403, "http_403", false},
		{408, "http_408", true},
		{429, "http_429", true},
		{503, "http_503", true},
	}
	for _, c := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.status == 302 {
				http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
				return
			}
			w.WriteHeader(c.status)
		}))
		client := NewClient(server.URL, "token", time.Second, nil)
		_, err := client.Claim("")
		server.Close()
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Code != c.code || apiErr.Temporary != c.temporary {
			t.Errorf("status %d: got %#v", c.status, err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("x", 16*1024) + `"}`))
	}))
	defer server.Close()
	var apiErr *Error
	if _, err := NewClient(server.URL, "token", time.Second, nil).Claim(""); !errors.As(err, &apiErr) || apiErr.Code != "invalid_response" {
		t.Fatalf("oversized response: %v", err)
	}
}

func TestRenewAndResult(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		switch r.URL.Path {
		case Path + "/renew":
			if body["leaseId"] == "stale" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_, _ = w.Write([]byte(`{"leaseUntil": 1775000060000}`))
		case Path + "/result":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	client := NewClient(server.URL, "token", time.Second, nil)
	job := Job{JobID: "job", LeaseID: "lease"}
	if until, err := client.Renew(job); err != nil || until != 1775000060000 {
		t.Fatalf("renew %d %v", until, err)
	}
	job.LeaseID = "stale"
	if until, err := client.Renew(job); err != nil || until != 0 {
		t.Fatalf("stale renew %d %v", until, err)
	}
	if ok, err := client.Result(job, map[string]any{"status": "skipped", "reason": "source_resolution"}); err != nil || !ok {
		t.Fatalf("result %v %v", ok, err)
	}
	if last := bodies[len(bodies)-1]; last["jobId"] != "job" || last["status"] != "skipped" {
		t.Fatalf("result body %v", last)
	}
}

func TestTemporaryCredentialsAreRedacted(t *testing.T) {
	raw := []byte(`{"accessKeyId":"AK","secretAccessKey":"very-secret","sessionToken":"tok","expiresAt":1775000000000}`)
	credentials, err := parseTemporaryCredentials(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{fmt.Sprint(credentials), fmt.Sprintf("%v %+v %#v", credentials, credentials, credentials),
		fmt.Sprintf("%+v", LeaseCredentials{Source: credentials, Output: credentials})} {
		if strings.Contains(text, "very-secret") || strings.Contains(text, "tok") {
			t.Fatalf("credentials leaked: %s", text)
		}
	}
	for _, bad := range []string{`{}`, `{"accessKeyId":"AK","secretAccessKey":"s","sessionToken":"t","expiresAt":"1"}`,
		`{"accessKeyId":"A K","secretAccessKey":"s","sessionToken":"t","expiresAt":1}`} {
		if _, err := parseTemporaryCredentials([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestLeaseCredentialProviders(t *testing.T) {
	const keys = `{"accessKeyId":"AK","secretAccessKey":"SK","sessionToken":"token","expiresAt":1775000000000}`
	cases := []struct {
		name, provider string
		ok             bool
	}{
		{name: "legacy R2", ok: true},
		{name: "explicit R2", provider: "r2", ok: true},
		{name: "unsupported COS provider", provider: "cos"},
		{name: "unknown provider", provider: "other"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fields := map[string]any{"source": json.RawMessage(keys), "output": json.RawMessage(keys)}
			if c.provider != "" {
				fields["storageProvider"] = c.provider
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(fields)
			}))
			defer server.Close()
			client := NewClient(server.URL, "token", time.Second, nil)
			got, err := client.Credentials(Job{JobID: "job", LeaseID: "lease"})
			if !c.ok {
				var apiErr *Error
				if got != nil || !errors.As(err, &apiErr) || apiErr.Code != "invalid_credentials" {
					t.Fatalf("invalid credentials = %v, %v", got, err)
				}
				return
			}
			if err != nil || got == nil || got.Source.AccessKeyID != "AK" || got.Output.AccessKeyID != "AK" {
				t.Fatalf("credentials = %+v, %v", got, err)
			}
		})
	}
}
