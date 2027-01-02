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
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const progressInterval = 200 * time.Millisecond

// progress reports how much of a download is complete. On a terminal it redraws
// one line; elsewhere it prints the total once, so that logs stay short.
type progress struct {
	output   io.Writer
	terminal bool
	total    int64

	mu    sync.Mutex
	done  int64
	drawn time.Time
}

func startProgress(output io.Writer, done, total int64) *progress {
	p := &progress{output: output, terminal: isTerminal(output), done: done, total: total}
	if p.terminal {
		p.draw()
	} else {
		fmt.Fprintf(output, "Downloading %s MB\n", megabytes(total-done))
	}
	return p
}

// add records complete bytes. Fetch calls it from several goroutines.
func (p *progress) add(size int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += size
	if p.terminal && (p.done == p.total || time.Since(p.drawn) >= progressInterval) {
		p.draw()
	}
}

// finish ends the line, so that the next message starts on its own.
func (p *progress) finish() {
	if p.terminal {
		fmt.Fprintln(p.output)
	}
}

func (p *progress) draw() {
	total := megabytes(p.total)
	percent := 100 * float64(p.done) / float64(p.total)
	// The fixed width keeps a shorter line from leaving old characters behind.
	fmt.Fprintf(p.output, "\rDownloading %*s / %s MB (%3.0f%%)", len(total), megabytes(p.done), total, percent)
	p.drawn = time.Now()
}

func megabytes(size int64) string {
	return fmt.Sprintf("%.1f", float64(size)/1e6)
}

func isTerminal(output io.Writer) bool {
	file, ok := output.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
