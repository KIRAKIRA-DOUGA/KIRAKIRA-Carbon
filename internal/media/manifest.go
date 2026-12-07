// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/beevik/etree"
)

// NS is the MPEG-DASH MPD namespace.
const NS = "urn:mpeg:dash:schema:mpd:2011"

var (
	byteRangePattern = regexp.MustCompile(`^(\d+)-(\d+)$`)
	mediaNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+\.mp4$`)
)

func isDash(element *etree.Element, tag string) bool {
	return element.Tag == tag && element.NamespaceURI() == NS
}

func dashChildren(element *etree.Element, tag string) []*etree.Element {
	var found []*etree.Element
	for _, child := range element.ChildElements() {
		if isDash(child, tag) {
			found = append(found, child)
		}
	}
	return found
}

func dashChild(element *etree.Element, tag string) *etree.Element {
	if found := dashChildren(element, tag); len(found) > 0 {
		return found[0]
	}
	return nil
}

func dashDescendants(element *etree.Element, tag string) []*etree.Element {
	var found []*etree.Element
	var walk func(*etree.Element)
	walk = func(current *etree.Element) {
		for _, child := range current.ChildElements() {
			if isDash(child, tag) {
				found = append(found, child)
			}
			walk(child)
		}
	}
	walk(element)
	return found
}

func attr(element *etree.Element, key string) (string, bool) {
	for _, attribute := range element.Attr {
		if attribute.Space == "" && attribute.Key == key {
			return attribute.Value, true
		}
	}
	return "", false
}

func attrOr(element *etree.Element, key, fallback string) string {
	if value, ok := attr(element, key); ok {
		return value
	}
	return fallback
}

// ParseManifest parses an MPD document.
func ParseManifest(data []byte) (*etree.Document, error) {
	document := etree.NewDocument()
	if err := document.ReadFromBytes(data); err != nil {
		return nil, invalidOutput("invalid DASH manifest XML")
	}
	if document.Root() == nil {
		return nil, invalidOutput("invalid DASH manifest XML")
	}
	return document, nil
}

func codecOf(group, rep *etree.Element) string {
	return attrOr(rep, "codecs", attrOr(group, "codecs", ""))
}

// NormalizeTierManifest uses stable Representation IDs and per-Representation frame rates for merging.
func NormalizeTierManifest(data []byte, tier string) ([]byte, error) {
	document, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	for _, group := range dashDescendants(document.Root(), "AdaptationSet") {
		contentType := attrOr(group, "contentType", "")
		groupFrameRate, hasFrameRate := attr(group, "frameRate")
		for _, rep := range dashChildren(group, "Representation") {
			codec := codecOf(group, rep)
			if contentType == "video" || strings.HasPrefix(codec, "av01") {
				rep.CreateAttr("id", tier)
				if hasFrameRate && groupFrameRate != "" {
					if _, ok := attr(rep, "frameRate"); !ok {
						rep.CreateAttr("frameRate", groupFrameRate)
					}
				}
			} else if contentType == "audio" || IsSupportedAudioCodec(codec) {
				rep.CreateAttr("id", "audio")
			}
		}
		if contentType == "video" && hasFrameRate {
			group.RemoveAttr("frameRate")
		}
	}
	document.WriteSettings.CanonicalEndTags = false
	return document.WriteToBytes()
}

// ByteRange is an inclusive HTTP byte range.
type ByteRange struct{ Start, End int64 }

func parseByteRange(value string, present bool) (ByteRange, error) {
	match := byteRangePattern.FindStringSubmatch(value)
	if !present || match == nil {
		return ByteRange{}, invalidOutput("invalid byte range")
	}
	start, errStart := strconv.ParseInt(match[1], 10, 64)
	end, errEnd := strconv.ParseInt(match[2], 10, 64)
	if errStart != nil || errEnd != nil || start > end {
		return ByteRange{}, invalidOutput("invalid byte range")
	}
	return ByteRange{start, end}, nil
}

// RepresentationFile is one single-file Representation addressed with HTTP byte ranges.
type RepresentationFile struct {
	Group          *etree.Element
	Rep            *etree.Element
	SegmentList    *etree.Element
	Filename       string
	Initialization ByteRange
	Segments       []ByteRange
}

// Size is the file size implied by the byte ranges.
func (item RepresentationFile) Size() int64 { return item.Segments[len(item.Segments)-1].End + 1 }

// ID returns the Representation id.
func (item RepresentationFile) ID() string { return attrOr(item.Rep, "id", "") }

// Codec returns the Representation codec string.
func (item RepresentationFile) Codec() string { return codecOf(item.Group, item.Rep) }

// Attr returns a Representation attribute.
func (item RepresentationFile) Attr(key string) string { return attrOr(item.Rep, key, "") }

// SegmentListAttr returns a SegmentList attribute.
func (item RepresentationFile) SegmentListAttr(key, fallback string) string {
	return attrOr(item.SegmentList, key, fallback)
}

func positiveAttr(element *etree.Element, key, fallback string) bool {
	value, ok := attr(element, key)
	if !ok {
		if fallback == "" {
			return false
		}
		value = fallback
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return err == nil && parsed > 0
}

// RepresentationFiles resolves a static single-file DASH manifest into media files and byte ranges.
//
// Each Representation must reference exactly one relative .mp4 file through its own BaseURL
// and describe the initialization data plus every media segment as contiguous Range spans
// covering the whole file.
func RepresentationFiles(root *etree.Element) ([]RepresentationFile, error) {
	if !isDash(root, "MPD") || attrOr(root, "type", "static") != "static" {
		return nil, invalidOutput("expected a static DASH manifest")
	}
	parents := append([]*etree.Element{root}, dashDescendants(root, "Period")...)
	groups := dashDescendants(root, "AdaptationSet")
	for _, parent := range append(parents, groups...) {
		if dashChild(parent, "BaseURL") != nil {
			return nil, invalidOutput("unexpected shared BaseURL")
		}
	}
	if len(dashDescendants(root, "SegmentTemplate")) > 0 {
		return nil, invalidOutput("unexpected DASH segment template")
	}
	var files []RepresentationFile
	names := map[string]bool{}
	videoCount := 0
	for _, group := range groups {
		if dashChild(group, "SegmentList") != nil || dashChild(group, "SegmentBase") != nil {
			return nil, invalidOutput("unexpected shared segment list")
		}
		for _, rep := range dashChildren(group, "Representation") {
			codec := codecOf(group, rep)
			if strings.HasPrefix(codec, "av01") {
				videoCount++
			} else if !IsSupportedAudioCodec(codec) {
				return nil, invalidOutput("unsupported manifest codec")
			}
			baseURLs := dashChildren(rep, "BaseURL")
			segmentLists := dashChildren(rep, "SegmentList")
			if len(baseURLs) != 1 || len(segmentLists) != 1 {
				return nil, invalidOutput("missing single-file DASH representation")
			}
			segmentList := segmentLists[0]
			filename := strings.TrimSpace(baseURLs[0].Text())
			if !mediaNamePattern.MatchString(filename) || names[filename] {
				return nil, invalidOutput("invalid media file path")
			}
			names[filename] = true
			timelineCount := timelineSegmentCount(segmentList)
			_, hasDuration := attr(segmentList, "duration")
			if !positiveAttr(segmentList, "timescale", "1") || timelineCount == -2 ||
				(timelineCount == -1 && !positiveAttr(segmentList, "duration", "")) ||
				(timelineCount >= 0 && hasDuration) {
				return nil, invalidOutput("invalid segment duration")
			}
			initializations := dashChildren(segmentList, "Initialization")
			if len(initializations) != 1 {
				return nil, invalidOutput("invalid initialization range")
			}
			if _, ok := attr(initializations[0], "sourceURL"); ok {
				return nil, invalidOutput("invalid initialization range")
			}
			initialization, err := parseByteRange(attr(initializations[0], "range"))
			if err != nil {
				return nil, err
			}
			if initialization.Start != 0 {
				return nil, invalidOutput("initialization range must start the file")
			}
			var segments []ByteRange
			position := initialization.End + 1
			for _, entry := range dashChildren(segmentList, "SegmentURL") {
				if _, ok := attr(entry, "media"); ok {
					return nil, invalidOutput("unexpected segment URL")
				}
				span, err := parseByteRange(attr(entry, "mediaRange"))
				if err != nil {
					return nil, err
				}
				if span.Start != position {
					return nil, invalidOutput("media ranges are not contiguous")
				}
				if value, ok := attr(entry, "indexRange"); ok {
					index, err := parseByteRange(value, true)
					if err != nil {
						return nil, err
					}
					if index.Start < span.Start || index.End > span.End {
						return nil, invalidOutput("invalid index range")
					}
				}
				segments = append(segments, span)
				position = span.End + 1
			}
			if len(segments) == 0 {
				return nil, invalidOutput("missing media segments")
			}
			if timelineCount >= 0 && timelineCount != len(segments) {
				return nil, invalidOutput("segment timeline does not match media ranges")
			}
			files = append(files, RepresentationFile{group, rep, segmentList, filename, initialization, segments})
		}
	}
	if videoCount == 0 {
		return nil, invalidOutput("missing AV1 video representation")
	}
	return files, nil
}

// TopLevelBoxes maps each top-level ISO BMFF box offset to its type.
func TopLevelBoxes(path string) (map[int64]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	boxes := map[int64]string{}
	header := make([]byte, 16)
	for offset := int64(0); offset < size; {
		if _, err := file.ReadAt(header[:8], offset); err != nil {
			return nil, invalidOutput("truncated media box")
		}
		length := int64(uint32(header[0])<<24 | uint32(header[1])<<16 | uint32(header[2])<<8 | uint32(header[3]))
		kind := string(header[4:8])
		headerSize := int64(8)
		switch length {
		case 1:
			if _, err := file.ReadAt(header[8:16], offset+8); err != nil {
				return nil, invalidOutput("truncated media box")
			}
			var extended uint64
			for _, b := range header[8:16] {
				extended = extended<<8 | uint64(b)
			}
			if extended > uint64(size) {
				return nil, invalidOutput("invalid media box size")
			}
			length = int64(extended)
			headerSize = 16
		case 0:
			length = size - offset
		}
		if length < headerSize || offset+length > size {
			return nil, invalidOutput("invalid media box size")
		}
		boxes[offset] = kind
		offset += length
	}
	return boxes, nil
}

// VerifyMediaFile checks that the manifest's byte ranges match the fragmented MP4 layout.
func VerifyMediaFile(path string, item RepresentationFile) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() != item.Size() {
		return invalidOutput("media ranges do not cover the file")
	}
	boxes, err := TopLevelBoxes(path)
	if err != nil {
		return err
	}
	initEnd := item.Initialization.End + 1
	hasMoov := false
	for offset, kind := range boxes {
		if offset < initEnd && kind == "moov" {
			hasMoov = true
		}
	}
	if _, boundary := boxes[initEnd]; boxes[0] != "ftyp" || !hasMoov || !boundary {
		return invalidOutput("invalid initialization data")
	}
	for _, span := range item.Segments {
		switch boxes[span.Start] {
		case "moof", "styp", "sidx":
		default:
			return invalidOutput("media range does not start a fragment")
		}
	}
	return nil
}
