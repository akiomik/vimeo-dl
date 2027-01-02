// Copyright 2020 Akiomi Kamakura
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package vimeo

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// A manifest can reuse one long base_url for every segment. These limits bound
// the memory used by resolved URLs separately from the manifest response size.
const (
	maxSegmentsPerTrack        = 100_000
	maxSegmentURLBytes         = 32 << 10
	maxResolvedSegmentURLBytes = 64 << 20
)

type segmentURLLimits struct {
	maxSegments      int
	maxURLBytes      int
	maxResolvedBytes int
}

var defaultSegmentURLLimits = segmentURLLimits{
	maxSegments:      maxSegmentsPerTrack,
	maxURLBytes:      maxSegmentURLBytes,
	maxResolvedBytes: maxResolvedSegmentURLBytes,
}

// Plan lists everything a download has to fetch and where each byte goes.
// Building one makes no request and touches no file.
type Plan struct {
	ClipID string
	Video  *TrackPlan
	Audio  *TrackPlan // nil when the manifest has no audio
}

// Tracks returns the planned tracks, video first.
func (p *Plan) Tracks() []*TrackPlan {
	if p.Audio == nil {
		return []*TrackPlan{p.Video}
	}
	return []*TrackPlan{p.Video, p.Audio}
}

// TrackPlan describes one output file: the init bytes followed by the segments.
type TrackPlan struct {
	Kind     string
	ID       string
	Init     []byte
	Segments []SegmentPlan
	Size     int64
}

// SegmentPlan is one request. Its response fills exactly Size bytes at Offset.
type SegmentPlan struct {
	URL    *url.URL
	Offset int64
	Size   int64
}

// Digest identifies the media that the plan fetches: which encoding of which
// video, and how its bytes are laid out. Plans from two manifests of the same
// tracks have the same digest, although their URLs carry different signatures.
func (p *Plan) Digest() Hash {
	digest := sha256.New()
	number := func(value int64) {
		digest.Write(binary.BigEndian.AppendUint64(nil, uint64(value)))
	}
	field := func(value []byte) {
		number(int64(len(value)))
		digest.Write(value)
	}
	field([]byte(p.ClipID))
	for _, track := range p.Tracks() {
		field([]byte(track.Kind))
		field([]byte(track.ID))
		field(track.Init)
		number(int64(len(track.Segments)))
		for _, segment := range track.Segments {
			number(segment.Size)
		}
	}
	return Hash(digest.Sum(nil))
}

// Plan validates the selected tracks. An empty ID selects the highest bitrate.
// The audio ID is ignored when the manifest has no audio.
func (m *Manifest) Plan(videoID, audioID string) (*Plan, error) {
	baseURL, err := m.resolveBaseURL()
	if err != nil {
		return nil, err
	}
	video, err := selectTrack(m.Video, videoID, "video")
	if err != nil {
		return nil, err
	}
	plan := &Plan{ClipID: m.ClipId}
	if plan.Video, err = planTrack(baseURL, video, "video"); err != nil {
		return nil, err
	}
	if len(m.Audio) == 0 {
		return plan, nil
	}
	audio, err := selectTrack(m.Audio, audioID, "audio")
	if err != nil {
		return nil, err
	}
	if plan.Audio, err = planTrack(baseURL, audio, "audio"); err != nil {
		return nil, err
	}
	return plan, nil
}

func planTrack(baseURL *url.URL, track *Track, kind string) (*TrackPlan, error) {
	if len(track.Segments) == 0 {
		return nil, fmt.Errorf("selected %s has no segments", kind)
	}
	init, err := base64.StdEncoding.DecodeString(track.InitSegment)
	if err != nil {
		return nil, fmt.Errorf("%s init_segment is not base64; obtain a manifest with base64_init=1: %w", kind, err)
	}
	if len(init) == 0 {
		return nil, fmt.Errorf("selected %s has no init_segment", kind)
	}
	trackURL, err := parseTrackBaseURL(track.BaseUrl, kind)
	if err != nil {
		return nil, err
	}
	urls, err := resolveSegmentURLs(baseURL.ResolveReference(trackURL), track.Segments, kind, defaultSegmentURLLimits)
	if err != nil {
		return nil, fmt.Errorf("%s segments are not downloadable: %w", kind, err)
	}

	plan := &TrackPlan{Kind: kind, ID: track.Id, Init: init, Segments: make([]SegmentPlan, len(urls)), Size: int64(len(init))}
	for i, segmentURL := range urls {
		size, err := segmentDownloadSize(track.Segments[i], segmentURL)
		if err != nil {
			return nil, fmt.Errorf("%s segment %d: %w", kind, i+1, err)
		}
		if size > math.MaxInt64-plan.Size {
			return nil, fmt.Errorf("%s is too large", kind)
		}
		plan.Segments[i] = SegmentPlan{URL: segmentURL, Offset: plan.Size, Size: size}
		plan.Size += size
	}
	return plan, nil
}

