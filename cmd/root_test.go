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

package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func serveVideoOnly(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.json" {
			w.Write([]byte(`{"clip_id":"clip","video":[{"id":"v","init_segment":"AAECAw==","segments":[{"url":"1","size":4},{"url":"2","size":4}]}]}`))
			return
		}
		w.Write([]byte("DATA"))
	}))
	t.Cleanup(server.Close)
	return server
}

func runCommand(arguments ...string) (stdout, stderr string, err error) {
	var out, messages bytes.Buffer
	command := newRootCommand()
	command.SetArgs(arguments)
	command.SetOut(&out)
	command.SetErr(&messages)
	err = command.Execute()
	return out.String(), messages.String(), err
}

func TestCommandAcceptsURLAsArgumentOrFlag(t *testing.T) {
	server := serveVideoOnly(t)
	for name, url := range map[string][]string{
		"argument":   {server.URL + "/master.json"},
		"short flag": {"-i", server.URL + "/master.json"},
		"long flag":  {"--input", server.URL + "/master.json"},
	} {
		base := filepath.Join(t.TempDir(), "result")
		stdout, stderr, err := runCommand(append(url, "-o", base, "-j", "2")...)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if data, err := os.ReadFile(base + "-video.mp4"); err != nil || string(data) != "\x00\x01\x02\x03DATADATA" {
			t.Errorf("%s: output = %q, error = %v", name, data, err)
		}
		if stdout != "" {
			t.Errorf("%s: stdout = %q, want nothing", name, stdout)
		}
		if want := "Downloading 0.0 MB\nSaved " + base + "-video.mp4\n"; stderr != want {
			t.Errorf("%s: stderr = %q, want %q", name, stderr, want)
		}
	}
}

func TestCommandStillAcceptsFFmpegPath(t *testing.T) {
	server, want := serveMP4(t, testTrack("video"), testTrack("audio"))
	base := filepath.Join(t.TempDir(), "result")
	// Cobra prints the note to standard error unless SetOut is used, as here.
	stdout, _, err := runCommand("--combine", "--ffmpeg-path", "missing", "-o", base, server.URL+"/master.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "ffmpeg is no longer used") {
		t.Errorf("messages = %q, want a note about the deprecated option", stdout)
	}
	assertFile(t, base+".mp4", want)
}

func TestCommandRejectsWrongUsage(t *testing.T) {
	const url = "https://media.example.invalid/master.json"
	for _, tc := range []struct {
		arguments []string
		want      string
	}{
		{nil, "manifest URL is required"},
		{[]string{url, "-i", url}, "not both"},
		{[]string{url, url}, "at most 1 arg"},
		{[]string{url, "--jobs", "0"}, "--jobs must be at least 1"},
		{[]string{url, "--request-timeout", "-1s"}, "--request-timeout must not be negative"},
	} {
		stdout, stderr, err := runCommand(tc.arguments...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error = %v, want %q", tc.arguments, err, tc.want)
		}
		if stdout != "" || stderr != "" {
			t.Errorf("%v: stdout = %q, stderr = %q; want the caller to print the error", tc.arguments, stdout, stderr)
		}
	}
}

func TestProgressRedrawsOneLineOnTerminal(t *testing.T) {
	var output bytes.Buffer
	p := &progress{output: &output, terminal: true, total: 120_000_000}
	p.add(6_000_000)
	p.add(1_000_000) // too soon after the last one
	p.add(113_000_000)
	p.finish()
	want := "\rDownloading   6.0 / 120.0 MB (  5%)" +
		"\rDownloading 120.0 / 120.0 MB (100%)\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}
