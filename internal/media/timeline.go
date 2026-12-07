// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"encoding/binary"
	"io"
	"math"
	"os"
	"strconv"

	"github.com/beevik/etree"
)

// SegmentIndex is the per-segment timing read from a single-file Representation's sidx box.
type SegmentIndex struct {
	Timescale uint64
	Start     uint64   // earliest presentation time of the first segment
	Durations []uint64 // one entry per manifest segment
}

// ReadSegmentIndex parses the global sidx box that follows the initialization data and groups its
// references by the manifest's segment byte ranges. FFmpeg's single-file DASH output only records a
// nominal SegmentList@duration, while the real segment lengths vary with keyframe placement.
func ReadSegmentIndex(r io.ReaderAt, item RepresentationFile) (SegmentIndex, error) {
	bad := func() (SegmentIndex, error) { return SegmentIndex{}, invalidOutput("invalid segment index") }
	header := make([]byte, 16)
	var offset int64
	sidxOffset, sidxSize := int64(-1), int64(0)
	for offset <= item.Initialization.End {
		if _, err := r.ReadAt(header[:8], offset); err != nil {
			return bad()
		}
		size := int64(binary.BigEndian.Uint32(header[:4]))
		if size == 1 {
			if _, err := r.ReadAt(header[8:16], offset+8); err != nil {
				return bad()
			}
			size = int64(binary.BigEndian.Uint64(header[8:16]))
		}
		if size < 8 {
			return bad()
		}
		if string(header[4:8]) == "sidx" {
			sidxOffset, sidxSize = offset, size
			break
		}
		offset += size
	}
	// The sidx may also sit right after the initialization range.
	if sidxOffset < 0 {
		start := item.Initialization.End + 1
		if _, err := r.ReadAt(header[:8], start); err != nil || string(header[4:8]) != "sidx" {
			return bad()
		}
		sidxOffset, sidxSize = start, int64(binary.BigEndian.Uint32(header[:4]))
	}
	if sidxSize < 32 || sidxSize > 16<<20 {
		return bad()
	}
	box := make([]byte, sidxSize)
	if _, err := r.ReadAt(box, sidxOffset); err != nil {
		return bad()
	}
	// size(4) type(4) version(1) flags(3) reference_ID(4) timescale(4) ...
	version := box[8]
	timescale := uint64(binary.BigEndian.Uint32(box[16:20]))
	p := 20
	var earliest, first uint64
	if version == 0 {
		earliest, first = uint64(binary.BigEndian.Uint32(box[p:])), uint64(binary.BigEndian.Uint32(box[p+4:]))
		p += 8
	} else {
		if len(box) < p+16 {
			return bad()
		}
		earliest, first = binary.BigEndian.Uint64(box[p:]), binary.BigEndian.Uint64(box[p+8:])
		p += 16
	}
	if len(box) < p+4 || timescale == 0 {
		return bad()
	}
	count := int(binary.BigEndian.Uint16(box[p+2:]))
	p += 4
	if count == 0 || len(box) < p+12*count {
		return bad()
	}
	position := sidxOffset + sidxSize + int64(first)
	index := SegmentIndex{Timescale: timescale, Start: earliest}
	segment := 0
	var duration uint64
	for i := range count {
		entry := box[p+12*i:]
		reference := binary.BigEndian.Uint32(entry)
		if reference>>31 != 0 { // hierarchical sidx is not produced by FFmpeg
			return bad()
		}
		if segment >= len(item.Segments) {
			return bad()
		}
		span := item.Segments[segment]
		// References tile the file; a manifest segment starts exactly where one begins and may group several.
		if (duration == 0 && position != span.Start) || position < span.Start {
			return bad()
		}
		position += int64(reference & 0x7fffffff)
		duration += uint64(binary.BigEndian.Uint32(entry[4:]))
		switch end := position - 1; {
		case end == span.End:
			if duration == 0 {
				return bad()
			}
			index.Durations = append(index.Durations, duration)
			duration, segment = 0, segment+1
		case end > span.End:
			return bad()
		}
	}
	if segment != len(item.Segments) {
		return bad()
	}
	return index, nil
}

