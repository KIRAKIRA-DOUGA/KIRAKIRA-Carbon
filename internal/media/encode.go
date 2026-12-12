// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Outcome is the result of EncodeTier.
type Outcome struct {
	// Skipped is true when the source is too small for the tier.
	Skipped bool
	// Duration is the measured source duration in seconds.
	Duration float64
	// Files are the media file names referenced by the tier manifest.
	Files []string
}

// EncodeOptions bounds an encode.
type EncodeOptions struct {
	Check              Check
	Timeout            time.Duration
	MaxDurationSeconds float64
	// Video selects the AV1 encoder; the zero value keeps libsvtav1.
	Video VideoEncoding
}

func ratString(value *big.Rat) string {
	if value.IsInt() {
		return value.Num().String()
	}
	return value.Num().String() + "/" + value.Denom().String()
}

func streamInt(value string) (int, error) {
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, err
	}
	return parsed, nil
}

// EncodeTier encodes source into output as one single-file DASH tier.
func EncodeTier(source, output, tier string, options EncodeOptions) (Outcome, error) {
	results, err := EncodeTiers(source, output, []string{tier}, options)
	return results[tier], err
}

type tierPlan struct {
	tier, filter, manifest string
	args                   []string
	audio                  bool
}

func planTier(tier, absoluteOutput string, video Stream, audio *Stream, short int, sourceFPS *big.Rat, options EncodeOptions) (tierPlan, error) {
	profile, ok := Profile(tier)
	if !ok {
		return tierPlan{}, fmt.Errorf("unsupported tier")
	}
	outShort, planned, err := PlanOutput(tier, short)
	if err != nil {
		return tierPlan{}, err
	}
	if !planned {
		return tierPlan{}, nil
	}

	fps := sourceFPS
	if limit := profile.MaxFrameRate(); fps.Cmp(limit) > 0 {
		fps = limit
	}
	maxrate := ScaledMaxrate(profile, outShort, fps)
	fpsFloat, _ := fps.Float64()
	displayWidth := "iw*sar"
	landscape := fmt.Sprintf("gte(%s,ih)", displayWidth)
	outWidth := fmt.Sprintf("'if(%s,2*round(%d*%s/(2*ih)),%d)'", landscape, outShort, displayWidth, outShort)
	outHeight := fmt.Sprintf("'if(%s,%d,2*round(%d*ih/(2*%s)))'", landscape, outShort, outShort, displayWidth)
	scale := `setsar=sar=if(gt(sar\,0)\,sar\,1):max=65535,` +
		options.Video.scaleFilter(video, outWidth, outHeight) + "," +
		fmt.Sprintf("setsar=1,fps=%s", ratString(fps))
	if !options.Video.HardwareDecode(video) {
		scale += ",format=" + options.Video.pixelFormat()
	}
	gop := int(math.RoundToEven(fpsFloat * SegDuration))
	videoArgs, err := VideoEncoderArgs(options.Video, profile, maxrate, gop)
	if err != nil {
		return tierPlan{}, err
	}
	args := videoArgs
	sets := "id=0,streams=v"
	hasAudio := tier == BaseTier && audio != nil
	if hasAudio {
		channels, kbps := SelectAudioEncoding(*audio)
		args = append(args,
			"-map", fmt.Sprintf("0:%d", audio.Index),
			"-c:a", "libopus", "-b:a", fmt.Sprintf("%dk", kbps), "-vbr", "on",
			"-ac", strconv.Itoa(channels), "-ar", "48000",
		)
		sets += " id=1,streams=a"
	} else {
		args = append(args, "-an")
	}

	manifestPath := filepath.Join(absoluteOutput, "manifest-"+tier+".mpd")
	// One fragmented MP4 per Representation; the MPD addresses segments by byte range.
	args = append(args,
		"-f", "dash", "-adaptation_sets", sets, "-seg_duration", SegCutThreshold,
		"-use_template", "0", "-use_timeline", "0", "-dash_segment_type", "mp4",
		"-single_file", "1", "-global_sidx", "1",
		"-single_file_name", "media-"+tier+"-$RepresentationID$.mp4",
		manifestPath,
	)

	return tierPlan{tier: tier, filter: scale, manifest: manifestPath, args: args, audio: hasAudio}, nil
}