func (m *Manifest) resolveBaseURL() (*url.URL, error) {
	if m.url == nil {
		return nil, errors.New("manifest URL is missing")
	}
	if len(m.BaseUrl) > maxSegmentURLBytes {
		return nil, errors.New("manifest base_url exceeds length limit")
	}
	baseURL, err := url.Parse(m.BaseUrl)
	if err != nil {
		return nil, errors.New("manifest base_url is invalid")
	}
	return m.url.ResolveReference(baseURL), nil
}

func parseTrackBaseURL(raw, kind string) (*url.URL, error) {
	if len(raw) > maxSegmentURLBytes {
		return nil, fmt.Errorf("%s base_url exceeds length limit", kind)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s base_url is invalid", kind)
	}
	return parsed, nil
}

func resolveSegmentURLs(baseURL *url.URL, segments []Segment, kind string, limits segmentURLLimits) ([]*url.URL, error) {
	if len(segments) > limits.maxSegments {
		return nil, fmt.Errorf("%s has too many segments (limit %d)", kind, limits.maxSegments)
	}
	urls := make([]*url.URL, len(segments))
	seen := make(map[string]int, len(segments))
	resolvedBytes := 0
	for i, segment := range segments {
		if len(segment.Url) > limits.maxURLBytes {
			return nil, fmt.Errorf("%s segment %d URL exceeds length limit", kind, i+1)
		}
		segmentURL, err := url.Parse(segment.Url)
		if err != nil {
			return nil, fmt.Errorf("%s segment %d URL is invalid", kind, i+1)
		}
		resolved := baseURL.ResolveReference(segmentURL)
		if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Host == "" {
			return nil, fmt.Errorf("segment %d does not resolve to an HTTP or HTTPS URL", i+1)
		}
		key := resolved.String()
		if len(key) > limits.maxURLBytes || len(key) > limits.maxResolvedBytes-resolvedBytes {
			return nil, fmt.Errorf("%s segment URLs exceed length limit", kind)
		}
		if previous, ok := seen[key]; ok {
			return nil, fmt.Errorf("segments %d and %d resolve to the same URL; obtain a manifest with query-string ranges enabled", previous+1, i+1)
		}
		seen[key] = i
		resolvedBytes += len(key)
		urls[i] = resolved
	}
	return urls, nil
}

// segmentDownloadSize accounts for Vimeo manifests that report the difference
// between range endpoints while the CDN serves both endpoints inclusively.
func segmentDownloadSize(segment Segment, resourceURL *url.URL) (int64, error) {
	if segment.Size < 0 {
		return 0, errors.New("negative size")
	}
	ranges, hasRange := resourceURL.Query()["range"]
	if !hasRange {
		if segment.Size == 0 {
			return 0, errors.New("size is missing and URL has no byte range")
		}
		if segment.Size == math.MaxInt64 {
			return 0, errors.New("size is too large")
		}
		return segment.Size, nil
	}
	if len(ranges) != 1 {
		return 0, errors.New("byte range must have exactly one value")
	}
	startText, endText, ok := strings.Cut(ranges[0], "-")
	if !ok || startText == "" || endText == "" {
		return 0, errors.New("byte range must be start-end")
	}
	start, startErr := strconv.ParseInt(startText, 10, 64)
	end, endErr := strconv.ParseInt(endText, 10, 64)
	if startErr != nil || endErr != nil || start < 0 || end < start || end-start >= math.MaxInt64-1 {
		return 0, errors.New("byte range is invalid or too large")
	}
	inclusiveSize := end - start + 1
	if segment.Size != inclusiveSize && segment.Size != inclusiveSize-1 {
		return 0, errors.New("size does not match byte range")
	}
	return inclusiveSize, nil
}
