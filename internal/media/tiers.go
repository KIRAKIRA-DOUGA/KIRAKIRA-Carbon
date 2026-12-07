// SPDX-License-Identifier: AGPL-3.0-only

// Package media encodes and validates a single DASH tier.
//
// Adapted from KIRAKIRA-Rosales scripts/video/dash.py
// (https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/scripts/video/dash.py).
// Carbon adds cancellable subprocesses and local resource limits.
package media

import (
	"fmt"
	"math"
	"math/big"
)

const (
	// SegDuration is the DASH segment length in seconds.
	SegDuration = 6
	// SegCutThreshold is the muxer -seg_duration. It sits slightly below SegDuration because a
	// keyframe forced at n*6 s lands a fraction of a microsecond early at NTSC rates (29.97 fps);
	// with exactly 6 the DASH muxer skips that cut and emits a 12-second segment.
	SegCutThreshold = "5.9"
	// HighFPSThreshold selects the high frame rate peak bitrate above this rate.
	HighFPSThreshold = 32
	// BaseTier is the lowest tier; it is always encoded and carries the audio track.
	BaseTier = "540p"
)

// TierProfile describes the encoder settings of one tier.
type TierProfile struct {
	Name               string
	ShortEdge          int
	CRF                int
	MaxrateKbps        int
	HighFPSMaxrateKbps int
	Preset             int
	// MaxFPS caps the output frame rate as a fraction, e.g. {30000, 1001} for 29.97 fps.
	MaxFPS [2]int64
	MaxQP  int
}

// TierProfiles lists every tier from highest to lowest quality.
var TierProfiles = []TierProfile{
	{"1080p", 1080, 30, 4000, 6000, 6, [2]int64{60, 1}, 48},
	{"720p", 720, 32, 2000, 3000, 6, [2]int64{60, 1}, 48},
	{"540p", 540, 33, 1200, 1500, 6, [2]int64{30000, 1001}, 50},
}

func tierIndex(tier string) int {
	for index, profile := range TierProfiles {
		if profile.Name == tier {
			return index
		}
	}
	return -1
}

// IsTier reports whether tier names a supported tier.
func IsTier(tier string) bool { return tierIndex(tier) >= 0 }

// MaxFrameRate returns the output frame-rate cap of the tier.
func (p TierProfile) MaxFrameRate() *big.Rat { return big.NewRat(p.MaxFPS[0], p.MaxFPS[1]) }

// Profile returns the encoder settings of tier.
func Profile(tier string) (TierProfile, bool) {
	index := tierIndex(tier)
	if index < 0 {
		return TierProfile{}, false
	}
	return TierProfiles[index], true
}

// PlanOutput returns the output short edge. ok is false when the tier should be skipped.
func PlanOutput(tier string, short int) (edge int, ok bool, err error) {
	index := tierIndex(tier)
	if index < 0 {
		return 0, false, fmt.Errorf("unsupported tier")
	}
	profile := TierProfiles[index]
	if short >= profile.ShortEdge {
		return profile.ShortEdge, true, nil
	}
	if tier != BaseTier {
		next := TierProfiles[index+1]
		// Compare against 1.15 times the next short edge with exact arithmetic.
		if short*100 < next.ShortEdge*115 {
			return 0, false, nil
		}
	}
	aligned := short / 8 * 8
	if aligned >= 8 {
		return aligned, true, nil
	}
	return max(2, short/2*2), true, nil
}

// ScaledMaxrate returns the peak bitrate in kbps for the output size and frame rate.
func ScaledMaxrate(profile TierProfile, outShort int, fps *big.Rat) int {
	maxrate := profile.MaxrateKbps
	if fps.Cmp(big.NewRat(HighFPSThreshold, 1)) > 0 {
		maxrate = profile.HighFPSMaxrateKbps
	}
	if outShort < profile.ShortEdge {
		ratio := float64(outShort) / float64(profile.ShortEdge)
		return max(300, int(math.RoundToEven(float64(maxrate)*ratio*ratio)))
	}
	return maxrate
}
