// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"slices"
	"strings"
	"testing"
)

func argValue(args []string, name string) string {
	if index := slices.Index(args, name); index >= 0 && index+1 < len(args) {
		return args[index+1]
	}
	return ""
}

func TestNVENCEncoderArgs(t *testing.T) {
	profile, _ := Profile("1080p")
	cases := map[string]struct{ preset, cq string }{
		"":         {"p5", "30"},
		"fast":     {"p4", "32"},
		"balanced": {"p5", "30"},
		"quality":  {"p6", "28"},
	}
	for name, want := range cases {
		args, err := VideoEncoderArgs(VideoEncoding{Encoder: EncoderNVENCAV1, NVENCProfile: name}, profile, 6000, 360)
		if err != nil {
			t.Fatal(err)
		}
		checks := map[string]string{
			"-c:v": "av1_nvenc", "-preset": want.preset, "-tune": "hq", "-rc": "vbr", "-cq": want.cq, "-b:v": "0",
			"-maxrate:v:0": "6000k", "-bufsize:v:0": "12000k", "-forced-idr": "1", "-g": "360",
			"-force_key_frames:v:0": "expr:gte(t,n_forced*6)",
		}
		for flag, value := range checks {
			if got := argValue(args, flag); got != value {
				t.Errorf("profile %q: %s = %q, want %q (%v)", name, flag, got, value, args)
			}
		}
		if strings.Contains(strings.Join(args, " "), "svtav1") || slices.Contains(args, "-crf:v:0") {
			t.Errorf("profile %q leaked SVT-AV1 options: %v", name, args)
		}
	}
	if _, err := VideoEncoderArgs(VideoEncoding{Encoder: EncoderNVENCAV1, NVENCProfile: "turbo"}, profile, 1, 1); err == nil {
		t.Error("unknown NVENC profile accepted")
	}
	if _, err := VideoEncoderArgs(VideoEncoding{Encoder: "hevc_nvenc"}, profile, 1, 1); err == nil {
		t.Error("unknown encoder accepted")
	}
	if got := (VideoEncoding{Encoder: EncoderNVENCAV1}).pixelFormat(); got != "p010le" {
		t.Errorf("NVENC pixel format = %s", got)
	}
}

func TestSVTEncoderArgsUnchanged(t *testing.T) {
	profile, _ := Profile("540p")
	args, err := VideoEncoderArgs(VideoEncoding{}, profile, 1200, 180)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-crf:v:0", "33", "-maxrate:v:0", "1200k", "-force_key_frames:v:0", "expr:gte(t,n_forced*6)",
		"-c:v", "libsvtav1", "-preset", "6",
		"-svtav1-params", "rc=0:mbr-overshoot-pct=50:tune=0:enable-qm=1:qm-min=8:max-qp=50", "-g", "180",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("SVT-AV1 args changed:\n got %v\nwant %v", args, want)
	}
	if got := (VideoEncoding{}).pixelFormat(); got != "yuv420p10le" {
		t.Errorf("SVT pixel format = %s", got)
	}
}

func TestNVENCOpenFailureDetection(t *testing.T) {
	if !nvencOpenFailure([]byte("[av1_nvenc @ 0x1] No capable devices found")) {
		t.Error("missing device not detected")
	}
	if nvencOpenFailure([]byte("Invalid data found when processing input")) {
		t.Error("bad source misread as encoder failure")
	}
}
