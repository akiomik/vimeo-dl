package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/akiomik/vimeo-dl/internal/mp4"
	"github.com/akiomik/vimeo-dl/internal/vimeo"
)

// mediaServer serves a clip with two qualities, and counts media requests. The
// token stands for the signature: an old one is refused.
type mediaServer struct {
	*httptest.Server
	clip clip

	mu       sync.Mutex
	token    string
	allowed  int // media requests until the token expires; negative for no limit
	requests []string
	stalled  chan struct{} // if set, the token does not expire: the server stops answering, and says so here
}

const segmentsPerTrack = 4

func segmentBody(track string, index int) string { return fmt.Sprintf("<%s-%d>", track, index) }

func wantTrack(track string) string {
	want := "init-" + track
	for i := range segmentsPerTrack {
		want += segmentBody(track, i)
	}
	return want
}

// clip holds the initialization and then the segments of each track.
type clip map[string][]string

// serveMedia serves tracks that are only text. They show what was written
// where, but they cannot be combined.
func serveMedia(t *testing.T) *mediaServer {
	tracks := clip{}
	for _, id := range []string{"high", "poor", "sound"} {
		tracks[id] = []string{"init-" + id}
		for i := range segmentsPerTrack {
			tracks[id] = append(tracks[id], segmentBody(id, i))
		}
	}
	return serveClip(t, tracks)
}

// testTrack is a file that internal/mp4/testdata/README.md describes.
func testTrack(name string) string {
	return filepath.Join("..", "internal", "mp4", "testdata", name+".mp4")
}

// serveMP4 serves real tracks, and also returns what combining them gives.
func serveMP4(t *testing.T, video, audio string) (*mediaServer, string) {
	t.Helper()
	tracks := clip{}
	var files []string
	for id, path := range []string{video, audio} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, string(data))
		parts := []string{""}
		for rest := string(data); rest != ""; {
			size := binary.BigEndian.Uint32([]byte(rest[:4]))
			if rest[4:8] == "moof" {
				parts = append(parts, "")
			}
			parts[len(parts)-1] += rest[:size]
			rest = rest[size:]
		}
		tracks[[]string{"high", "sound"}[id]] = parts
	}
	var combined bytes.Buffer
	if err := mp4.Mux(t.Context(), &combined, strings.NewReader(files[0]), strings.NewReader(files[1]), int64(len(files[0])), int64(len(files[1]))); err != nil {
		t.Fatal(err)
	}
	tracks["poor"] = tracks["high"]
	return serveClip(t, tracks), combined.String()
}

func serveClip(t *testing.T, tracks clip) *mediaServer {
	t.Helper()
	s := &mediaServer{allowed: -1, clip: tracks}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.URL.Query().Get("token") != s.token {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/master.json" {
			track := func(id string, bitrate int) map[string]any {
				var segments []any
				for i, body := range s.clip[id][1:] {
					segments = append(segments, map[string]any{
						"url": fmt.Sprintf("/media/%s/%d?token=%s", id, i, s.token), "size": len(body),
					})
				}
				return map[string]any{
					"id": id, "bitrate": bitrate, "segments": segments,
					"init_segment": base64.StdEncoding.EncodeToString([]byte(s.clip[id][0])),
				}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"clip_id": "clip",
				"video":   []any{track("high", 2), track("poor", 1)},
				"audio":   []any{track("sound", 1)},
			})
			return
		}
		if s.allowed == 0 {
			if s.stalled != nil {
				close(s.stalled)
				s.stalled = nil
				s.mu.Unlock()
				<-r.Context().Done()
				s.mu.Lock()
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		s.allowed--
		s.requests = append(s.requests, r.URL.Path)
		var id string
		var index int
		fmt.Sscanf(strings.ReplaceAll(r.URL.Path, "/", " "), " media %s %d", &id, &index)
		io.WriteString(w, s.clip[id][index+1])
	}))
	t.Cleanup(s.Close)
	return s
}

// sign starts a new token and forgets the old requests.
func (s *mediaServer) sign(token string, allowed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token, s.allowed, s.requests = token, allowed, nil
}

func (s *mediaServer) download(base string, messages io.Writer, change func(*downloadOptions)) error {
	options := downloadOptions{Input: s.URL + "/master.json?token=" + s.token, OutputFilename: base, Jobs: 1, Messages: messages}
	if change != nil {
		change(&options)
	}
	return runDownloadContext(context.Background(), options)
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", filepath.Base(path), got, want)
	}
}

