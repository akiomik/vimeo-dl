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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const syntheticInit = "AAECAw==" // 00 01 02 03

func loadManifest(t *testing.T, name string) *Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	manifest := &Manifest{url: mustParseURL(t, "https://media.example.invalid/path/master.json")}
	if err := json.Unmarshal(data, manifest); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestPlanFixtures(t *testing.T) {
	for _, tc := range []struct{ filename, want string }{
		{"master-ranged.json", ""},
		{"playlist-segments.json", ""},
		{"repeated-parcel.json", "same URL"},
		{"master-unencoded-init.json", "base64_init=1"},
	} {
		_, err := loadManifest(t, tc.filename).Plan("synthetic-video", "synthetic-audio")
		if tc.want == "" && err != nil {
			t.Errorf("%s: unexpected error: %v", tc.filename, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: error = %v, want %q", tc.filename, err, tc.want)
		}
	}
}

func TestPlanLaysOutSegmentsAfterInit(t *testing.T) {
	manifest := &Manifest{
		url:     mustParseURL(t, "https://example.com/foo/bar/baz/qux/master.json"),
		BaseUrl: "../../../parcel/archive/",
		Video: []Track{{
			Id:          "1080p",
			InitSegment: "Zm9vYmFyYmF6cXV4Cg==",
			Segments: []Segment{
				// Vimeo reports one byte less than the inclusive range.
				{Url: "1080p.mp4?range=0-9", Size: 9},
				{Url: "1080p.mp4?range=10-29", Size: 19},
				{Url: "1080p.mp4?range=30-34", Size: 5},
			},
		}},
	}
	plan, err := manifest.Plan("", "")
	if err != nil {
		t.Fatal(err)
	}
	track := plan.Video
	if plan.Audio != nil || len(plan.Tracks()) != 1 || !bytes.Equal(track.Init, []byte("foobarbazqux\n")) {
		t.Fatalf("plan = %+v", plan)
	}
	want := []struct {
		url          string
		offset, size int64
	}{
		{"https://example.com/foo/parcel/archive/1080p.mp4?range=0-9", 13, 10},
		{"https://example.com/foo/parcel/archive/1080p.mp4?range=10-29", 23, 20},
		{"https://example.com/foo/parcel/archive/1080p.mp4?range=30-34", 43, 5},
	}
	for i, segment := range track.Segments {
		if segment.URL.String() != want[i].url || segment.Offset != want[i].offset || segment.Size != want[i].size {
			t.Errorf("segment %d = %v at %d, %d bytes; want %+v", i+1, segment.URL, segment.Offset, segment.Size, want[i])
		}
	}
	if len(track.Segments) != 3 || track.Size != 48 {
		t.Fatalf("segments = %d, size = %d; want 3 and 48", len(track.Segments), track.Size)
	}
}

func TestPlanResolvesTrackBaseURL(t *testing.T) {
	segments := []Segment{{Url: "segment-1.m4s", Size: 1}, {Url: "segment-2.m4s", Size: 1}}
	manifest := &Manifest{
		url:     mustParseURL(t, "https://example.com/foo/bar/video/baz/master.json"),
		BaseUrl: "../",
		Video:   []Track{{Id: "v", BaseUrl: "qux/chop/", InitSegment: syntheticInit, Segments: segments}},
		Audio:   []Track{{Id: "a", BaseUrl: "../audio/qux/chop/", InitSegment: syntheticInit, Segments: segments}},
	}
	plan, err := manifest.Plan("v", "a")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := plan.Video.Segments[1].URL.String(), "https://example.com/foo/bar/video/qux/chop/segment-2.m4s"; got != want {
		t.Errorf("video URL = %q, want %q", got, want)
	}
	if got, want := plan.Audio.Segments[1].URL.String(), "https://example.com/foo/bar/audio/qux/chop/segment-2.m4s"; got != want {
		t.Errorf("audio URL = %q, want %q", got, want)
	}
}

func TestSelectTrack(t *testing.T) {
	tracks := []Track{{Id: "240p", Bitrate: 430000}, {Id: "1080p", Bitrate: 6385000}, {Id: "same", Bitrate: 6385000}, {Id: "720p", Bitrate: 3325000}}
	for _, id := range []string{"240p", "1080p", "same", "720p"} {
		if track, err := selectTrack(tracks, id, "video"); err != nil || track.Id != id {
			t.Errorf("selectTrack(%q) = %v, %v", id, track, err)
		}
	}
	if track, err := selectTrack(tracks, "", "video"); err != nil || track.Id != "1080p" {
		t.Errorf("default track = %v, %v; want the first one with the highest bitrate", track, err)
	}
	if _, err := selectTrack(tracks, "missing", "video"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("unknown ID error = %v", err)
	}
	if _, err := selectTrack(nil, "", "video"); err == nil {
		t.Error("an empty track list was accepted")
	}
}

func TestPlanRejectsInvalidSegments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
		want   string
	}{
		{"missing size", func(m *Manifest) { m.Video[0].Segments[0].Size = 0 }, "size is missing"},
		{"negative size", func(m *Manifest) { m.Video[0].Segments[0].Size = -1 }, "negative size"},
		{"range mismatch", func(m *Manifest) { m.Audio[0].Segments[0].Size = 1 }, "size does not match byte range"},
		{"malformed range", func(m *Manifest) { m.Audio[0].Segments[0].Url = "sample.mp4?range=0-" }, "byte range must be start-end"},
		{"no segments", func(m *Manifest) { m.Audio[0].Segments = nil }, "no segments"},
		{"no init", func(m *Manifest) { m.Video[0].InitSegment = "" }, "no init_segment"},
		{"total size overflow", func(m *Manifest) {
			m.Video[0].Segments[0].Size = 1 << 62
			m.Video[0].Segments[1].Size = 1 << 62
		}, "too large"},
	} {
		manifest := loadManifest(t, "master-ranged.json")
		tc.change(manifest)
		_, err := manifest.Plan("synthetic-video", "synthetic-audio")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestPlanErrorDoesNotPrintSignedToken(t *testing.T) {
	manifest := loadManifest(t, "master-ranged.json")
	manifest.BaseUrl = "%secret-token"
	_, err := manifest.Plan("", "")
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error exposed a manifest value: %v", err)
	}
}

