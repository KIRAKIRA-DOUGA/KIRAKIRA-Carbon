// SPDX-License-Identifier: AGPL-3.0-only

// Package config parses Carbon's environment variables.
package config

import (
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

// Error names the invalid setting.
type Error struct{ Name string }

func (e *Error) Error() string { return e.Name }

// R2Credentials is one R2 access key pair.
type R2Credentials struct {
	AccessKey string
	SecretKey string
}

// Settings is the validated worker configuration.
type Settings struct {
	RosalesURL       string
	Token            string
	R2Endpoint       string
	R2SourceBucket   string
	R2DashBucket     string
	Source           R2Credentials
	Playback         R2Credentials
	WorkDir          string
	MaxSourceBytes   int64
	MaxOutputBytes   int64
	MinFreeBytes     int64
	MaxSourceSeconds float64
	MaxJobDuration   time.Duration
	RenewInterval    time.Duration
	HTTPTimeout      time.Duration
	// MaxJobs is 0 when unlimited.
	MaxJobs int
	// Tiers is empty when any tier may be claimed.
	Tiers []string
	// IdlePollInterval is 0 when an empty queue should end the worker.
	IdlePollInterval time.Duration
	// Video selects the AV1 encoder and NVENC profile.
	Video media.VideoEncoding
	// RequireNVENC refuses to start unless av1_nvenc is configured and passes a real encode probe.
	RequireNVENC bool
	// SkipStartupProbe skips the Go probe when the entrypoint has already checked NVENC.
	SkipStartupProbe bool
	// RosalesCredentials makes Carbon use short-lived R2 or COS credentials issued by Rosales per lease
	// instead of the long-lived R2_SOURCE_* / R2_PLAYBACK_* keys.
	RosalesCredentials bool
	// COSEndpointTemplate overrides the COS endpoint resolved from the lease region.
	COSEndpointTemplate string
	// MinDownloadRate is the slowest acceptable source download in bytes per second, measured after
	// DownloadGrace. 0 disables the check.
	MinDownloadRate int64
	DownloadGrace   time.Duration
	// NodeRejectURL is an optional node-local endpoint that asks the cluster to move this instance to
	// another node. Carbon calls it when the node is too slow to be worth keeping.
	NodeRejectURL string
}

// R2 credential modes for CARBON_R2_CREDENTIALS.
const (
	CredentialsStatic          = "static"
	CredentialsRosales         = "rosales"
	defaultCOSEndpointTemplate = "https://cos.{region}.myqcloud.com"
)

func boolean(name string) (bool, error) {
	switch strings.TrimSpace(os.Getenv(name)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, &Error{name}
}

func videoEncoding() (media.VideoEncoding, error) {
	encoder := strings.TrimSpace(os.Getenv("CARBON_VIDEO_ENCODER"))
	if encoder == "" {
		encoder = media.EncoderSVTAV1
	}
	if !media.IsVideoEncoder(encoder) {
		return media.VideoEncoding{}, &Error{"CARBON_VIDEO_ENCODER"}
	}
	profile := strings.TrimSpace(os.Getenv("CARBON_NVENC_PROFILE"))
	if profile == "" {
		profile = media.DefaultNVENCProfile
	}
	if _, ok := media.NVENCProfiles[profile]; !ok {
		return media.VideoEncoding{}, &Error{"CARBON_NVENC_PROFILE"}
	}
	return media.VideoEncoding{Encoder: encoder, NVENCProfile: profile}, nil
}

// Required returns a non-empty environment variable without control characters.
func Required(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < 32 || r == 127 }) {
		return "", &Error{name}
	}
	return value, nil
}

// Seconds parses a positive finite number of seconds.
func Seconds(name string, fallback float64) (float64, error) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) || value <= 0 {
		return 0, &Error{name}
	}
	return value, nil
}

func duration(name string, fallback float64) (time.Duration, error) {
	value, err := Seconds(name, fallback)
	if err != nil {
		return 0, err
	}
	if value > math.MaxInt64/float64(time.Second) {
		return time.Duration(math.MaxInt64), nil
	}
	// Keep sub-nanosecond limits positive so tiny test limits still expire at once.
	return max(time.Duration(value*float64(time.Second)), 1), nil
}

// ByteCount parses a positive integer byte count.
func ByteCount(name string, fallback int64) (int64, error) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		if err != nil && strings.Contains(err.Error(), "out of range") && !strings.HasPrefix(strings.TrimSpace(raw), "-") {
			// Larger than any disk: saturate instead of rejecting.
			return math.MaxInt64, nil
		}
		return 0, &Error{name}
	}
	return value, nil
}