func assertEntries(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("directory has %v, want %v", got, want)
	}
}

func TestDownloadContinuesWithANewURL(t *testing.T) {
	for complete := range 2 * segmentsPerTrack {
		t.Run(fmt.Sprint(complete), func(t *testing.T) {
			server := serveMedia(t)
			directory := t.TempDir()
			base := filepath.Join(directory, "result")
			server.sign("old", complete)
			err := server.download(base, io.Discard, nil)
			if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "new manifest URL") {
				t.Fatalf("error = %v, want HTTP 403 with advice", err)
			}
			if complete == 0 {
				assertEntries(t, directory)
			} else {
				assertEntries(t, directory, "result.part")
			}

			server.sign("new", -1)
			if err := server.download(base, io.Discard, nil); err != nil {
				t.Fatal(err)
			}
			if got, want := len(server.requests), 2*segmentsPerTrack-complete; got != want {
				t.Fatalf("second run made %d media requests, want %d: %v", got, want, server.requests)
			}
			assertEntries(t, directory, "result-audio.mp4", "result-video.mp4")
			assertFile(t, base+"-video.mp4", wantTrack("high"))
			assertFile(t, base+"-audio.mp4", wantTrack("sound"))
		})
	}
}

func TestDownloadNeverTrustsDamagedPartialFiles(t *testing.T) {
	edit := func(name string, change func([]byte) []byte) func(*testing.T, string) {
		return func(t *testing.T, directory string) {
			path := filepath.Join(directory, name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, change(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		damage   func(*testing.T, string)
		requests int
	}{
		"changed byte":       {edit("video.mp4", func(b []byte) []byte { b[len("init-high")] ^= 1; return b }), 6},
		"changed init":       {edit("video.mp4", func(b []byte) []byte { b[0] ^= 1; return b }), 5},
		"short track":        {edit("video.mp4", func(b []byte) []byte { return b[:len("init-high")+1] }), 8},
		"long track":         {edit("video.mp4", func(b []byte) []byte { return append(b, strings.Repeat("x", 99)...) }), 5},
		"missing track":      {func(t *testing.T, d string) { os.Remove(filepath.Join(d, "video.mp4")) }, 8},
		"cut line":           {edit("state", func(b []byte) []byte { return b[:len(b)-20] }), 6},
		"only the header":    {edit("state", func(b []byte) []byte { return b[:bytes.IndexByte(b, '\n')] }), 8},
		"empty state":        {edit("state", func([]byte) []byte { return nil }), 8},
		"unknown lines":      {edit("state", func(b []byte) []byte { return append(b, "video 99 00\nvideo -1 00\nother 0 00\n\n"...) }), 5},
		"line without bytes": {edit("state", func(b []byte) []byte { return append(b, "audio 3 "+strings.Repeat("0", 64)+"\n"...) }), 5},
	} {
		t.Run(name, func(t *testing.T) {
			server := serveMedia(t)
			base := filepath.Join(t.TempDir(), "result")
			server.sign("old", 3)
			if err := server.download(base, io.Discard, nil); err == nil {
				t.Fatal("first run succeeded")
			}
			tc.damage(t, base+".part")
			server.sign("new", -1)
			if err := server.download(base, io.Discard, nil); err != nil {
				t.Fatal(err)
			}
			if len(server.requests) != tc.requests {
				t.Errorf("second run made %d media requests, want %d: %v", len(server.requests), tc.requests, server.requests)
			}
			assertFile(t, base+"-video.mp4", wantTrack("high"))
			assertFile(t, base+"-audio.mp4", wantTrack("sound"))
		})
	}
}

func TestDownloadRefusesPartialFilesOfOtherMedia(t *testing.T) {
	server := serveMedia(t)
	directory := t.TempDir()
	base := filepath.Join(directory, "result")
	server.sign("old", 3)
	if err := server.download(base, io.Discard, nil); err == nil {
		t.Fatal("first run succeeded")
	}
	before, err := os.ReadFile(filepath.Join(base+".part", "video.mp4"))
	if err != nil {
		t.Fatal(err)
	}

	server.sign("new", -1)
	err = server.download(base, io.Discard, func(o *downloadOptions) { o.VideoID = "poor" })
	if err == nil || !strings.Contains(err.Error(), "result.part") {
		t.Fatalf("error = %v, want one that names the directory", err)
	}
	if len(server.requests) != 0 {
		t.Fatalf("media requests = %v, want none", server.requests)
	}
	assertEntries(t, directory, "result.part")
	assertFile(t, filepath.Join(base+".part", "video.mp4"), string(before))
}

func TestDownloadLeavesForeignFilesAlone(t *testing.T) {
	for name, create := range map[string]func(path string) error{
		"directory": func(path string) error {
			if err := os.Mkdir(path, 0700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(path, "video.mp4"), []byte("mine"), 0600)
		},
		"file": func(path string) error { return os.WriteFile(path, []byte("mine"), 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			server := serveMedia(t)
			base := filepath.Join(t.TempDir(), "result")
			path := base + ".part"
			if err := create(path); err != nil {
				t.Fatal(err)
			}
			if err := server.download(base, io.Discard, nil); err == nil {
				t.Fatal("foreign content was used")
			}
			if name == "directory" {
				assertEntries(t, path, "video.mp4")
				path = filepath.Join(path, "video.mp4")
			}
			assertFile(t, path, "mine")
		})
	}
}

func TestPartialHasOneOwner(t *testing.T) {
	plan := &vimeo.Plan{ClipID: "clip", Video: &vimeo.TrackPlan{Kind: "video", Init: []byte("init"), Size: 4}}
	directory := filepath.Join(t.TempDir(), "result.part")
	first, err := openPartial(t.Context(), directory, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	if _, err := openPartial(t.Context(), directory, plan); err == nil || !strings.Contains(err.Error(), "another vimeo-dl") {
		t.Fatalf("error = %v, want that another run owns the directory", err)
	}
	first.close()
	second, err := openPartial(t.Context(), directory, plan)
	if err != nil {
		t.Fatalf("the directory stayed locked: %v", err)
	}
	if err := second.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory still exists: %v", err)
	}
}

func TestDownloadSaysHowToContinue(t *testing.T) {
	server := serveMedia(t)
	base := filepath.Join(t.TempDir(), "result")
	var messages bytes.Buffer
	server.sign("old", 3)
	if err := server.download(base, &messages, nil); err == nil {
		t.Fatal("first run succeeded")
	}
	if !strings.Contains(messages.String(), "Kept the unfinished download in "+base+".part") {
		t.Fatalf("messages = %q", messages.String())
	}
	messages.Reset()
	server.sign("new", -1)
	if err := server.download(base, &messages, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(messages.String(), "Continuing with") || strings.Contains(messages.String(), "Kept") {
		t.Fatalf("messages = %q", messages.String())
	}
}

func combine(o *downloadOptions) { o.Combine = true }

func TestDownloadCombinesAfterContinuing(t *testing.T) {
	server, want := serveMP4(t, testTrack("video"), testTrack("audio"))
	base := filepath.Join(t.TempDir(), "result")
	server.sign("old", 1)
	if err := server.download(base, io.Discard, combine); err == nil {
		t.Fatal("first run succeeded")
	}
	// A run that was killed while combining leaves its file behind.
	leftover := strings.Repeat("x", len(want)+1)
	if err := os.WriteFile(filepath.Join(base+".part", "combined.mp4"), []byte(leftover), 0600); err != nil {
		t.Fatal(err)
	}
	server.sign("new", -1)
	if err := server.download(base, io.Discard, combine); err != nil {
		t.Fatal(err)
	}
	assertFile(t, base+".mp4", want)
	assertEntries(t, filepath.Dir(base), "result.mp4")
}

func TestFailedCombineKeepsTheTracks(t *testing.T) {
	server := serveMedia(t)
	base := filepath.Join(t.TempDir(), "result")
	for range 2 {
		if err := server.download(base, io.Discard, combine); err == nil || !strings.Contains(err.Error(), "without --combine") {
			t.Fatalf("error = %v, want the advice to run without --combine", err)
		}
		assertEntries(t, base+".part", "audio.mp4", "state", "video.mp4")
	}
	if err := server.download(base, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	assertEntries(t, filepath.Dir(base), "result-audio.mp4", "result-video.mp4")
	if got, want := len(server.requests), 2*segmentsPerTrack; got != want {
		t.Fatalf("media requests = %d, want %d", got, want)
	}
}
