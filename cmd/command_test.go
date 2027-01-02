package cmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// These tests build the program and run it, from a manifest URL to the file
// that a user plays. They are what allows a release without a check by hand;
// see docs/DESIGN.md.

var programDirectory string

func TestMain(m *testing.M) {
	code := m.Run()
	if programDirectory != "" {
		os.RemoveAll(programDirectory)
	}
	os.Exit(code)
}

var buildProgram = sync.OnceValues(func() (string, error) {
	directory, err := os.MkdirTemp("", "vimeo-dl-test")
	if err != nil {
		return "", err
	}
	programDirectory = directory
	program := filepath.Join(directory, "vimeo-dl.exe") // Windows needs the extension
	if output, err := exec.Command("go", "build", "-o", program, "..").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, output)
	}
	return program, nil
})

func command(t *testing.T, arguments ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	program, err := buildProgram()
	if err != nil {
		t.Fatal(err)
	}
	var messages bytes.Buffer
	process := exec.CommandContext(t.Context(), program, arguments...)
	process.Stderr = &messages
	return process, &messages
}

// combineWithCommand downloads the two tracks and returns the combined file.
func combineWithCommand(t *testing.T, video, audio string) string {
	t.Helper()
	server, _ := serveMP4(t, video, audio)
	base := filepath.Join(t.TempDir(), "result")
	process, messages := command(t, "--combine", "-o", base, server.URL+"/master.json?token=")
	if err := process.Run(); err != nil {
		t.Fatalf("%v: %s", err, messages)
	}
	return base + ".mp4"
}

func TestCommandContinuesAfterItWasStopped(t *testing.T) {
	signals := map[string]os.Signal{"killed": os.Kill}
	if runtime.GOOS != "windows" { // where a process cannot send Ctrl-C to another one
		signals["interrupted"] = os.Interrupt
	}
	for name, signal := range signals {
		t.Run(name, func(t *testing.T) {
			server, want := serveMP4(t, testTrack("vimeo-video"), testTrack("vimeo-audio"))
			base := filepath.Join(t.TempDir(), "result")
			stalled := make(chan struct{})
			server.stalled = stalled
			server.sign("old", 2)
			first, messages := command(t, "-j", "1", "--combine", "-o", base, server.URL+"/master.json?token=old")
			if err := first.Start(); err != nil {
				t.Fatal(err)
			}
			<-stalled
			if err := first.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			if err := first.Wait(); err == nil {
				t.Fatal("the stopped command reports success")
			}
			assertEntries(t, filepath.Dir(base), "result.part")
			if signal == os.Interrupt && (first.ProcessState.ExitCode() != 1 || !strings.Contains(messages.String(), "Kept the unfinished download")) {
				t.Errorf("exit code %d, messages = %q", first.ProcessState.ExitCode(), messages)
			}

			all := len(server.clip["high"]) + len(server.clip["sound"]) - 2
			server.sign("new", -1)
			second, messages := command(t, "--combine", "-o", base, server.URL+"/master.json?token=new")
			if err := second.Run(); err != nil {
				t.Fatalf("%v: %s", err, messages)
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if got := len(server.requests); got != all-2 {
				t.Errorf("second run made %d media requests, want %d", got, all-2)
			}
			assertFile(t, base+".mp4", want)
			assertEntries(t, filepath.Dir(base), "result.mp4")
		})
	}
}

// TestCommandCombinesLikeFFmpeg takes FFmpeg as the reference for a correct
// file. The inputs differ in what the two files say about time, because that is
// where combining goes wrong.
func TestCommandCombinesLikeFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if runtime.GOOS == "linux" && os.Getenv("CI") != "" {
			t.Fatal("CI on Linux must compare with FFmpeg")
		}
		t.Skip("FFmpeg is not installed")
	}
	h264 := []string{"-c:v", "libx264", "-preset", "veryfast"}
	aac := []string{"-c:a", "aac"}
	for name, tc := range map[string]struct {
		rate, timescales string
		video, audio     []string
	}{
		"like Vimeo":    {"24", "movie_timescale=24:video_track_timescale=24", h264, aac},
		"uneven rate":   {"30000/1001", "", h264, aac},
		"no B-frames":   {"25", "movie_timescale=90000", append(h264, "-bf", "0"), aac},
		"HEVC":          {"24", "movie_timescale=24:video_track_timescale=24", []string{"-c:v", "libx265", "-x265-params", "log-level=none"}, aac},
		"VP9, 44.1 kHz": {"24", "", []string{"-c:v", "libvpx-vp9", "-cpu-used", "8", "-deadline", "realtime"}, append(aac, "-ar", "44100")},
		"AV1 and Opus":  {"24", "", []string{"-c:v", "libaom-av1", "-cpu-used", "8", "-usage", "realtime"}, []string{"-c:a", "libopus"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			video, audio := generateTracks(t, tc.rate, tc.timescales, append(tc.video, tc.audio...))
			got := combineWithCommand(t, video, audio)
			want := filepath.Join(t.TempDir(), "ffmpeg.mp4")
			tool(t, "ffmpeg", "-i", video, "-i", audio, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy", want)

			packets := func(file, track string) string {
				// The duration is left out: that of the last packet follows the input.
				return tool(t, "ffprobe", "-select_streams", track, "-show_packets", "-show_data_hash", "md5", "-of", "csv",
					"-show_entries", "packet=pts_time,dts_time,size,flags,data_hash:packet_side_data=skip_samples,discard_padding", file)
			}
			tracks := []string{"v", "a"}
			if slices.Contains(tc.audio, "libopus") {
				// FFmpeg moves the start of Opus by its 6.5 ms of priming samples and
				// drops the last packet. This command follows the input, so the input
				// is the reference.
				tracks = tracks[:1]
				sound := func(file string) string { return tool(t, "ffmpeg", "-i", file, "-map", "0:a", "-f", "md5", "-") }
				// In the fragmented input, FFprobe does not show that 312 samples are cut.
				played := strings.Replace(packets(got, "a"), ",Skip Samples,312,0,0,0", "", 1)
				compareLines(t, "a packets", played, packets(audio, "a"))
				if got, want := sound(got), sound(audio); got != want {
					t.Errorf("decoded sound = %s, want %s", got, want)
				}
			} else if got, want := sampleGroups(t, got), sampleGroups(t, want); got != want {
				t.Errorf("sample groups = %s, want %s", got, want)
			}
			for _, track := range tracks {
				frames := func(file, start string) string {
					return tool(t, "ffmpeg", "-ss", start, "-i", file, "-map", "0:"+track, "-f", "framemd5", "-")
				}
				compareLines(t, track+" packets", packets(got, track), packets(want, track))
				compareLines(t, track+" frames", frames(got, "0"), frames(want, "0"))
				// At 24 frames per second this is the start of a frame. FFmpeg rounds
				// other times differently in files that count in frames.
				compareLines(t, track+" frames after a seek", frames(got, "0.625"), frames(want, "0.625"))
			}
		})
	}
}