// JobLimit parses CARBON_MAX_JOBS-style limits. Empty or 0 means unlimited (0).
func JobLimit(name string) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, &Error{name}
	}
	return value, nil
}

// WorkerTiers parses CARBON_TIER. Empty means any tier.
func WorkerTiers() ([]string, error) {
	const name = "CARBON_TIER"
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, nil
	}
	var tiers []string
	for _, tier := range strings.Split(raw, ",") {
		tier = strings.TrimSpace(tier)
		if !media.IsTier(tier) {
			return nil, &Error{name}
		}
		if !slices.Contains(tiers, tier) {
			tiers = append(tiers, tier)
		}
	}
	return tiers, nil
}

func idlePollInterval() (time.Duration, error) {
	const name = "CARBON_IDLE_POLL_SECONDS"
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(seconds, 0) || math.IsNaN(seconds) || seconds < 0 {
		return 0, &Error{name}
	}
	if seconds == 0 {
		return 0, nil
	}
	if seconds >= math.MaxInt64/float64(time.Second) {
		return time.Duration(math.MaxInt64), nil
	}
	return max(time.Duration(seconds*float64(time.Second)), 1), nil
}

// Endpoint validates an HTTPS base URL (or loopback HTTP when localHTTP is set).
func Endpoint(name string, localHTTP, allowPath bool) (string, error) {
	value, err := Required(name)
	if err != nil {
		return "", err
	}
	return validateEndpoint(name, value, localHTTP, allowPath)
}

func validateEndpoint(name, value string, localHTTP, allowPath bool) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" {
		return "", &Error{name}
	}
	host := parsed.Hostname()
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number <= 0 || number > 65535 {
			return "", &Error{name}
		}
	}
	if host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		strings.ContainsAny(value, "?#") || (!allowPath && parsed.Path != "" && parsed.Path != "/") {
		return "", &Error{name}
	}
	loopback := false
	if ip := net.ParseIP(host); ip != nil {
		loopback = ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)
	}
	if parsed.Scheme != "https" && !(localHTTP && parsed.Scheme == "http" && loopback) {
		return "", &Error{name}
	}
	return strings.TrimRight(value, "/"), nil
}

// COSEndpoint resolves the bucket-independent endpoint for a lease's validated region.
func (s Settings) COSEndpoint(region string) string {
	template := s.COSEndpointTemplate
	if template == "" {
		template = defaultCOSEndpointTemplate
	}
	return strings.ReplaceAll(template, "{region}", region)
}

func credentials(role string) (R2Credentials, error) {
	access, err := Required("R2_" + role + "_ACCESS_KEY_ID")
	if err != nil {
		return R2Credentials{}, err
	}
	secret, err := Required("R2_" + role + "_SECRET_ACCESS_KEY")
	if err != nil {
		return R2Credentials{}, err
	}
	return R2Credentials{access, secret}, nil
}

