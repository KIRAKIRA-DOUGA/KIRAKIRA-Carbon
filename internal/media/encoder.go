// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Video encoders Carbon can drive. Both produce AV1, so the DASH output keeps its av01 codec string.
const (
	// EncoderSVTAV1 is the CPU encoder used by CI and by hosts without an NVIDIA GPU.
	EncoderSVTAV1 = "libsvtav1"
	// EncoderNVENCAV1 is the NVIDIA hardware AV1 encoder (Ada Lovelace, RTX 40 series, or newer).
	EncoderNVENCAV1 = "av1_nvenc"
)

// NVENCProfile holds the hardware encoder settings selected by CARBON_NVENC_PROFILE.
//
// NVENC's CQ is not equivalent to SVT-AV1's CRF: both use a 0–63 scale, but the encoders apply
// different rate-distortion models. CQOffset therefore adjusts a separate per-tier NVENC table
// (NVENCTierCQ) instead of reusing TierProfile.CRF.
type NVENCProfile struct {
	Name     string
	Preset   string
	CQOffset int
}

// NVENCProfiles lists the available profiles. "balanced" is the default.
var NVENCProfiles = map[string]NVENCProfile{
	"fast":     {"fast", "p4", 2},
	"balanced": {"balanced", "p5", 0},
	"quality":  {"quality", "p6", -2},
}

// DefaultNVENCProfile is used when CARBON_NVENC_PROFILE is empty.
const DefaultNVENCProfile = "balanced"

// NVENCTierCQ is the av1_nvenc constant-quality target of each tier before the profile offset.
// The tier peak bitrates, frame-rate caps and keyframe interval stay shared with SVT-AV1.
var NVENCTierCQ = map[string]int{
	"1080p": 30,
	"720p":  32,
	"540p":  33,
}

// IsVideoEncoder reports whether name is a supported video encoder.
func IsVideoEncoder(name string) bool { return name == EncoderSVTAV1 || name == EncoderNVENCAV1 }

// VideoEncoding selects the video encoder for EncodeTier. The zero value means SVT-AV1.
type VideoEncoding struct {
	Encoder string
	// NVENCProfile names an entry of NVENCProfiles; empty means DefaultNVENCProfile.
	NVENCProfile string
	// cpuDecode forces the CPU decode and scale path (used to retry a failed hardware decode).
	cpuDecode bool
}

func (v VideoEncoding) encoder() string {
	if v.Encoder == "" {
		return EncoderSVTAV1
	}
	return v.Encoder
}

// pixelFormat is the 10-bit 4:2:0 format each encoder accepts natively.
func (v VideoEncoding) pixelFormat() string {
	if v.encoder() == EncoderNVENCAV1 {
		return "p010le"
	}
	return "yuv420p10le"
}

// nvdecCodecs are source codecs that NVDEC on RTX 40 / 50 GPUs decodes in hardware (8- and 10-bit 4:2:0).
var nvdecCodecs = map[string]bool{"h264": true, "hevc": true, "vp9": true, "av1": true, "vp8": true, "mpeg2video": true}

// supportedHWPixelFormats are source pixel formats NVDEC can output as CUDA frames for scale_cuda.
var supportedHWPixelFormats = map[string]bool{"yuv420p": true, "yuvj420p": true, "yuv420p10le": true, "nv12": true, "p010le": true}

// HardwareDecode reports whether the source is decoded and scaled on the GPU. Only the NVENC encoder uses it;
// anything else (4:2:2 / 4:4:4 sources, uncommon codecs) keeps the CPU decode and scale path.
func (v VideoEncoding) HardwareDecode(video Stream) bool {
	return !v.cpuDecode && v.encoder() == EncoderNVENCAV1 && nvdecCodecs[strings.ToLower(video.CodecName)] &&
		supportedHWPixelFormats[strings.ToLower(video.PixFmt)]
}

// inputArgs are decoder options placed before -i.
func (v VideoEncoding) inputArgs(video Stream) []string {
	if v.HardwareDecode(video) {
		// Keep decoded frames in GPU memory so scale_cuda and NVENC never copy them through the CPU.
		return []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda", "-extra_hw_frames", "8"}
	}
	return nil
}

// scaleFilter returns the scaler for the computed output size expressions. Scaling happens before the
// fps filter in both paths, so the SAR correction, even-dimension rounding and frame-rate cap are identical.
func (v VideoEncoding) scaleFilter(video Stream, width, height string) string {
	if v.HardwareDecode(video) {
		return fmt.Sprintf("scale_cuda=w=%s:h=%s:format=p010le:interp_algo=lanczos", width, height)
	}
	return fmt.Sprintf("scale=%s:%s", width, height)
}

