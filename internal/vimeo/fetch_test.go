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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient returns a client that does not sleep between attempts.
func newTestClient() *Client {
	client := NewClient()
	client.wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return client
}

// serveTrack plans a track whose segments are served by handler under /0, /1, …
func serveTrack(t *testing.T, sizes []int64, handler func(w http.ResponseWriter, r *http.Request, index int)) *TrackPlan {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			t.Errorf("unexpected request: %v", r.URL)
			return
		}
		handler(w, r, index)
	}))
	t.Cleanup(server.Close)
	track := &TrackPlan{Kind: "video", Init: []byte("init"), Size: 4}
	for i, size := range sizes {
		track.Segments = append(track.Segments, SegmentPlan{
			URL: mustParseURL(t, fmt.Sprintf("%s/%d", server.URL, i)), Offset: track.Size, Size: size,
		})
		track.Size += size
	}
	return track
}

func createOutput(t *testing.T) *os.File {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "track.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func readOutput(t *testing.T, file *os.File) string {
	t.Helper()
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFetchIsByteIdenticalForAnyNumberOfJobs(t *testing.T) {
	const segments = 60
	random := rand.New(rand.NewPCG(1, 2))
	sizes := make([]int64, segments)
	bodies := make([][]byte, segments)
	want := []byte("init")
	for i := range sizes {
		sizes[i] = 1 + random.Int64N(100_000)
		bodies[i] = make([]byte, sizes[i])
		for j := range bodies[i] {
			bodies[i][j] = byte(random.Uint32())
		}
		want = append(want, bodies[i]...)
	}
	for _, jobs := range []int{1, 4, 16, segments * 2} {
		var mu sync.Mutex
		attempts := make(map[int]int)
		track := serveTrack(t, sizes, func(w http.ResponseWriter, _ *http.Request, i int) {
			mu.Lock()
			attempts[i]++
			first := attempts[i] == 1
			mu.Unlock()
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			if first && i%7 == 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(bodies[i])))
			if first && i%7 == 5 {
				w.Write(bodies[i][:len(bodies[i])/2])
				return
			}
			w.Write(bodies[i])
		})
		output := createOutput(t)
		if err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: output}}, jobs, nil); err != nil {
			t.Fatalf("%d jobs: %v", jobs, err)
		}
		if got := readOutput(t, output); got != string(want) {
			t.Errorf("%d jobs: output differs from the segments in order", jobs)
		}
		for i := range sizes {
			wantAttempts := 1
			if i%7 == 3 || i%7 == 5 {
				wantAttempts = 2
			}
			if attempts[i] != wantAttempts {
				t.Errorf("%d jobs: segment %d was requested %d times, want %d", jobs, i, attempts[i], wantAttempts)
			}
		}
	}
}

func TestFetchRunsExactlyTheRequestedJobs(t *testing.T) {
	const jobs = 3
	var running, highest atomic.Int32
	full := make(chan struct{})
	track := serveTrack(t, []int64{1, 1, 1, 1, 1, 1, 1, 1, 1}, func(w http.ResponseWriter, _ *http.Request, _ int) {
		now := running.Add(1)
		defer running.Add(-1)
		for {
			seen := highest.Load()
			if now <= seen || highest.CompareAndSwap(seen, now) {
				break
			}
		}
		if now == jobs {
			select {
			case <-full:
			default:
				close(full)
			}
		}
		select {
		case <-full:
		case <-time.After(5 * time.Second):
			t.Error("fewer requests than jobs are running")
		}
		time.Sleep(5 * time.Millisecond)
		io.WriteString(w, "X")
	})
	if err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: createOutput(t)}}, jobs, nil); err != nil {
		t.Fatal(err)
	}
	if got := highest.Load(); got != jobs {
		t.Fatalf("%d requests ran at once, want %d", got, jobs)
	}
}

func TestFetchKeepsOversizedResponseInItsRange(t *testing.T) {
	var requests atomic.Int32
	track := serveTrack(t, []int64{4, 4}, func(w http.ResponseWriter, _ *http.Request, i int) {
		requests.Add(1)
		io.WriteString(w, "ABCDEFGHIJ")
	})
	output := createOutput(t)
	if _, err := output.WriteAt([]byte("....----"), 4); err != nil {
		t.Fatal(err)
	}
	err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: output}}, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "video segment 1") || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("error = %v, want a size mismatch on segment 1", err)
	}
	if got := readOutput(t, output); got != "initABCD----" {
		t.Fatalf("output = %q, want the next range unchanged", got)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want no retry", got)
	}
}