func TestPlanRejectsExcessiveSegmentCount(t *testing.T) {
	segments := make([]Segment, maxSegmentsPerTrack+1)
	track := []Track{{Id: "x", InitSegment: syntheticInit, Segments: segments}}
	manifest := loadManifest(t, "master-ranged.json")
	manifest.Audio = track
	if _, err := manifest.Plan("", ""); err == nil || !strings.Contains(err.Error(), "audio has too many segments") {
		t.Errorf("oversized audio track was accepted: %v", err)
	}
	manifest.Video = track
	if _, err := manifest.Plan("", ""); err == nil || !strings.Contains(err.Error(), "video has too many segments") {
		t.Errorf("oversized video track was accepted: %v", err)
	}
}

func TestSegmentURLResolutionBoundsExpansion(t *testing.T) {
	base := mustParseURL(t, "https://media.example.invalid/"+strings.Repeat("a", 48)+"/")
	segments := []Segment{
		{Url: "part.mp4?range=0-1"},
		{Url: "part.mp4?range=2-3"},
	}
	limits := segmentURLLimits{maxSegments: 2, maxURLBytes: 256, maxResolvedBytes: 128}
	if _, err := resolveSegmentURLs(base, segments, "video", limits); err == nil || !strings.Contains(err.Error(), "length limit") {
		t.Fatalf("expanded URLs were accepted: %v", err)
	}
	limits.maxResolvedBytes = 256
	urls, err := resolveSegmentURLs(base, segments, "video", limits)
	if err != nil || len(urls) != 2 || urls[0].String() == urls[1].String() {
		t.Fatalf("distinct range URLs were rejected: urls=%v, error=%v", urls, err)
	}
	limits.maxURLBytes = 8
	if _, err := resolveSegmentURLs(base, segments, "video", limits); err == nil || !strings.Contains(err.Error(), "length limit") {
		t.Fatalf("oversized raw segment URL was accepted: %v", err)
	}
}

func TestSegmentDownloadSizeAcceptsBothRangeSizeConventions(t *testing.T) {
	resourceURL := mustParseURL(t, "https://media.example.invalid/segment.mp4?range=10-19")
	for _, size := range []int64{9, 10} {
		actual, err := segmentDownloadSize(Segment{Size: size}, resourceURL)
		if err != nil || actual != 10 {
			t.Errorf("size %d: download size = %d, error = %v; want 10", size, actual, err)
		}
	}
}

func TestPlanDigestIgnoresURLsAndNothingElse(t *testing.T) {
	digest := func(change func(*Manifest)) Hash {
		t.Helper()
		track := func(id string) Track {
			return Track{Id: id, BaseUrl: "media/", InitSegment: "AAAA", Segments: []Segment{{Url: id + "1?token=old", Size: 3}, {Url: id + "2?token=old", Size: 4}}}
		}
		manifest := &Manifest{ClipId: "clip", Video: []Track{track("v")}, Audio: []Track{track("a")}, url: mustParseURL(t, "https://cdn-1.example/master.json")}
		if change != nil {
			change(manifest)
		}
		plan, err := manifest.Plan("", "")
		if err != nil {
			t.Fatal(err)
		}
		return plan.Digest()
	}
	original := digest(nil)
	if got := digest(func(m *Manifest) {
		m.url = mustParseURL(t, "https://cdn-2.example/other/master.json")
		m.Video[0].BaseUrl = "elsewhere/"
		m.Video[0].Segments[0].Url = "v1?token=new"
	}); got != original {
		t.Error("the digest depends on URLs")
	}
	for name, change := range map[string]func(*Manifest){
		"clip ID":       func(m *Manifest) { m.ClipId = "other" },
		"track ID":      func(m *Manifest) { m.Video[0].Id = "other" },
		"init segment":  func(m *Manifest) { m.Video[0].InitSegment = "AAAB" },
		"segment size":  func(m *Manifest) { m.Audio[0].Segments[1].Size = 5 },
		"segment order": func(m *Manifest) { m.Video[0].Segments[0].Size, m.Video[0].Segments[1].Size = 4, 3 },
		"no audio":      func(m *Manifest) { m.Audio = nil },
	} {
		if digest(change) == original {
			t.Errorf("the digest does not depend on the %s", name)
		}
	}
}
