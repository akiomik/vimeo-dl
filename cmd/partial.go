package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/akiomik/vimeo-dl/internal/vimeo"
)

const (
	stateName    = "state"
	stateVersion = "vimeo-dl-1"
	combinedName = "combined.mp4"
	// maxStateSize is far above 200,000 lines, the most that a plan can need.
	maxStateSize = 64 << 20
)

// partial is the directory that keeps an unfinished download, so that a later
// run can continue it. It holds one file per track and a list of the complete
// segments with their hashes. One run owns it until it is closed.
type partial struct {
	directory string
	plan      *vimeo.Plan
	outputs   []vimeo.Output
	files     []*os.File
	state     *os.File

	mu       sync.Mutex
	complete int64 // bytes of complete segments and init data
}

// openPartial creates the directory or continues the download in it.
func openPartial(ctx context.Context, directory string, plan *vimeo.Plan) (*partial, error) {
	p := &partial{directory: directory, plan: plan}
	if err := p.open(ctx); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *partial) open(ctx context.Context) error {
	directory := p.directory
	if err := os.Mkdir(directory, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	foreign := fmt.Errorf("%s exists and is not part of this download; remove it or choose another --output-file-name", directory)
	if !info.IsDir() {
		return foreign
	}
	// The root keeps a symbolic link in the directory from leading elsewhere.
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()

	// The state file is created before anything else, so other content without
	// one belongs to someone else.
	if _, err := root.Lstat(stateName); errors.Is(err, fs.ErrNotExist) {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return foreign
		}
	}
	statePath := filepath.Join(directory, stateName)
	if p.state, err = openLocked(statePath); err != nil {
		if errors.Is(err, errLocked) {
			return fmt.Errorf("another vimeo-dl is downloading to %s", directory)
		}
		return err
	}
	// A run that just finished may have removed the file before the lock.
	if locked, err := p.state.Stat(); err != nil {
		return err
	} else if current, err := os.Lstat(statePath); err != nil || !os.SameFile(locked, current) {
		return fmt.Errorf("another vimeo-dl was using %s; run the command again", directory)
	}
	lines, err := p.readState()
	if err != nil {
		return err
	}
	header := fmt.Sprintf("%s %x", stateVersion, p.plan.Digest())
	if len(lines) == 0 {
		if _, err := p.state.WriteString(header + "\n"); err != nil {
			return err
		}
	} else {
		if lines[0] != header {
			return foreign
		}
		lines = lines[1:]
	}

	for _, track := range p.plan.Tracks() {
		file, err := root.OpenFile(track.Kind+".mp4", os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		p.files = append(p.files, file)
		// Nothing after the planned bytes belongs to the track.
		if err := file.Truncate(track.Size); err != nil {
			return err
		}
		p.outputs = append(p.outputs, vimeo.Output{Track: track, Writer: file, Have: make([]bool, len(track.Segments))})
		p.complete += int64(len(track.Init))
	}
	return p.verify(ctx, lines)
}

// readState returns the lines of the list and moves to its end. It ends a line
// that was cut when the process stopped, so that the next one starts on its own.
func (p *partial) readState() ([]string, error) {
	data, err := io.ReadAll(io.LimitReader(p.state, maxStateSize))
	if err != nil || len(data) == 0 {
		return nil, err
	}
	if data[len(data)-1] != '\n' {
		if _, err := p.state.WriteString("\n"); err != nil {
			return nil, err
		}
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), nil
}

// verify marks the listed segments whose bytes are still in the track files.
// Everything else is fetched again, so the list never has to be trusted.
func (p *partial) verify(ctx context.Context, lines []string) error {
	for _, line := range lines {
		if err := ctx.Err(); err != nil {
			return err
		}
		var kind, sum string
		var index int
		if _, err := fmt.Sscanf(line, "%s %d %s", &kind, &index, &sum); err != nil {
			continue
		}
		for i, output := range p.outputs {
			if output.Track.Kind != kind || index < 0 || index >= len(output.Have) || output.Have[index] {
				continue
			}
			segment := output.Track.Segments[index]
			digest := sha256.New()
			if _, err := io.Copy(digest, io.NewSectionReader(p.files[i], segment.Offset, segment.Size)); err != nil {
				return err
			}
			if fmt.Sprintf("%x", digest.Sum(nil)) == sum {
				output.Have[index] = true
				p.complete += segment.Size
			}
		}
	}
	return nil
}

// add records a complete segment. Fetch calls it from several goroutines.
func (p *partial) add(track *vimeo.TrackPlan, index int, hash vimeo.Hash) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := fmt.Fprintf(p.state, "%s %d %x\n", track.Kind, index, hash); err != nil {
		return err
	}
	p.complete += track.Segments[index].Size
	return nil
}

// fetch downloads what is missing and closes the track files. The run still owns
// the directory afterwards.
func (p *partial) fetch(ctx context.Context, client *vimeo.Client, jobs int, messages io.Writer) error {
	var total int64
	for _, track := range p.plan.Tracks() {
		total += track.Size
	}
	if p.resumable() {
		fmt.Fprintf(messages, "Continuing with %s MB from %s\n", megabytes(p.complete), p.directory)
	}
	progress := startProgress(messages, p.complete, total)
	err := client.Fetch(ctx, p.outputs, jobs, func(track *vimeo.TrackPlan, index int, hash vimeo.Hash) error {
		if err := p.add(track, index, hash); err != nil {
			return err
		}
		progress.add(track.Segments[index].Size)
		return nil
	})
	progress.finish()
	return errors.Join(err, p.closeTracks())
}

// resumable reports whether a later run can use something from this one.
func (p *partial) resumable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	var initial int64
	for _, track := range p.plan.Tracks() {
		initial += int64(len(track.Init))
	}
	return p.complete > initial
}

// paths returns the track files, video first.
func (p *partial) paths() []string {
	var paths []string
	for _, track := range p.plan.Tracks() {
		paths = append(paths, filepath.Join(p.directory, track.Kind+".mp4"))
	}
	return paths
}

func (p *partial) combinedPath() string { return filepath.Join(p.directory, combinedName) }

func (p *partial) closeTracks() error {
	var errs []error
	for _, file := range p.files {
		errs = append(errs, file.Close())
	}
	p.files = nil
	return errors.Join(errs...)
}

// close gives up the directory and keeps its content.
func (p *partial) close() {
	p.closeTracks()
	if p.state != nil {
		p.state.Close()
		p.state = nil
	}
}

// remove deletes what this program puts in the directory, and nothing else.
func (p *partial) remove() error {
	p.closeTracks()
	paths := append(p.paths(), p.combinedPath())
	// Unix can delete the state while it is locked, which leaves no moment for
	// another run to take it over. Windows has to close it first.
	state := filepath.Join(p.directory, stateName)
	os.Remove(state)
	p.close()
	for _, path := range append(paths, state, p.directory) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