// EncodeTiers decodes a source once and writes independent single-file DASH outputs.
// All branches scale from the original frames, including when their frame rates differ.
func EncodeTiers(source, output string, tiers []string, options EncodeOptions) (map[string]Outcome, error) {
	check := options.Check
	if check == nil {
		check = NoCheck
	}
	var deadline time.Time
	if options.Timeout > 0 {
		deadline = time.Now().Add(options.Timeout)
	}
	checkProcessing := func() error {
		if err := check(); err != nil {
			return err
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return &ProcessingTimeout{"media processing exceeded its time limit"}
		}
		return nil
	}

	if err := checkProcessing(); err != nil {
		return nil, err
	}
	video, audio, duration, err := InspectSource(source, checkProcessing)
	if err != nil {
		return nil, err
	}
	if options.MaxDurationSeconds > 0 && duration > options.MaxDurationSeconds {
		return nil, &VideoDurationLimit{"source exceeds duration limit"}
	}
	invalidDimensions := invalidVideo("invalid source dimensions or frame rate")
	width, errWidth := streamInt(video.Width.String())
	height, errHeight := streamInt(video.Height.String())
	sourceFPS, fpsOK := ParseFrameRate(video.AvgFrameRate)
	if errWidth != nil || errHeight != nil || !fpsOK {
		return nil, invalidDimensions
	}
	short := DisplayShortEdge(width, height, video.SampleAspectRatio)
	if sourceFPS.Sign() <= 0 || short <= 0 {
		return nil, invalidDimensions
	}

	absoluteSource, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}
	absoluteOutput, err := filepath.Abs(output)
	if err != nil {
		return nil, err
	}
	results := make(map[string]Outcome, len(tiers))
	var plans []tierPlan
	for _, tier := range tiers {
		if _, ok := results[tier]; ok {
			return nil, fmt.Errorf("duplicate tier")
		}
		plan, err := planTier(tier, absoluteOutput, video, audio, short, sourceFPS, options)
		if err != nil {
			return nil, err
		}
		results[tier] = Outcome{Skipped: plan.tier == ""}
		if plan.tier != "" {
			plans = append(plans, plan)
		}
	}
	if len(plans) == 0 {
		return results, nil
	}
	if err := os.MkdirAll(output, 0o700); err != nil {
		return nil, err
	}
	args := append([]string{"ffmpeg", "-nostdin", "-v", "warning"}, Input...)
	args = append(args, options.Video.inputArgs(video)...)
	args = append(args, "-i", absoluteSource)
	if len(plans) == 1 {
		args = append(args, "-map", fmt.Sprintf("0:%d", video.Index), "-filter:v:0", plans[0].filter)
		args = append(args, plans[0].args...)
	} else {
		var graph strings.Builder
		fmt.Fprintf(&graph, "[0:%d]split=%d", video.Index, len(plans))
		for i := range plans {
			fmt.Fprintf(&graph, "[in%d]", i)
		}
		for i, plan := range plans {
			fmt.Fprintf(&graph, ";[in%d]%s[out%d]", i, plan.filter, i)
		}
		args = append(args, "-filter_complex", graph.String())
		for i, plan := range plans {
			args = append(args, "-map", fmt.Sprintf("[out%d]", i))
			args = append(args, plan.args...)
		}
	}
	code, _, diagnostics, err := runMedia(args, absoluteOutput, checkProcessing, false)
	if err != nil {
		return nil, err
	}
	// The wrapper can log an unsupported SVT option and continue encoding.
	if bytes.Contains(diagnostics, []byte("Error parsing option")) {
		return nil, invalidOutput("FFmpeg rejected an encoder option")
	}
	if code < 0 {
		return nil, invalidOutput("FFmpeg terminated unexpectedly")
	}
	if code != 0 {
		// A hardware encoder that fails to open is a node problem, not a bad source.
		if options.Video.encoder() == EncoderNVENCAV1 && nvencOpenFailure(diagnostics) {
			return nil, &EncoderUnavailable{"av1_nvenc failed to initialize"}
		}
		if len(tiers) == 1 && options.Video.HardwareDecode(video) {
			// NVDEC rejects some streams that the software decoder handles (odd profiles, damaged
			// bitstreams). Retry once with CPU decoding before declaring the source invalid.
			if err := os.RemoveAll(absoluteOutput); err != nil {
				return nil, err
			}
			retry := options
			retry.Video.cpuDecode = true
			return EncodeTiers(source, output, tiers, retry)
		}
		return nil, invalidVideo("FFmpeg failed to encode the source")
	}

	for _, plan := range plans {
		files, err := validateOutput(plan.manifest, absoluteOutput, plan.tier, plan.audio, checkProcessing)
		if err != nil {
			return nil, err
		}
		results[plan.tier] = Outcome{Duration: duration, Files: files}
	}
	return results, nil
}

func validateOutput(manifestPath, output, tier string, hasAudio bool, check Check) ([]string, error) {
	missing := func(err error) error {
		var invalid *InvalidOutput
		if errors.As(err, &invalid) {
			return err
		}
		if errors.Is(err, os.ErrNotExist) {
			return invalidOutput("missing or invalid DASH output")
		}
		return err
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, missing(err)
	}
	normalized, err := NormalizeTierManifest(raw, tier)
	if err != nil {
		return nil, err
	}
	document, err := ParseManifest(normalized)
	if err != nil {
		return nil, err
	}
	representations, err := RepresentationFiles(document.Root())
	if err != nil {
		return nil, err
	}
	codecs := map[string]string{}
	for _, item := range representations {
		codecs[item.ID()] = item.Codec()
	}
	expected := 1
	if hasAudio {
		expected = 2
	}
	if len(representations) != expected || !strings.HasPrefix(codecs[tier], "av01") ||
		(hasAudio && codecs["audio"] != "opus") {
		return nil, invalidOutput("unexpected DASH representations")
	}
	var files []string
	for _, item := range representations {
		if err := check(); err != nil {
			return nil, err
		}
		path := filepath.Join(output, item.Filename)
		if err := VerifyMediaFile(path, item); err != nil {
			return nil, missing(err)
		}
		// Replace FFmpeg's nominal SegmentList@duration with the real per-segment durations.
		if err := applyFileTimeline(path, item); err != nil {
			return nil, missing(err)
		}
		files = append(files, item.Filename)
	}
	SetMaxSegmentDuration(document.Root())
	document.WriteSettings.CanonicalEndTags = false
	normalized, err = document.WriteToBytes()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(manifestPath, normalized, 0o600); err != nil {
		return nil, err
	}
	return files, nil
}