// generateTracks makes pictures and a tone, as two fragmented files. The last
// audio packet has 896 samples. Rounding the length to a video frame of 1/24 s
// would cut 928, so that FFprobe shows one packet less.
func generateTracks(t *testing.T, rate, timescales string, codecs []string) (video, audio string) {
	t.Helper()
	directory := t.TempDir()
	arguments := []string{"-f", "lavfi", "-i", "testsrc2=s=128x72:d=0.936:r=" + rate, "-f", "lavfi", "-i", "sine=f=440:r=48000:d=0.936", "-map", "0", "-map", "1"}
	arguments = append(append(arguments, codecs...), "-g", "12", "-f", "dash", "-seg_duration", "0.4", "-dash_segment_type", "mp4",
		"-init_seg_name", "$RepresentationID$-00", "-media_seg_name", "$RepresentationID$-$Number%02d$", "-format_options", timescales,
		filepath.Join(directory, "manifest.mpd"))
	tool(t, "ffmpeg", arguments...)
	var files []string
	for track := range 2 {
		parts, err := filepath.Glob(filepath.Join(directory, fmt.Sprintf("%d-*", track)))
		if err != nil || len(parts) < 3 {
			t.Fatalf("track %d has the parts %v: %v", track, parts, err)
		}
		var data []byte
		for _, part := range parts {
			content, err := os.ReadFile(part)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, content...)
		}
		files = append(files, filepath.Join(directory, fmt.Sprintf("track%d.mp4", track)))
		if err := os.WriteFile(files[track], data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return files[0], files[1]
}

func tool(t *testing.T, name string, arguments ...string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), name, append([]string{"-v", "error"}, arguments...)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}
		t.Fatalf("%s: %v", name, err)
	}
	return string(output)
}

func compareLines(t *testing.T, name, got, want string) {
	t.Helper()
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	if len(wantLines) < 10 || len(gotLines) != len(wantLines) {
		t.Errorf("%d lines of %s, want %d", len(gotLines), name, len(wantLines))
		return
	}
	for i := range gotLines {
		if gotLines[i] != wantLines[i] {
			t.Errorf("%s differ first in line %d:\n%s\n%s", name, i+1, gotLines[i], wantLines[i])
			return
		}
	}
}

// sampleGroups lists the sgpd and sbgp boxes. They change what players by Apple
// play, and FFprobe does not show them.
func sampleGroups(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	var walk func([]byte)
	walk = func(data []byte) {
		for len(data) >= 8 {
			size, kind := uint64(binary.BigEndian.Uint32(data)), string(data[4:8])
			if size == 1 && len(data) >= 16 {
				size = binary.BigEndian.Uint64(data[8:])
			}
			if size < 8 || size > uint64(len(data)) {
				t.Fatalf("%s box of %d bytes", kind, size)
			}
			switch kind {
			case "moov", "trak", "mdia", "minf", "stbl":
				walk(data[8:size])
			case "sgpd", "sbgp":
				found = append(found, fmt.Sprintf("%s %x", kind, data[8:size]))
			}
			data = data[size:]
		}
	}
	walk(data)
	return strings.Join(found, ", ")
}
