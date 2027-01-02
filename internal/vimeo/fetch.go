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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	maxSegmentAttempts = 5
	firstRetryDelay    = 500 * time.Millisecond
	maxRetryDelay      = 10 * time.Second
	maxRetryAfter      = 60 * time.Second
)

// Output is where one track goes. Fetch writes from several goroutines at once,
// each to its own range, which io.WriterAt allows.
type Output struct {
	Track  *TrackPlan
	Writer io.WriterAt
}

// Fetch downloads every segment of the outputs with up to jobs requests at a
// time. The outputs are complete only when it returns nil: the first segment
// that fails for good stops the others, and its error is returned.
//
// If progress is not nil, it receives the size of every part that is complete,
// from several goroutines at once. The sizes add up to the size of the tracks.
func (c *Client) Fetch(ctx context.Context, outputs []Output, jobs int, progress func(size int64)) error {
	if jobs < 1 {
		return errors.New("the number of jobs must be at least 1")
	}
	if progress == nil {
		progress = func(int64) {}
	}
	for _, output := range outputs {
		if _, err := output.Writer.WriteAt(output.Track.Init, 0); err != nil {
			return fmt.Errorf("writing %s failed: %w", output.Track.Kind, err)
		}
		progress(int64(len(output.Track.Init)))
	}

	type job struct {
		output Output
		index  int
	}
	queue := make(chan job)
	workerCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var workers sync.WaitGroup
	for range jobs {
		workers.Go(func() {
			for next := range queue {
				track := next.output.Track
				segment := track.Segments[next.index]
				if err := c.fetchSegment(workerCtx, segment, next.output.Writer); err != nil {
					// Only the first cause is kept, so the cancellations
					// that it triggers in other workers do not hide it.
					stop(fmt.Errorf("%s segment %d: %w", track.Kind, next.index+1, err))
					return
				}
				progress(segment.Size)
			}
		})
	}
	func() {
		defer close(queue)
		for _, output := range outputs {
			for i := range output.Track.Segments {
				select {
				case queue <- job{output, i}:
				case <-workerCtx.Done():
					return
				}
			}
		}
	}()
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(workerCtx)
}

// fetchSegment requests a segment until its range is complete or the error is
// permanent. A repeated attempt overwrites the same range.
func (c *Client) fetchSegment(ctx context.Context, segment SegmentPlan, output io.WriterAt) error {
	for attempt := 1; ; attempt++ {
		retryable, err := c.fetchSegmentOnce(ctx, segment, output)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		if !retryable || attempt == maxSegmentAttempts {
			if attempt > 1 {
				return fmt.Errorf("failed after %d attempts: %w", attempt, err)
			}
			return err
		}
		wait := c.wait
		if wait == nil {
			wait = waitContext
		}
		if err := wait(ctx, retryDelay(attempt, err)); err != nil {
			return err
		}
	}
}

// fetchSegmentOnce reports whether a failed attempt can be repeated.
func (c *Client) fetchSegmentOnce(ctx context.Context, segment SegmentPlan, output io.WriterAt) (retryable bool, err error) {
	res, err := c.get(ctx, segment.URL)
	if err != nil {
		var requestErr *RequestError
		var statusErr *StatusError
		retryable := errors.As(err, &requestErr) || (errors.As(err, &statusErr) && statusErr.temporary())
		return retryable && !errors.Is(err, context.Canceled), fmt.Errorf("request failed: %w", err)
	}
	defer res.Body.Close()
	body := bufio.NewReader(res.Body)
	firstBytes, _ := body.Peek(64)
	if isHTML(res.Header.Get("Content-Type")) || looksLikeHTML(firstBytes) {
		return false, errors.New("response is HTML, not media")
	}

	// The limit keeps an oversized response out of the next segment's range.
	writer := &errorRecorder{Writer: io.NewOffsetWriter(output, segment.Offset)}
	written, err := io.Copy(writer, io.LimitReader(body, segment.Size))
	if writer.err != nil {
		return false, fmt.Errorf("writing failed: %w", writer.err)
	}
	if err == nil && written == segment.Size {
		if _, err = body.ReadByte(); err == nil {
			return false, fmt.Errorf("size mismatch: expected %d bytes, received more", segment.Size)
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
	}
	if err != nil {
		return !errors.Is(err, context.Canceled), fmt.Errorf("download failed: %w", err)
	}
	return true, fmt.Errorf("size mismatch: expected %d bytes, received %d", segment.Size, written)
}

// errorRecorder tells a failed write apart from a failed read in io.Copy.
type errorRecorder struct {
	io.Writer
	err error
}

func (w *errorRecorder) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err != nil {
		w.err = err
	}
	return n, err
}

// retryDelay returns the wait after a failed attempt, counted from 1. It doubles
// every time and is shortened at random by up to half, so that clients which
// failed together do not come back together.
func retryDelay(attempt int, err error) time.Duration {
	delay := min(firstRetryDelay<<(attempt-1), maxRetryDelay)
	delay -= rand.N(delay/2 + 1)
	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		delay = max(delay, statusErr.RetryAfter)
	}
	return delay
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// parseRetryAfter reads both forms of the header: seconds and an HTTP date.
func parseRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 31); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(date.Sub(now), 0)
	}
	return 0
}
