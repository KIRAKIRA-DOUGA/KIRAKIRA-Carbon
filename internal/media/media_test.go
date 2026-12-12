// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestProfilesAreOrderedHighToLow(t *testing.T) {
	var names []string
	var edges []int
	for _, profile := range TierProfiles {
		names = append(names, profile.Name)
		edges = append(edges, profile.ShortEdge)
	}
	if !slices.Equal(names[len(names)-3:], []string{"1080p", "720p", "540p"}) {
		t.Fatalf("tier order %v", names)
	}
	if !slices.IsSortedFunc(edges, func(a, b int) int { return b - a }) {
		t.Fatalf("short edges not descending: %v", edges)
	}
	if BaseTier != names[len(names)-1] {
		t.Fatalf("base tier %q", BaseTier)
	}
	for _, name := range names {
		if profile, ok := Profile(name); !ok || profile.Name != name || !IsTier(name) {
			t.Fatalf("profile lookup %q", name)
		}
	}
	if IsTier("480p") {
		t.Fatal("480p must not be a current tier")
	}
}

func TestPlanOutput(t *testing.T) {
	cases := []struct {
		short    int
		expected [3]int // 0 means skipped
	}{
		{2160, [3]int{1080, 720, 540}},
		{1440, [3]int{1080, 720, 540}},
		{1080, [3]int{1080, 720, 540}},
		{1079, [3]int{1072, 720, 540}},
		{960, [3]int{960, 720, 540}},
		{828, [3]int{824, 720, 540}},
		{827, [3]int{0, 720, 540}},
		{800, [3]int{0, 720, 540}},
		{720, [3]int{0, 720, 540}},
		{650, [3]int{0, 648, 540}},
		{621, [3]int{0, 616, 540}},
		{620, [3]int{0, 0, 540}},
		{600, [3]int{0, 0, 540}},
		{540, [3]int{0, 0, 540}},
		{400, [3]int{0, 0, 400}},
		{180, [3]int{0, 0, 176}},
		{6, [3]int{0, 0, 6}},
		{1, [3]int{0, 0, 2}},
	}
	for _, c := range cases {
		for index, tier := range []string{"1080p", "720p", "540p"} {
			edge, ok, err := PlanOutput(tier, c.short)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				edge = 0
			}
			if edge != c.expected[index] {
				t.Errorf("short=%d tier=%s: got %d want %d", c.short, tier, edge, c.expected[index])
			}
		}
	}
	if _, _, err := PlanOutput("unknown", 1080); err == nil {
		t.Fatal("unknown tier accepted")
	}
}

func TestDisplayShortEdge(t *testing.T) {
	cases := []struct {
		width, height int
		sar           string
		expected      int
	}{
		{1440, 1080, "4:3", 1080},
		{1440, 1080, "1:2", 720},
		{1080, 1920, "", 1080},
		{1440, 1080, "0:1", 1080},
		{1440, 1080, "1:0", 1080},
		{1440, 1080, "-1:2", 1080},
		{1440, 1080, "1:-2", 1080},
		{1440, 1080, "N/A", 1080},
		{101, 200, "2:3", 67},
	}
	for _, c := range cases {
		if got := DisplayShortEdge(c.width, c.height, c.sar); got != c.expected {
			t.Errorf("%dx%d sar=%q: got %d want %d", c.width, c.height, c.sar, got, c.expected)
		}
	}
}

func TestScaledMaxrate(t *testing.T) {
	profile, _ := Profile("1080p")
	base, _ := Profile(BaseTier)
	cases := []struct {
		profile TierProfile
		short   int
		fps     int64
		want    int
	}{
		{profile, 1080, 30, 4000},
		{profile, 1080, 32, 4000},
		{profile, 1080, 60, 6000},
		{profile, 960, 30, int(math.RoundToEven(4000 * math.Pow(960.0/1080, 2)))},
		{base, 8, 30, 300},
	}
	for _, c := range cases {
		if got := ScaledMaxrate(c.profile, c.short, big.NewRat(c.fps, 1)); got != c.want {
			t.Errorf("%s short=%d fps=%d: got %d want %d", c.profile.Name, c.short, c.fps, got, c.want)
		}
	}
}