func TestFetchRetriesTemporaryStatus(t *testing.T) {
	for _, status := range []int{408, 429, 500, 502, 503, 504} {
		var requests atomic.Int32
		track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) {
			if requests.Add(1) == 1 {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(status)
				return
			}
			io.WriteString(w, "ABCD")
		})
		var delays []time.Duration
		client := NewClient()
		client.wait = func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return nil
		}
		output := createOutput(t)
		err := client.Fetch(t.Context(), []Output{{Track: track, Writer: output}}, 1, nil)
		if got := readOutput(t, output); err != nil || got != "initABCD" || requests.Load() != 2 {
			t.Errorf("HTTP %d: output = %q, requests = %d, error = %v; want one complete segment after two requests", status, got, requests.Load(), err)
		}
		if len(delays) != 1 || delays[0] != 7*time.Second {
			t.Errorf("HTTP %d: delays = %v, want the 7 s the server asked for", status, delays)
		}
	}
}

func TestFetchRetriesConnectionError(t *testing.T) {
	track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) { io.WriteString(w, "ABCD") })
	var requests atomic.Int32
	client := newTestClient()
	client.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if requests.Add(1) == 1 {
			return nil, errors.New("stream error: PROTOCOL_ERROR")
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	output := createOutput(t)
	if err := client.Fetch(t.Context(), []Output{{Track: track, Writer: output}}, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := readOutput(t, output); got != "initABCD" || requests.Load() != 2 {
		t.Fatalf("output = %q after %d requests, want one complete segment after two", got, requests.Load())
	}
}

func TestFetchStopsWhenAttemptsRunOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter)
		want    string
	}{
		{"unavailable", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, "HTTP 503"},
		{"truncated", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "4")
			io.WriteString(w, "AB")
		}, "unexpected EOF"},
		{"short", func(w http.ResponseWriter) { io.WriteString(w, "AB") }, "expected 4 bytes, received 2"},
	} {
		var requests atomic.Int32
		track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) {
			requests.Add(1)
			tc.respond(w)
		})
		err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: createOutput(t)}}, 1, nil)
		if err == nil || !strings.Contains(err.Error(), "after 5 attempts") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q after 5 attempts", tc.name, err, tc.want)
		}
		if got := requests.Load(); got != 5 {
			t.Errorf("%s: requests = %d, want 5", tc.name, got)
		}
	}
}

func TestFetchDoesNotRetryPermanentErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter)
		want    string
	}{
		{"denied", func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }, "HTTP 403"},
		{"long wait", func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "61")
			w.WriteHeader(http.StatusTooManyRequests)
		}, "HTTP 429"},
		{"HTML type", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "ABCD")
		}, "HTML"},
		{"HTML body", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "video/mp4")
			io.WriteString(w, "<html>synthetic denial</html>")
		}, "HTML"},
	} {
		var requests atomic.Int32
		track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) {
			requests.Add(1)
			tc.respond(w)
		})
		output := createOutput(t)
		err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: output}}, 1, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) || requests.Load() != 1 {
			t.Errorf("%s: error = %v after %d requests, want %q after one", tc.name, err, requests.Load(), tc.want)
		}
		if got := readOutput(t, output); got != "init" {
			t.Errorf("%s: output = %q, want no segment bytes", tc.name, got)
		}
	}
}

func TestFetchReportsTheErrorThatStoppedTheOthers(t *testing.T) {
	othersRunning := make(chan struct{}, 3)
	track := serveTrack(t, []int64{4, 4, 4, 4, 4, 4, 4, 4}, func(w http.ResponseWriter, r *http.Request, i int) {
		if i == 2 {
			for range 3 {
				<-othersRunning
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		othersRunning <- struct{}{}
		<-r.Context().Done()
	})
	start := time.Now()
	err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: createOutput(t)}}, 4, nil)
	if err == nil || err.Error() != "video segment 3: request failed: HTTP 403 Forbidden" {
		t.Fatalf("error = %v, want the HTTP 403 of segment 3", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("the other requests were not stopped: %v", elapsed)
	}
}

func TestFetchStopsOnCancellation(t *testing.T) {
	started := make(chan struct{}, 2)
	track := serveTrack(t, []int64{4, 4, 4}, func(w http.ResponseWriter, r *http.Request, i int) {
		if i == 0 {
			io.WriteString(w, "AB")
			w.(http.Flusher).Flush()
		}
		started <- struct{}{}
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		<-started
		cancel()
	}()
	if err := newTestClient().Fetch(ctx, []Output{{Track: track, Writer: createOutput(t)}}, 2, nil); err != context.Canceled {
		t.Fatalf("error = %v, want cancellation", err)
	}
}

func TestFetchStopsWaitingOnCancellation(t *testing.T) {
	track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := NewClient().Fetch(ctx, []Output{{Track: track, Writer: createOutput(t)}}, 1, nil)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("error = %v after %v, want the wait to stop with the context", err, time.Since(start))
	}
}

