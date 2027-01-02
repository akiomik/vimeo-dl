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
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestGetManifest(t *testing.T) {
	htmlResponse, err := os.ReadFile(filepath.Join("testdata", "html-response.html"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			w.Write(htmlResponse)
		case "/denied":
			w.WriteHeader(http.StatusForbidden)
		case "/null":
			io.WriteString(w, "null")
		case "/text":
			io.WriteString(w, "not json")
		case "/redirect":
			http.Redirect(w, r, "/cdn/master.json", http.StatusFound)
		case "/cdn/master.json":
			if got := r.Header.Get("User-Agent"); !strings.HasPrefix(got, "vimeo-dl/") {
				t.Errorf("User-Agent = %q", got)
			}
			io.WriteString(w, `{"clip_id":"synthetic","base_url":"video/","video":[{"id":"v","bitrate":574000,"base_url":"v/","init_segment":"AAECAw==","segments":[{"url":"part.m4s","size":4}]}]}`)
		}
	}))
	defer server.Close()
	client := NewClient()
	for _, tc := range []struct{ path, want string }{
		{"/html", "HTML"},
		{"/denied", "HTTP 403"},
		{"/null", "missing clip_id"},
		{"/text", "not valid JSON"},
	} {
		_, err := client.GetManifest(t.Context(), mustParseURL(t, server.URL+tc.path))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.path, err, tc.want)
		}
	}

	manifest, err := client.GetManifest(t.Context(), mustParseURL(t, server.URL+"/redirect"))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.ClipId != "synthetic" || manifest.Video[0].Bitrate != 574000 || len(manifest.Audio) != 0 {
		t.Fatalf("manifest = %+v", manifest)
	}
	plan, err := manifest.Plan("", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := plan.Video.Segments[0].URL.String(), server.URL+"/cdn/video/v/part.m4s"; got != want {
		t.Fatalf("segment URL = %q, want %q, relative to the URL after the redirect", got, want)
	}
}

func TestGetManifestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"clip_id":"synthetic"`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	client := NewClient()
	client.Client.Timeout = 50 * time.Millisecond
	_, err := client.GetManifest(context.Background(), mustParseURL(t, server.URL+"/master.json?token=private"))
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "token=private") {
		t.Fatalf("timeout error = %v, want redacted deadline", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestRequestErrorDoesNotPrintSignedURL(t *testing.T) {
	const signed = "https://media.example.invalid/secret-path-token"
	client := NewClient()
	client.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: signed, Err: errors.New("secret-path-token")}
	})}
	_, err := client.GetManifest(t.Context(), mustParseURL(t, signed))
	if err == nil || strings.Contains(err.Error(), "secret-path-token") {
		t.Fatalf("error exposed signed URL: %v", err)
	}
}