func TestSelectAudioEncoding(t *testing.T) {
	cases := []struct {
		stream   string
		channels int
		kbps     int
	}{
		{`{"codec_name":"aac","channels":1,"bit_rate":"64000"}`, 1, 64},
		{`{"codec_name":"aac","channels":2,"bit_rate":"320000"}`, 2, 160},
		{`{"codec_name":"aac","channels":6,"bit_rate":"20000"}`, 2, 48},
		{`{"codec_name":"flac","channels":2,"bit_rate":"64000"}`, 2, 160},
		{`{"codec_name":"pcm_s16le","channels":1}`, 1, 80},
		{`{"codec_name":"opus","channels":2,"tags":{"BPS":"96000"}}`, 2, 96},
		{`{"codec_name":"opus","channels":2,"tags":{"BPS-eng":"112000"}}`, 2, 112},
		{`{"codec_name":"aac","channels":2}`, 2, 160},
	}
	for _, c := range cases {
		var stream Stream
		if err := jsonUnmarshal(c.stream, &stream); err != nil {
			t.Fatal(err)
		}
		channels, kbps := SelectAudioEncoding(stream)
		if channels != c.channels || kbps != c.kbps {
			t.Errorf("%s: got %d/%d want %d/%d", c.stream, channels, kbps, c.channels, c.kbps)
		}
	}
}

const fixtureMPD = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT13.0S">
	<Period id="0" start="PT0.0S">
		<AdaptationSet id="0" contentType="video" frameRate="12/1">
			<Representation id="0" mimeType="video/mp4" codecs="av01.0.00M.08" bandwidth="1" width="320" height="180">
				<BaseURL>media-540p-0.mp4</BaseURL>
				<SegmentList timescale="1000000" duration="6000000" startNumber="1">
					<Initialization range="0-879" />
					<SegmentURL mediaRange="880-156734" />
					<SegmentURL mediaRange="156735-323397" />
				</SegmentList>
			</Representation>
		</AdaptationSet>
		<AdaptationSet id="1" contentType="audio">
			<Representation id="1" mimeType="audio/mp4" codecs="opus" bandwidth="1">
				<BaseURL>media-540p-1.mp4</BaseURL>
				<SegmentList timescale="1000000" duration="6000000" startNumber="1">
					<Initialization range="0-809" />
					<SegmentURL mediaRange="810-62105" indexRange="810-861" />
				</SegmentList>
			</Representation>
		</AdaptationSet>
	</Period>