type failingWriter struct{}

func (failingWriter) WriteAt(data []byte, offset int64) (int, error) {
	if offset == 0 {
		return len(data), nil
	}
	return 0, errors.New("disk full")
}

func TestFetchDoesNotRetryWriteFailure(t *testing.T) {
	var requests atomic.Int32
	track := serveTrack(t, []int64{4}, func(w http.ResponseWriter, _ *http.Request, _ int) {
		requests.Add(1)
		io.WriteString(w, "ABCD")
	})
	err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: failingWriter{}}}, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "disk full") || requests.Load() != 1 {
		t.Fatalf("error = %v after %d requests, want the write failure after one", err, requests.Load())
	}
}

func TestFetchWritesEveryTrack(t *testing.T) {
	video := serveTrack(t, []int64{2, 2}, func(w http.ResponseWriter, _ *http.Request, i int) { fmt.Fprintf(w, "V%d", i) })
	audio := serveTrack(t, []int64{2}, func(w http.ResponseWriter, _ *http.Request, i int) { fmt.Fprintf(w, "A%d", i) })
	videoOutput, audioOutput := createOutput(t), createOutput(t)
	var mu sync.Mutex
	hashes := map[string]Hash{}
	complete := func(track *TrackPlan, index int, hash Hash) error {
		mu.Lock()
		defer mu.Unlock()
		hashes[fmt.Sprint(track.Kind, index)] = hash
		return nil
	}
	audio.Kind = "audio"
	if err := newTestClient().Fetch(t.Context(), []Output{{Track: video, Writer: videoOutput}, {Track: audio, Writer: audioOutput}}, 4, complete); err != nil {
		t.Fatal(err)
	}
	if got := readOutput(t, videoOutput) + "|" + readOutput(t, audioOutput); got != "initV0V1|initA0" {
		t.Fatalf("outputs = %q", got)
	}
	want := map[string]Hash{"video0": sha256.Sum256([]byte("V0")), "video1": sha256.Sum256([]byte("V1")), "audio0": sha256.Sum256([]byte("A0"))}
	if !maps.Equal(hashes, want) {
		t.Fatalf("hashes = %x, want %x", hashes, want)
	}
}

func TestFetchSkipsSegmentsThatTheOutputHas(t *testing.T) {
	var requests atomic.Int32
	track := serveTrack(t, []int64{2, 2, 2}, func(w http.ResponseWriter, _ *http.Request, i int) {
		requests.Add(1)
		fmt.Fprintf(w, "S%d", i)
	})
	output := createOutput(t)
	if _, err := output.WriteAt([]byte("old"), track.Segments[1].Offset-1); err != nil {
		t.Fatal(err)
	}
	if err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: output, Have: []bool{false, true, false}}}, 2, nil); err != nil {
		t.Fatal(err)
	}
	if got := readOutput(t, output); got != "initS0ldS2" || requests.Load() != 2 {
		t.Fatalf("output = %q after %d requests", got, requests.Load())
	}
}

func TestFetchStopsWhenASegmentCannotBeRecorded(t *testing.T) {
	track := serveTrack(t, []int64{2, 2}, func(w http.ResponseWriter, _ *http.Request, i int) { fmt.Fprintf(w, "S%d", i) })
	full := errors.New("disk full")
	err := newTestClient().Fetch(t.Context(), []Output{{Track: track, Writer: createOutput(t)}}, 1, func(*TrackPlan, int, Hash) error { return full })
	if !errors.Is(err, full) {
		t.Fatalf("error = %v, want %v", err, full)
	}
}

func TestFetchRejectsZeroJobs(t *testing.T) {
	if err := NewClient().Fetch(t.Context(), nil, 0, nil); err == nil {
		t.Fatal("zero jobs were accepted")
	}
}

func TestRetryDelayGrowsWithinBounds(t *testing.T) {
	for attempt, limit := range map[int]time.Duration{
		1: 500 * time.Millisecond, 2: time.Second, 3: 2 * time.Second, 4: 4 * time.Second, 9: 10 * time.Second,
	} {
		for range 100 {
			if delay := retryDelay(attempt, errors.New("short body")); delay < limit/2 || delay > limit {
				t.Fatalf("attempt %d: delay = %v, want between %v and %v", attempt, delay, limit/2, limit)
			}
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                              0,
		"-1":                            0,
		"soon":                          0,
		"12":                            12 * time.Second,
		"Sat, 02 Jan 2027 03:04:35 GMT": 30 * time.Second,
		"Sat, 02 Jan 2027 03:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(value, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", value, got, want)
		}
	}
}
