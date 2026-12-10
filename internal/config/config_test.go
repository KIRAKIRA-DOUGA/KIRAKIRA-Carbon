// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"errors"
	"slices"
	"testing"
	"time"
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

func TestWorkerTiers(t *testing.T) {
	for value, expected := range map[string][]string{
		"": nil, "540p": {"540p"}, "720p, 540p,720p": {"720p", "540p"},
	} {
		t.Setenv("CARBON_TIER", value)
		if got, err := WorkerTiers(); err != nil || !slices.Equal(got, expected) {
			t.Errorf("%q: got %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"unknown", "540p,480p", "540p,", ","} {
		t.Setenv("CARBON_TIER", value)
		if _, err := WorkerTiers(); err == nil {
			t.Errorf("invalid tiers %q accepted", value)
		}
	}
}

func TestIdlePollInterval(t *testing.T) {
	const name = "CARBON_IDLE_POLL_SECONDS"
	for value, expected := range map[string]time.Duration{"": 0, "0": 0, "5": 5 * time.Second, "0.5": 500 * time.Millisecond} {
		t.Setenv(name, value)
		if got, err := idlePollInterval(); err != nil || got != expected {
			t.Errorf("%q: got %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"-1", "NaN", "Inf", "invalid"} {
		t.Setenv(name, value)
		if _, err := idlePollInterval(); err == nil {
			t.Errorf("invalid idle polling interval %q accepted", value)
		}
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

func TestEncoderAndCredentialSettings(t *testing.T) {
	base := map[string]string{
		"ROSALES_BASE_URL": "https://rosales.example", "ROSALES_WORKER_TOKEN": "token",
		"R2_ENDPOINT_URL": "https://r2.example", "R2_SOURCE_BUCKET": "source", "R2_DASH_BUCKET": "dash",
	}
	for key, value := range base {
		t.Setenv(key, value)
	}
	for _, key := range []string{"R2_SOURCE_ACCESS_KEY_ID", "R2_SOURCE_SECRET_ACCESS_KEY", "R2_PLAYBACK_ACCESS_KEY_ID", "R2_PLAYBACK_SECRET_ACCESS_KEY"} {
		t.Setenv(key, "")
	}
	t.Setenv("CARBON_R2_CREDENTIALS", "rosales")
	t.Setenv("CARBON_VIDEO_ENCODER", "av1_nvenc")
	t.Setenv("CARBON_NVENC_PROFILE", "")
	t.Setenv("CARBON_REQUIRE_NVENC", "true")
	t.Setenv("CARBON_SKIP_STARTUP_PROBE", "true")
	settings, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.RosalesCredentials || !settings.RequireNVENC || !settings.SkipStartupProbe || settings.Video.Encoder != "av1_nvenc" || settings.Video.NVENCProfile != "balanced" {
		t.Fatalf("settings %+v", settings)
	}
	for name, value := range map[string]string{
		"CARBON_VIDEO_ENCODER": "hevc_nvenc", "CARBON_NVENC_PROFILE": "turbo",
		"CARBON_REQUIRE_NVENC": "yes", "CARBON_SKIP_STARTUP_PROBE": "yes", "CARBON_R2_CREDENTIALS": "sts",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			var configErr *Error
			if _, err := FromEnv(); !errors.As(err, &configErr) {
				t.Fatalf("%s=%s accepted", name, value)
			}
		})
	}
	t.Run("no CPU fallback", func(t *testing.T) {
		t.Setenv("CARBON_VIDEO_ENCODER", "libsvtav1")
		if _, err := FromEnv(); err == nil {
			t.Fatal("CARBON_REQUIRE_NVENC accepted libsvtav1")
		}
	})
	t.Run("download floor", func(t *testing.T) {
		t.Setenv("CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND", "2097152")
		t.Setenv("CARBON_DOWNLOAD_GRACE_SECONDS", "45")
		t.Setenv("CARBON_NODE_REJECT_URL", "http://169.254.169.254/v1/reallocate")
		got, err := FromEnv()
		if err != nil || got.MinDownloadRate != 2<<20 || got.DownloadGrace.Seconds() != 45 || got.NodeRejectURL == "" {
			t.Fatalf("settings %+v err %v", got, err)
		}
		t.Setenv("CARBON_NODE_REJECT_URL", "file:///etc/passwd")
		if _, err := FromEnv(); err == nil {
			t.Fatal("non-HTTP reject URL accepted")
		}
	})
	t.Run("long-lived keys refused", func(t *testing.T) {
		t.Setenv("R2_PLAYBACK_SECRET_ACCESS_KEY", "permanent")
		if _, err := FromEnv(); err == nil {
			t.Fatal("rosales credential mode accepted a long-lived key")
		}
	})
}

func TestCOSCredentialSettings(t *testing.T) {
	for key, value := range map[string]string{
		"ROSALES_BASE_URL": "https://rosales.example", "ROSALES_WORKER_TOKEN": "token",
		"CARBON_R2_CREDENTIALS": "rosales", "CARBON_COS_ENDPOINT_TEMPLATE": "",
		"CARBON_ALLOW_LOCAL_HTTP": "", "VIDEO_UPLOAD_STORAGE_PROVIDER": "cos",
		"R2_ENDPOINT_URL": "", "R2_SOURCE_BUCKET": "", "R2_DASH_BUCKET": "",
		"R2_SOURCE_ACCESS_KEY_ID": "", "R2_SOURCE_SECRET_ACCESS_KEY": "",
		"R2_PLAYBACK_ACCESS_KEY_ID": "", "R2_PLAYBACK_SECRET_ACCESS_KEY": "",
	} {
		t.Setenv(key, value)
	}
	settings, err := FromEnv()
	if err != nil || !settings.RosalesCredentials || settings.R2Endpoint != "" ||
		settings.COSEndpoint("ap-singapore") != "https://cos.ap-singapore.myqcloud.com" {
		t.Fatalf("pure COS settings = %+v, %v", settings, err)
	}
	t.Run("static and COS", func(t *testing.T) {
		t.Setenv("CARBON_R2_CREDENTIALS", "static")
		if _, err := FromEnv(); err == nil || err.Error() != "COS requires CARBON_R2_CREDENTIALS=rosales" {
			t.Fatalf("static and COS = %v", err)
		}
	})
	t.Run("template expansion", func(t *testing.T) {
		t.Setenv("CARBON_COS_ENDPOINT_TEMPLATE", "https://cos.{region}.example/")
		settings, err := FromEnv()
		if err != nil || settings.COSEndpoint("ap-singapore") != "https://cos.ap-singapore.example" {
			t.Fatalf("template = %q, %v", settings.COSEndpoint("ap-singapore"), err)
		}
	})
	t.Run("loopback fixture", func(t *testing.T) {
		const endpoint = "http://127.0.0.1:8081"
		t.Setenv("CARBON_COS_ENDPOINT_TEMPLATE", endpoint)
		if _, err := FromEnv(); err == nil {
			t.Fatal("loopback HTTP enabled by default")
		}
		t.Setenv("CARBON_ALLOW_LOCAL_HTTP", "true")
		settings, err := FromEnv()
		if err != nil || settings.COSEndpoint("ap-singapore") != endpoint {
			t.Fatalf("fixture endpoint = %q, %v", settings.COSEndpoint("ap-singapore"), err)
		}
	})
}
