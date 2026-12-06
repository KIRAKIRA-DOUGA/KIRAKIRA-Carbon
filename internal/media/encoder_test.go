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
			"-force_key_frames:v:0": "expr:gte(t,n_forced*6)", "-multipass": "qres",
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

func TestHardwareDecodeSelection(t *testing.T) {
	nvenc := VideoEncoding{Encoder: EncoderNVENCAV1}
	cases := []struct {
		encoding VideoEncoding
		codec    string
		pixFmt   string
		want     bool
	}{
		{nvenc, "vp9", "yuv420p", true},
		{nvenc, "hevc", "yuv420p10le", true},
		{nvenc, "h264", "yuvj420p", true},
		{nvenc, "av1", "yuv420p", true},
		{nvenc, "h264", "yuv422p", false},       // NVDEC on consumer GPUs has no 4:2:2 for H.264
		{nvenc, "prores", "yuv422p10le", false}, // no hardware decoder
		{nvenc, "mpeg4", "yuv420p", false},
		{VideoEncoding{}, "vp9", "yuv420p", false}, // CPU encoder keeps CPU decode
		{VideoEncoding{Encoder: EncoderNVENCAV1, cpuDecode: true}, "vp9", "yuv420p", false},
	}
	for _, c := range cases {
		video := Stream{CodecName: c.codec, PixFmt: c.pixFmt}
		if got := c.encoding.HardwareDecode(video); got != c.want {
			t.Errorf("%s/%s encoder=%q cpu=%v: hardware decode %v, want %v", c.codec, c.pixFmt, c.encoding.Encoder, c.encoding.cpuDecode, got, c.want)
		}
		input := strings.Join(c.encoding.inputArgs(video), " ")
		filter := c.encoding.scaleFilter(video, "W", "H")
		if c.want {
			if input != "-hwaccel cuda -hwaccel_output_format cuda -extra_hw_frames 8" || filter != "scale_cuda=w=W:h=H:format=p010le:interp_algo=lanczos" {
				t.Errorf("%s: input %q filter %q", c.codec, input, filter)
			}
		} else if input != "" || filter != "scale=W:H" {
			t.Errorf("%s: CPU path input %q filter %q", c.codec, input, filter)
		}
	}
}

func TestBaseTierFrameRateIsNTSC(t *testing.T) {
	profile, _ := Profile(BaseTier)
	if got := profile.MaxFrameRate().RatString(); got != "30000/1001" {
		t.Fatalf("540p frame-rate cap = %s, want 30000/1001", got)
	}
	for _, tier := range []string{"720p", "1080p"} {
		profile, _ := Profile(tier)
		if got := profile.MaxFrameRate().RatString(); got != "60" {
			t.Errorf("%s frame-rate cap = %s, want 60", tier, got)
		}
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