</MPD>`

func TestNormalizeAndResolveManifest(t *testing.T) {
	normalized, err := NormalizeTierManifest([]byte(fixtureMPD), "540p")
	if err != nil {
		t.Fatal(err)
	}
	document, err := ParseManifest(normalized)
	if err != nil {
		t.Fatal(err)
	}
	files, err := RepresentationFiles(document.Root())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("got %d representations", len(files))
	}
	video, audio := files[0], files[1]
	if video.ID() != "540p" || video.Attr("frameRate") != "12/1" || audio.ID() != "audio" {
		t.Fatalf("ids %q %q frameRate %q", video.ID(), audio.ID(), video.Attr("frameRate"))
	}
	if _, ok := attr(video.Group, "frameRate"); ok {
		t.Fatal("group frameRate must move to the Representation")
	}
	if video.Filename != "media-540p-0.mp4" || video.Size() != 323398 || len(video.Segments) != 2 {
		t.Fatalf("video file %+v", video)
	}
}

func TestRepresentationFilesRejectsUnsafeLayouts(t *testing.T) {
	cases := map[string][2]string{
		"gap":           {`<SegmentURL mediaRange="156735-323397" />`, `<SegmentURL mediaRange="156736-323397" />`},
		"init offset":   {`<Initialization range="0-879" />`, `<Initialization range="1-879" />`},
		"path":          {`<BaseURL>media-540p-0.mp4</BaseURL>`, `<BaseURL>../media-540p-0.mp4</BaseURL>`},
		"absolute":      {`<BaseURL>media-540p-0.mp4</BaseURL>`, `<BaseURL>https://evil/x.mp4</BaseURL>`},
		"duplicate":     {`<BaseURL>media-540p-1.mp4</BaseURL>`, `<BaseURL>media-540p-0.mp4</BaseURL>`},
		"segment url":   {`<SegmentURL mediaRange="880-156734" />`, `<SegmentURL media="x.m4s" mediaRange="880-156734" />`},
		"reversed":      {`<SegmentURL mediaRange="880-156734" />`, `<SegmentURL mediaRange="156734-880" />`},
		"index outside": {`indexRange="810-861"`, `indexRange="800-861"`},
		"template":      {`<SegmentList timescale="1000000" duration="6000000" startNumber="1">`, `<SegmentTemplate media="x"/><SegmentList timescale="1000000" duration="6000000" startNumber="1">`},
		"codec":         {`codecs="opus"`, `codecs="vorbis"`},
		"no duration":   {`<SegmentList timescale="1000000" duration="6000000" startNumber="1">`, `<SegmentList timescale="1000000" startNumber="1">`},
		"dynamic":       {`type="static"`, `type="dynamic"`},
		"shared base":   {`<Period id="0" start="PT0.0S">`, `<Period id="0" start="PT0.0S"><BaseURL>x/</BaseURL>`},
	}
	for name, change := range cases {
		mutated := replaceOnce(fixtureMPD, change[0], change[1])
		if mutated == fixtureMPD {
			t.Fatalf("%s: fixture replacement did not apply", name)
		}
		document, err := ParseManifest([]byte(mutated))
		if err != nil {
			continue
		}
		if _, err := RepresentationFiles(document.Root()); err == nil {
			t.Errorf("%s: unsafe manifest accepted", name)
		}
	}
}

func box(kind string, size int) []byte {
	data := make([]byte, size)
	data[0], data[1], data[2], data[3] = byte(size>>24), byte(size>>16), byte(size>>8), byte(size)
	copy(data[4:8], kind)
	return data
}

func TestVerifyMediaFile(t *testing.T) {
	var data []byte
	for _, part := range []struct {
		kind string
		size int
	}{{"ftyp", 16}, {"moov", 32}, {"sidx", 16}, {"moof", 24}, {"mdat", 40}, {"moof", 24}, {"mdat", 8}} {
		data = append(data, box(part.kind, part.size)...)
	}
	path := filepath.Join(t.TempDir(), "media.mp4")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	good := RepresentationFile{Initialization: ByteRange{0, 63}, Segments: []ByteRange{{64, 127}, {128, 159}}}
	if err := VerifyMediaFile(path, good); err != nil {
		t.Fatal(err)
	}
	for name, item := range map[string]RepresentationFile{
		"short":    {Initialization: ByteRange{0, 63}, Segments: []ByteRange{{64, 127}}},
		"mid box":  {Initialization: ByteRange{0, 63}, Segments: []ByteRange{{64, 99}, {100, 159}}},
		"init cut": {Initialization: ByteRange{0, 30}, Segments: []ByteRange{{31, 127}, {128, 159}}},
		"no moov":  {Initialization: ByteRange{0, 15}, Segments: []ByteRange{{16, 127}, {128, 159}}},
	} {
		if err := VerifyMediaFile(path, item); err == nil {
			t.Errorf("%s: invalid layout accepted", name)
		}
	}
}

func makeSample(t *testing.T, path, size string, rate, seconds int, sar string) {
	t.Helper()
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-f", "lavfi",
		"-i", fmt.Sprintf("testsrc2=size=%s:rate=%d:duration=%d", size, rate, seconds)}
	if sar != "" {
		args = append(args, "-vf", "setsar="+sar)
	}
	args = append(args, "-c:v", "mpeg4", "-q:v", "5", path)
	if output, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg sample: %v\n%s", err, output)
	}
}

