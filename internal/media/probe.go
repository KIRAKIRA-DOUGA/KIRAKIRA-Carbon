// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"encoding/json"
	"math"
	"math/big"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Input restricts sources to one local media object: no playlists or network inputs.
var Input = []string{"-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,webm,avi,flv,mpegts,mpeg,ogg"}

var (
	audioLosslessCodecs = map[string]bool{"flac": true, "alac": true, "wavpack": true, "truehd": true, "mlp": true, "ape": true, "tta": true}
	audioBitrateRange   = map[int][2]int{1: {32, 80}, 2: {48, 160}}
)

// Stream is the subset of an ffprobe stream that Carbon uses.
type Stream struct {
	Index             int             `json:"index"`
	CodecType         string          `json:"codec_type"`
	CodecName         string          `json:"codec_name"`
	PixFmt            string          `json:"pix_fmt"`
	Width             json.Number     `json:"width"`
	Height            json.Number     `json:"height"`
	SampleAspectRatio string          `json:"sample_aspect_ratio"`
	AvgFrameRate      string          `json:"avg_frame_rate"`
	Channels          json.RawMessage `json:"channels"`
	BitRate           json.RawMessage `json:"bit_rate"`
	Tags              map[string]any  `json:"tags"`
	Disposition       map[string]any  `json:"disposition"`
}

type probe struct {
	Streams []Stream `json:"streams"`
	Format  struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// InspectSource probes source and returns its first video stream, first audio stream and duration.
func InspectSource(source string, check Check) (Stream, *Stream, float64, error) {
	absolute, err := filepath.Abs(source)
	if err != nil {
		return Stream{}, nil, 0, err
	}
	args := append([]string{"ffprobe", "-v", "error"}, Input...)
	args = append(args, "-show_streams", "-show_format", "-of", "json", absolute)
	code, stdout, _, err := runMedia(args, filepath.Dir(absolute), check, true)
	if err != nil {
		return Stream{}, nil, 0, err
	}
	if code < 0 {
		return Stream{}, nil, 0, invalidOutput("ffprobe terminated unexpectedly")
	}
	if code != 0 {
		return Stream{}, nil, 0, invalidVideo("ffprobe rejected the source")
	}
	unusable := invalidVideo("source has no usable video stream or duration")
	var info probe
	if err := json.Unmarshal(stdout, &info); err != nil {
		return Stream{}, nil, 0, unusable
	}
	var video *Stream
	var audio *Stream
	for index := range info.Streams {
		stream := &info.Streams[index]
		if video == nil && stream.CodecType == "video" && !truthy(stream.Disposition["attached_pic"]) {
			video = stream
		}
		if audio == nil && stream.CodecType == "audio" {
			audio = stream
		}
	}
	if video == nil {
		return Stream{}, nil, 0, unusable
	}
	duration, err := strconv.ParseFloat(info.Format.Duration, 64)
	if err != nil {
		return Stream{}, nil, 0, unusable
	}
	if math.IsInf(duration, 0) || math.IsNaN(duration) || duration <= 0 {
		return Stream{}, nil, 0, invalidVideo("source duration is invalid")
	}
	return *video, audio, duration, nil
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	default:
		return true
	}
}

// DisplayShortEdge returns the SAR-corrected short edge, rounded down.
func DisplayShortEdge(width, height int, sar string) int {
	ratio := big.NewRat(1, 1)
	if numerator, denominator, ok := strings.Cut(sar, ":"); ok {
		n, errN := strconv.Atoi(numerator)
		d, errD := strconv.Atoi(denominator)
		if errN == nil && errD == nil && n > 0 && d > 0 {
			ratio = big.NewRat(int64(n), int64(d))
		}
	}
	displayWidth := new(big.Rat).Mul(big.NewRat(int64(width), 1), ratio)
	edge := displayWidth
	if displayWidth.Cmp(big.NewRat(int64(height), 1)) > 0 {
		edge = big.NewRat(int64(height), 1)
	}
	return int(new(big.Int).Quo(edge.Num(), edge.Denom()).Int64())
}

// ParseFrameRate parses an ffprobe rational such as "30000/1001".
func ParseFrameRate(value string) (*big.Rat, bool) {
	if value == "0/0" {
		return big.NewRat(30, 1), true
	}
	rate, ok := new(big.Rat).SetString(value)
	if !ok {
		return nil, false
	}
	return rate, true
}

// IsSupportedAudioCodec reports whether a DASH codec string is an accepted audio codec.
func IsSupportedAudioCodec(codec string) bool {
	return strings.HasPrefix(codec, "mp4a") || strings.ToLower(codec) == "opus"
}

func positiveInteger(raw any) (int64, bool) {
	var value float64
	switch v := raw.(type) {
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		value = parsed
	case float64:
		value = v
	default:
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) >= 1<<63 {
		return 0, false
	}
	parsed := int64(value)
	return parsed, parsed > 0
}

func rawValue(raw json.RawMessage) any {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

// ParseAudioBitrateBps returns the source audio bitrate from the stream or its tags.
func ParseAudioBitrateBps(audio Stream) (int64, bool) {
	if value, ok := positiveInteger(rawValue(audio.BitRate)); ok {
		return value, true
	}
	keys := make([]string, 0, len(audio.Tags))
	for key := range audio.Tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// ffprobe emits tags in document order; JSON maps lose it, so prefer exact "BPS".
	for _, key := range keys {
		if strings.ToLower(key) == "bps" {
			if value, ok := positiveInteger(audio.Tags[key]); ok {
				return value, true
			}
		}
	}
	for _, key := range keys {
		if strings.HasPrefix(strings.ToLower(key), "bps-") {
			if value, ok := positiveInteger(audio.Tags[key]); ok {
				return value, true
			}
		}
	}
	return 0, false
}

// SelectAudioEncoding uses the source channel count and bitrate to select an Opus profile.
func SelectAudioEncoding(audio Stream) (channels int, kbps int) {
	raw := 0
	switch value := rawValue(audio.Channels).(type) {
	case float64:
		raw = int(value)
	case string:
		raw, _ = strconv.Atoi(value)
	}
	channels = 2
	if raw == 1 {
		channels = 1
	}
	limits := audioBitrateRange[channels]
	codec := strings.ToLower(audio.CodecName)
	if audioLosslessCodecs[codec] || strings.HasPrefix(codec, "pcm_") {
		return channels, limits[1]
	}
	bps, ok := ParseAudioBitrateBps(audio)
	if !ok {
		return channels, limits[1]
	}
	sourceKbps := int(math.RoundToEven(float64(bps) / 1000))
	return channels, min(limits[1], max(limits[0], sourceKbps))
}
