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
	"fmt"
	"net/url"
)

// Segment is one piece of a track as the manifest lists it.
type Segment struct {
	Url  string `json:"url"`
	Size int64  `json:"size"`
}

// Track is one video or audio rendition.
type Track struct {
	Id          string    `json:"id"`
	BaseUrl     string    `json:"base_url"`
	Bitrate     int       `json:"bitrate"`
	InitSegment string    `json:"init_segment"`
	Segments    []Segment `json:"segments"`
}

// Manifest is a Vimeo master.json or playlist.json.
type Manifest struct {
	ClipId  string  `json:"clip_id"`
	BaseUrl string  `json:"base_url"`
	Video   []Track `json:"video"`
	Audio   []Track `json:"audio"`

	// url is where the manifest was served from, after redirects.
	url *url.URL
}

// selectTrack returns the track with the given ID, or the first one with the
// highest bitrate when the ID is empty.
func selectTrack(tracks []Track, id, kind string) (*Track, error) {
	var selected *Track
	for i := range tracks {
		track := &tracks[i]
		if id != "" {
			if track.Id == id {
				return track, nil
			}
		} else if selected == nil || track.Bitrate > selected.Bitrate {
			selected = track
		}
	}
	if selected == nil {
		if id != "" {
			return nil, fmt.Errorf("%s track %q is not in the manifest", kind, id)
		}
		return nil, fmt.Errorf("manifest has no %s track", kind)
	}
	return selected, nil
}