func TestSharedDecodeOutputs(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	root := t.TempDir()
	source := filepath.Join(root, "audio.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=4:duration=2", "-f", "lavfi", "-i", "sine=duration=2", "-c:v", "mpeg4", "-c:a", "aac", source).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v %s", err, out)
	}
	tiers := []string{"540p", "720p", "1080p"}
	for _, group := range [][]string{tiers, tiers[1:]} {
		output := filepath.Join(root, group[0])
		results, err := EncodeTiers(source, output, group, EncodeOptions{Timeout: 90 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		for _, tier := range group {
			count := 1
			if tier == BaseTier {
				count++
			}
			if results[tier].Duration <= 0 || len(results[tier].Files) != count {
				t.Fatalf("%s: %+v", tier, results)
			}
		}
	}
	small := filepath.Join(root, "small.mp4")
	makeSample(t, small, "640x360", 4, 1, "")
	results, err := EncodeTiers(small, filepath.Join(root, "small"), tiers, EncodeOptions{Timeout: 30 * time.Second})
	if err != nil || results[BaseTier].Skipped || !results["720p"].Skipped || !results["1080p"].Skipped {
		t.Fatalf("low resolution: %+v %v", results, err)
	}
}

func TestOutputDimensionsFollowDisplayShortEdge(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	cases := []struct {
		size, sar string
		outputs   []struct {
			tier       string
			dimensions [2]int // zero means skipped
		}
	}{
		{"1280x960", "", []struct {
			tier       string
			dimensions [2]int
		}{{"1080p", [2]int{1280, 960}}, {"720p", [2]int{960, 720}}}},
		{"1422x800", "", []struct {
			tier       string
			dimensions [2]int
		}{{"1080p", [2]int{}}}},
		{"1080x1920", "", []struct {
			tier       string
			dimensions [2]int
		}{{"720p", [2]int{720, 1280}}}},
		{"1440x1080", "4/3", []struct {
			tier       string
			dimensions [2]int
		}{{"1080p", [2]int{1920, 1080}}}},
		{"1440x960", "1/2", []struct {
			tier       string
			dimensions [2]int
		}{{"720p", [2]int{720, 960}}}},
	}
	root, err := os.MkdirTemp("", "carbon-encode-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, c := range cases {
		source := filepath.Join(root, c.size+".mp4")
		makeSample(t, source, c.size, 4, 1, c.sar)
		if c.sar != "" {
			video, _, _, err := InspectSource(source, NoCheck)
			if err != nil {
				t.Fatal(err)
			}
			if want := replaceOnce(c.sar, "/", ":"); video.SampleAspectRatio != want {
				t.Fatalf("sample SAR %q want %q", video.SampleAspectRatio, want)
			}
		}
		for _, expected := range c.outputs {
			t.Run(c.size+"-"+expected.tier, func(t *testing.T) {
				output := filepath.Join(root, c.size+"-"+expected.tier)
				outcome, err := EncodeTier(source, output, expected.tier, EncodeOptions{Timeout: 30 * time.Second})
				if err != nil {
					t.Fatal(err)
				}
				if expected.dimensions == [2]int{} {
					if !outcome.Skipped || outcome.Files != nil {
						t.Fatalf("expected skip, got %+v", outcome)
					}
					if _, err := os.Stat(output); !os.IsNotExist(err) {
						t.Fatal("skipped tier created its output directory")
					}
					return
				}
				data, err := os.ReadFile(filepath.Join(output, "manifest-"+expected.tier+".mpd"))
				if err != nil {
					t.Fatal(err)
				}
				document, err := ParseManifest(data)
				if err != nil {
					t.Fatal(err)
				}
				files, err := RepresentationFiles(document.Root())
				if err != nil || len(files) != 1 {
					t.Fatalf("representations %v %v", files, err)
				}
				rep := files[0]
				width, _ := strconv.Atoi(rep.Attr("width"))
				height, _ := strconv.Atoi(rep.Attr("height"))
				if rep.ID() != expected.tier || [2]int{width, height} != expected.dimensions {
					t.Fatalf("got %s %dx%d", rep.ID(), width, height)
				}
				if sar := rep.Attr("sar"); sar != "" && sar != "1:1" {
					t.Fatalf("sar %q", sar)
				}
			})
		}
	}
}
