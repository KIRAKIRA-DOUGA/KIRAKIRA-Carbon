// SPDX-License-Identifier: AGPL-3.0-only

// Command carbon-smoke verifies the pinned FFmpeg and the actual encoder options at image build time.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

func makeSample(path, size string, seconds int, audio bool) error {
	args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=12"}
	if audio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000", "-c:a", "aac")
	}
	args = append(args, "-t", strconv.Itoa(seconds), "-c:v", "mpeg4", path)
	command := exec.Command("ffmpeg", args...)
	command.Stderr = os.Stderr
	return command.Run()
}

func run() error {
	encoders, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		return err
	}
	if !strings.Contains(string(encoders), "libsvtav1") || !strings.Contains(string(encoders), "libopus") {
		return fmt.Errorf("FFmpeg is missing libsvtav1 or libopus")
	}
	// Keep this under the configured worker scratch directory when provided.
	scratchRoot := os.Getenv("CARBON_SMOKE_DIR")
	if scratchRoot == "" {
		scratchRoot = "."
	}
	scratchRoot, err = filepath.Abs(scratchRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return err
	}
	root, err := os.MkdirTemp(scratchRoot, "smoke-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)

	base := filepath.Join(root, "base.mp4")
	hd := filepath.Join(root, "hd.mp4")
	const baseShort = 480
	highShort := media.TierProfiles[0].ShortEdge
	if err := makeSample(base, fmt.Sprintf("640x%d", baseShort), 7, true); err != nil {
		return err
	}
	if err := makeSample(hd, fmt.Sprintf("%dx%d", highShort*16/9, highShort), 1, false); err != nil {
		return err
	}
	for index := len(media.TierProfiles) - 1; index >= 0; index-- {
		tier := media.TierProfiles[index].Name
		source := hd
		if tier == media.BaseTier {
			source = base
		}
		output := filepath.Join(root, tier)
		outcome, err := media.EncodeTier(source, output, tier, media.EncodeOptions{Timeout: 180 * time.Second})
		if err != nil {
			return fmt.Errorf("%s: %w", tier, err)
		}
		if outcome.Skipped || outcome.Duration <= 0 || len(outcome.Files) == 0 {
			return fmt.Errorf("%s sample produced no DASH output", tier)
		}
		data, err := os.ReadFile(filepath.Join(output, "manifest-"+tier+".mpd"))
		if err != nil {
			return err
		}
		document, err := media.ParseManifest(data)
		if err != nil {
			return err
		}
		representations, err := media.RepresentationFiles(document.Root())
		if err != nil {
			return err
		}
		if tier == media.BaseTier {
			var video *media.RepresentationFile
			hasOpus := false
			for index := range representations {
				item := &representations[index]
				if item.Codec() == "opus" {
					hasOpus = true
				}
				if item.ID() == tier {
					video = item
				}
			}
			if !hasOpus {
				return fmt.Errorf("%s sample lacks the encoded Opus track", tier)
			}
			if video == nil {
				return fmt.Errorf("%s sample lacks its video track", tier)
			}
			width, _ := strconv.Atoi(video.Attr("width"))
			height, _ := strconv.Atoi(video.Attr("height"))
			if min(width, height) != baseShort {
				return fmt.Errorf("%s sample did not retain its short edge", tier)
			}
			duration, _ := strconv.Atoi(video.SegmentListAttr("duration", "0"))
			timescale, _ := strconv.Atoi(video.SegmentListAttr("timescale", "1"))
			if len(video.Segments) != 2 || duration != media.SegDuration*timescale {
				return fmt.Errorf("7-second sample lacks the expected six-second cut")
			}
		}
		segments := 0
		for _, item := range representations {
			segments += len(item.Segments)
		}
		fmt.Printf("%s: %d DASH representations, %d media files, %d byte-range segments\n",
			tier, len(representations), len(outcome.Files), segments)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