// FromEnv loads and validates all settings.
func FromEnv() (Settings, error) {
	var s Settings
	var err error
	localHTTP := os.Getenv("CARBON_ALLOW_LOCAL_HTTP") == "true"
	if s.RosalesURL, err = Endpoint("ROSALES_BASE_URL", localHTTP, true); err != nil {
		return s, err
	}
	if s.Token, err = Required("ROSALES_WORKER_TOKEN"); err != nil {
		return s, err
	}
	const cosEndpointName = "CARBON_COS_ENDPOINT_TEMPLATE"
	cosEndpoint := strings.TrimSpace(os.Getenv(cosEndpointName))
	switch mode := strings.TrimSpace(os.Getenv("CARBON_R2_CREDENTIALS")); mode {
	case "", CredentialsStatic:
		if os.Getenv("VIDEO_UPLOAD_STORAGE_PROVIDER") == "cos" || cosEndpoint != "" {
			return s, &Error{"COS requires CARBON_R2_CREDENTIALS=rosales"}
		}
		if s.Source, err = credentials("SOURCE"); err != nil {
			return s, err
		}
		if s.Playback, err = credentials("PLAYBACK"); err != nil {
			return s, err
		}
	case CredentialsRosales:
		// Long-lived R2 keys stay with Rosales; refuse a node that was given them anyway.
		for _, name := range []string{"R2_SOURCE_ACCESS_KEY_ID", "R2_SOURCE_SECRET_ACCESS_KEY",
			"R2_PLAYBACK_ACCESS_KEY_ID", "R2_PLAYBACK_SECRET_ACCESS_KEY"} {
			if os.Getenv(name) != "" {
				return s, &Error{name + " must be empty when CARBON_R2_CREDENTIALS=rosales"}
			}
		}
		s.RosalesCredentials = true
	default:
		return s, &Error{"CARBON_R2_CREDENTIALS"}
	}
	if !s.RosalesCredentials || os.Getenv("R2_ENDPOINT_URL") != "" {
		if s.R2Endpoint, err = Endpoint("R2_ENDPOINT_URL", localHTTP, false); err != nil {
			return s, err
		}
	}
	if !s.RosalesCredentials || os.Getenv("R2_SOURCE_BUCKET") != "" {
		if s.R2SourceBucket, err = Required("R2_SOURCE_BUCKET"); err != nil {
			return s, err
		}
	}
	if !s.RosalesCredentials || os.Getenv("R2_DASH_BUCKET") != "" {
		if s.R2DashBucket, err = Required("R2_DASH_BUCKET"); err != nil {
			return s, err
		}
	}
	if s.R2SourceBucket != "" && s.R2SourceBucket == s.R2DashBucket {
		return s, &Error{"R2_SOURCE_BUCKET and R2_DASH_BUCKET must differ"}
	}
	if cosEndpoint != "" {
		s.COSEndpointTemplate = cosEndpoint
		if _, err := validateEndpoint(cosEndpointName, s.COSEndpoint("ap-singapore"), localHTTP, false); err != nil {
			return s, err
		}
		s.COSEndpointTemplate = strings.TrimRight(cosEndpoint, "/")
	}
	if s.Video, err = videoEncoding(); err != nil {
		return s, err
	}
	if s.RequireNVENC, err = boolean("CARBON_REQUIRE_NVENC"); err != nil {
		return s, err
	}
	if s.SkipStartupProbe, err = boolean("CARBON_SKIP_STARTUP_PROBE"); err != nil {
		return s, err
	}
	if s.RequireNVENC && s.Video.Encoder != media.EncoderNVENCAV1 {
		// Never fall back to the slow CPU encoder on a billed GPU node.
		return s, &Error{"CARBON_VIDEO_ENCODER must be av1_nvenc when CARBON_REQUIRE_NVENC=true"}
	}
	workDir := os.Getenv("CARBON_WORK_DIR")
	if workDir == "" {
		workDir = "/data/work"
	}
	if s.WorkDir, err = filepath.Abs(workDir); err != nil {
		return s, &Error{"CARBON_WORK_DIR"}
	}
	if s.MaxSourceBytes, err = ByteCount("CARBON_MAX_SOURCE_BYTES", 8<<30); err != nil {
		return s, err
	}
	if s.MaxOutputBytes, err = ByteCount("CARBON_MAX_OUTPUT_BYTES", 8<<30); err != nil {
		return s, err
	}
	if s.MinFreeBytes, err = ByteCount("CARBON_MIN_FREE_BYTES", 2<<30); err != nil {
		return s, err
	}
	if s.MaxSourceSeconds, err = Seconds("CARBON_MAX_SOURCE_SECONDS", 10800); err != nil {
		return s, err
	}
	if s.MaxJobDuration, err = duration("CARBON_MAX_JOB_SECONDS", 21600); err != nil {
		return s, err
	}
	if s.RenewInterval, err = duration("CARBON_RENEW_SECONDS", 20); err != nil {
		return s, err
	}
	if s.HTTPTimeout, err = duration("CARBON_HTTP_TIMEOUT_SECONDS", 10); err != nil {
		return s, err
	}
	if s.MaxJobs, err = JobLimit("CARBON_MAX_JOBS"); err != nil {
		return s, err
	}
	if s.Tiers, err = WorkerTiers(); err != nil {
		return s, err
	}
	if s.IdlePollInterval, err = idlePollInterval(); err != nil {
		return s, err
	}
	if raw := strings.TrimSpace(os.Getenv("CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND")); raw != "" && raw != "0" {
		if s.MinDownloadRate, err = ByteCount("CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND", 0); err != nil {
			return s, err
		}
	}
	if s.DownloadGrace, err = duration("CARBON_DOWNLOAD_GRACE_SECONDS", 60); err != nil {
		return s, err
	}
	if reject := strings.TrimSpace(os.Getenv("CARBON_NODE_REJECT_URL")); reject != "" {
		parsed, err := url.Parse(reject)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
			return s, &Error{"CARBON_NODE_REJECT_URL"}
		}
		s.NodeRejectURL = reject
	}
	return s, nil
}