// ApplySegmentTimeline replaces the nominal SegmentList@duration with an exact SegmentTimeline.
// It is idempotent: a SegmentList that already carries a timeline is rewritten from the index.
func ApplySegmentTimeline(item RepresentationFile, index SegmentIndex) {
	list := item.SegmentList
	if old := dashChild(list, "SegmentTimeline"); old != nil {
		list.RemoveChild(old)
	}
	list.RemoveAttr("duration")
	list.CreateAttr("timescale", strconv.FormatUint(index.Timescale, 10))
	timeline := list.CreateElement("SegmentTimeline")
	list.RemoveChild(timeline)
	at := 0
	if initialization := dashChild(list, "Initialization"); initialization != nil {
		at = initialization.Index() + 1
	}
	list.InsertChildAt(at, timeline)
	for i := 0; i < len(index.Durations); {
		j := i
		for j+1 < len(index.Durations) && index.Durations[j+1] == index.Durations[i] {
			j++
		}
		s := timeline.CreateElement("S")
		if i == 0 {
			s.CreateAttr("t", strconv.FormatUint(index.Start, 10))
		}
		s.CreateAttr("d", strconv.FormatUint(index.Durations[i], 10))
		if j > i {
			s.CreateAttr("r", strconv.Itoa(j-i))
		}
		i = j + 1
	}
}

// SetMaxSegmentDuration updates MPD@maxSegmentDuration to cover the longest segment of any
// Representation with a SegmentTimeline. It never shrinks an existing larger value.
func SetMaxSegmentDuration(root *etree.Element) {
	longest := 0.0
	for _, list := range dashDescendants(root, "SegmentList") {
		for _, d := range (RepresentationFile{SegmentList: list}).SegmentDurations() {
			longest = max(longest, d)
		}
	}
	if longest <= 0 {
		return
	}
	value := strconv.FormatFloat(math.Ceil(longest*10)/10, 'f', 1, 64)
	root.CreateAttr("maxSegmentDuration", "PT"+value+"S")
}

// SegmentDurations expands the Representation's SegmentTimeline into per-segment durations in
// seconds. It returns nil when the SegmentList carries no valid timeline.
func (item RepresentationFile) SegmentDurations() []float64 {
	if timelineSegmentCount(item.SegmentList) < 0 {
		return nil
	}
	timescale, err := strconv.ParseFloat(item.SegmentListAttr("timescale", "1"), 64)
	if err != nil || timescale <= 0 {
		return nil
	}
	var out []float64
	for _, s := range dashChildren(dashChild(item.SegmentList, "SegmentTimeline"), "S") {
		d, _ := strconv.ParseFloat(attrOr(s, "d", "0"), 64)
		repeat, _ := strconv.Atoi(attrOr(s, "r", "0"))
		for range repeat + 1 {
			out = append(out, d/timescale)
		}
	}
	return out
}

// timelineSegmentCount returns the number of segments a SegmentTimeline describes,
// -1 when there is no timeline and -2 when it is malformed.
func timelineSegmentCount(list *etree.Element) int {
	timelines := dashChildren(list, "SegmentTimeline")
	if len(timelines) == 0 {
		return -1
	}
	if len(timelines) > 1 {
		return -2
	}
	entries := dashChildren(timelines[0], "S")
	if len(entries) == 0 {
		return -2
	}
	total := 0
	for i, s := range entries {
		repeat, err := strconv.Atoi(attrOr(s, "r", "0"))
		if err != nil || repeat < 0 || !positiveAttr(s, "d", "") {
			return -2
		}
		if _, ok := attr(s, "t"); ok && i > 0 {
			return -2
		}
		total += repeat + 1
	}
	return total
}

func applyFileTimeline(path string, item RepresentationFile) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	index, err := ReadSegmentIndex(file, item)
	if err != nil {
		return err
	}
	ApplySegmentTimeline(item, index)
	return nil
}
