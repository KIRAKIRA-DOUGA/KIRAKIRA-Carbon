// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"errors"
	"testing"
)

func TestJobLimit(t *testing.T) {
	const name = "CARBON_MAX_JOBS"
	for value, expected := range map[string]int{"": 0, "0": 0, "2": 2} {
		t.Setenv(name, value)
		if got, err := JobLimit(name); err != nil || got != expected {
			t.Errorf("%q: got %d, %v", value, got, err)
		}
	}
	for _, value := range []string{"-1", "1.5", "invalid"} {
		t.Setenv(name, value)
		var configErr *Error
		if _, err := JobLimit(name); !errors.As(err, &configErr) || configErr.Name != name {
			t.Errorf("%q: expected config error, got %v", value, err)
		}
	}
}

func TestWorkerTier(t *testing.T) {
	for value, expected := range map[string]string{"": "", "540p": "540p"} {
		t.Setenv("CARBON_TIER", value)
		if got, err := WorkerTier(); err != nil || got != expected {
			t.Errorf("%q: got %q, %v", value, got, err)
		}
	}
	t.Setenv("CARBON_TIER", "unknown")
	if _, err := WorkerTier(); err == nil {
		t.Fatal("unknown tier accepted")
	}
}

func TestEndpoint(t *testing.T) {
	cases := []struct {
		value     string
		local     bool
		allowPath bool
		ok        bool
	}{
		{"https://rosales.example/", false, false, true},
		{"https://rosales.example/api", false, true, true},
		{"https://rosales.example/api", false, false, false},
		{"http://rosales.example", true, false, false},
		{"http://127.0.0.1:8081", true, false, true},
		{"http://[::1]:8081", true, false, true},
		{"http://127.0.0.1:8081", false, false, false},
		{"https://user@rosales.example", false, false, false},
		{"https://rosales.example/?x=1", false, true, false},
		{"https://rosales.example/#x", false, true, false},
		{"https://rosales.example:0", false, false, false},
		{"https:///path", false, true, false},
	}
	for _, c := range cases {
		t.Setenv("ENDPOINT", c.value)
		_, err := Endpoint("ENDPOINT", c.local, c.allowPath)
		if (err == nil) != c.ok {
			t.Errorf("%q local=%v path=%v: err=%v", c.value, c.local, c.allowPath, err)
		}
	}
}

func TestFromEnvRequiresSeparateBuckets(t *testing.T) {
	for key, value := range map[string]string{
		"ROSALES_BASE_URL": "https://rosales.example", "ROSALES_WORKER_TOKEN": "token",
		"R2_ENDPOINT_URL": "https://r2.example", "R2_SOURCE_BUCKET": "same", "R2_DASH_BUCKET": "same",
		"R2_SOURCE_ACCESS_KEY_ID": "a", "R2_SOURCE_SECRET_ACCESS_KEY": "b",
		"R2_PLAYBACK_ACCESS_KEY_ID": "c", "R2_PLAYBACK_SECRET_ACCESS_KEY": "d",
	} {
		t.Setenv(key, value)
	}
	if _, err := FromEnv(); err == nil {
		t.Fatal("identical buckets accepted")
	}
	t.Setenv("R2_DASH_BUCKET", "dash")
	settings, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if settings.MaxJobs != 0 || settings.MaxSourceBytes != 8<<30 || settings.RenewInterval.Seconds() != 20 {
		t.Fatalf("defaults %+v", settings)
	}
	t.Setenv("CARBON_RENEW_SECONDS", "0")
	if _, err := FromEnv(); err == nil {
		t.Fatal("zero renew interval accepted")
	}
}