// VideoEncoderArgs returns the FFmpeg output options of the video stream for one tier.
// All encoder-specific parameters live here; scaling, frame rate, DASH and audio options do not.
func VideoEncoderArgs(encoding VideoEncoding, profile TierProfile, maxrateKbps, gop int) ([]string, error) {
	keyframes := []string{"-force_key_frames:v:0", fmt.Sprintf("expr:gte(t,n_forced*%d)", SegDuration)}
	switch encoding.encoder() {
	case EncoderSVTAV1:
		args := []string{"-crf:v:0", strconv.Itoa(profile.CRF), "-maxrate:v:0", fmt.Sprintf("%dk", maxrateKbps)}
		args = append(args, keyframes...)
		return append(args,
			"-c:v", EncoderSVTAV1, "-preset", strconv.Itoa(profile.Preset),
			"-svtav1-params", fmt.Sprintf("rc=0:mbr-overshoot-pct=50:tune=0:enable-qm=1:qm-min=8:max-qp=%d", profile.MaxQP),
			"-g", strconv.Itoa(max(1, gop)),
		), nil
	case EncoderNVENCAV1:
		name := encoding.NVENCProfile
		if name == "" {
			name = DefaultNVENCProfile
		}
		nvenc, ok := NVENCProfiles[name]
		if !ok {
			return nil, fmt.Errorf("unsupported NVENC profile")
		}
		cq, ok := NVENCTierCQ[profile.Name]
		if !ok {
			return nil, fmt.Errorf("unsupported tier")
		}
		args := []string{
			"-c:v", EncoderNVENCAV1, "-preset", nvenc.Preset, "-tune", "hq",
			"-rc", "vbr", "-cq", strconv.Itoa(min(63, max(1, cq+nvenc.CQOffset))), "-b:v", "0",
			// The tier peak bitrate still bounds VBR; a two-second VBV keeps short spikes legal.
			"-maxrate:v:0", fmt.Sprintf("%dk", maxrateKbps), "-bufsize:v:0", fmt.Sprintf("%dk", 2*maxrateKbps),
			"-spatial-aq", "1", "-rc-lookahead", "32",
			// Two-pass rate control with a quarter-resolution first pass: better bit allocation at a small speed cost.
			"-multipass", "qres",
		}
		args = append(args, keyframes...)
		// Forced keyframes must be IDR so every six-second DASH segment starts independently.
		return append(args, "-forced-idr", "1", "-g", strconv.Itoa(max(1, gop))), nil
	}
	return nil, fmt.Errorf("unsupported video encoder")
}

// EncoderUnavailable means the requested encoder is missing from FFmpeg or failed to initialize.
type EncoderUnavailable struct{ msg string }

func (e *EncoderUnavailable) Error() string { return e.msg }

// ErrorCode is the stable machine-readable failure code.
func (e *EncoderUnavailable) ErrorCode() string { return "nvenc_unavailable" }

func nvencOpenFailure(diagnostics []byte) bool {
	for _, marker := range []string{"No capable devices found", "Cannot load libnvidia-encode", "Cannot load libcuda",
		"OpenEncodeSessionEx failed", "No NVENC capable devices found", "dl_fn->cuda_dl->cuInit"} {
		if bytes.Contains(diagnostics, []byte(marker)) {
			return true
		}
	}
	return false
}

// ProbeEncoder runs a short real encode with encoder. Listing `ffmpeg -encoders` is not enough:
// an FFmpeg build can include NVENC while the node lacks a capable GPU or the driver's encode library.
func ProbeEncoder(encoding VideoEncoding, scratch string, timeout time.Duration) error {
	encoder := encoding.encoder()
	listing, encoders, _, err := runMedia([]string{"ffmpeg", "-hide_banner", "-encoders"}, scratch, NoCheck, true)
	if err != nil {
		return &EncoderUnavailable{"ffmpeg could not be started"}
	}
	if listing != 0 || !bytes.Contains(encoders, []byte(" "+encoder+" ")) {
		return &EncoderUnavailable{"ffmpeg lacks " + encoder}
	}
	deadline := time.Now().Add(timeout)
	check := func() error {
		if time.Now().After(deadline) {
			return &EncoderUnavailable{encoder + " probe timed out"}
		}
		return nil
	}
	args := []string{
		"ffmpeg", "-nostdin", "-hide_banner", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30", "-t", "2",
		"-vf", "format=" + encoding.pixelFormat(), "-c:v", encoder,
	}
	if encoder == EncoderNVENCAV1 {
		args = append(args, "-preset", "p5", "-tune", "hq", "-rc", "vbr", "-cq", "30", "-b:v", "0")
	} else {
		args = append(args, "-preset", "12")
	}
	args = append(args, "-f", "null", os.DevNull)
	code, _, _, err := runMedia(args, scratch, check, false)
	if err != nil {
		return err
	}
	if code != 0 {
		return &EncoderUnavailable{encoder + " failed to initialize"}
	}
	return nil
}
