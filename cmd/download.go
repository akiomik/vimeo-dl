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
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/akiomik/vimeo-dl/internal/vimeo"
)

type downloadOptions struct {
	Input          string
	UserAgent      string
	VideoID        string
	AudioID        string
	FFmpegPath     string
	OutputFilename string
	Combine        bool
	Jobs           int
	RequestTimeout *time.Duration
	Messages       io.Writer
}

type stagedFile struct {
	temporary string
	final     string
}

type publishedFile struct {
	path string
	info os.FileInfo
}

func runDownloadContext(ctx context.Context, options downloadOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.Jobs < 1 {
		return errors.New("--jobs must be at least 1")
	}
	if options.RequestTimeout != nil && *options.RequestTimeout < 0 {
		return errors.New("--request-timeout must not be negative")
	}
	if strings.Contains(options.Input, `\u0026`) {
		return errors.New("input URL contains a literal \\u0026; copy the decoded URL and quote it in the shell")
	}
	manifestURL, err := url.Parse(options.Input)
	if err != nil || manifestURL == nil || (manifestURL.Scheme != "http" && manifestURL.Scheme != "https") || manifestURL.Host == "" {
		return errors.New("input must be an absolute HTTP or HTTPS manifest URL")
	}
	if (manifestURL.Hostname() == "vimeo.com" || manifestURL.Hostname() == "www.vimeo.com") && !strings.HasSuffix(manifestURL.Path, ".json") {
		return errors.New("input is a Vimeo video page; use its master.json or playlist.json manifest URL")
	}

	client := vimeo.NewClient()
	if options.RequestTimeout != nil {
		client.Client.Timeout = *options.RequestTimeout
	}
	if options.UserAgent != "" {
		client.UserAgent = options.UserAgent
	}
	manifest, err := client.GetManifest(ctx, manifestURL)
	if err != nil {
		return err
	}

	name := options.OutputFilename
	if name == "" {
		if strings.IndexFunc(manifest.ClipId, unicode.IsControl) >= 0 {
			return errors.New("manifest clip_id cannot be used as an output name; specify --output-file-name")
		}
		if manifest.ClipId == "." || manifest.ClipId == ".." || strings.ContainsAny(manifest.ClipId, `/\:`) {
			return errors.New("manifest clip_id cannot be used as an output name; specify --output-file-name")
		}
		name = manifest.ClipId
	}
	includeAudio := len(manifest.Audio) > 0
	if options.Combine && !includeAudio {
		return errors.New("--combine was requested but the manifest has no audio track")
	}
	plan, err := manifest.Plan(options.VideoID, options.AudioID)
	if err != nil {
		return err
	}

	videoFinal := name + "-video.mp4"
	audioFinal := name + "-audio.mp4"
	combinedFinal := name + ".mp4"
	if options.Combine {
		if err := ensureAbsent(combinedFinal); err != nil {
			return err
		}
	} else {
		if err := ensureAbsent(videoFinal); err != nil {
			return err
		}
		if includeAudio {
			if err := ensureAbsent(audioFinal); err != nil {
				return err
			}
		}
	}

	var ffmpegPath string
	if options.Combine {
		ffmpegPath, err = findFFmpegContext(ctx, options.FFmpegPath)
		if err != nil {
			return err
		}
	}
	stagingDirectory, err := os.MkdirTemp(filepath.Dir(videoFinal), ".vimeo-dl-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingDirectory)

	var total int64
	for _, track := range plan.Tracks() {
		total += track.Size
	}
	progress := startProgress(options.Messages, total)
	temporary, err := fetchToTemp(ctx, client, plan, stagingDirectory, options.Jobs, progress.add)
	progress.finish()
	if err != nil {
		return err
	}
	publish := func(files ...stagedFile) error {
		if err := publishFilesContext(ctx, files...); err != nil {
			return err
		}
		for _, file := range files {
			fmt.Fprintln(options.Messages, "Saved", file.final)
		}
		return nil
	}
	if !includeAudio {
		return publish(stagedFile{temporary[0], videoFinal})
	}
	if !options.Combine {
		return publish(stagedFile{temporary[0], videoFinal}, stagedFile{temporary[1], audioFinal})
	}
	fmt.Fprintln(options.Messages, "Combining video and audio")
	combinedTemp, err := reserveTemp(stagingDirectory)
	if err != nil {
		return err
	}
	if err := combineVideoAndAudioContext(ctx, ffmpegPath, temporary[0], temporary[1], combinedTemp); err != nil {
		return err
	}
	return publish(stagedFile{combinedTemp, combinedFinal})
}

func ensureAbsent(filename string) error {
	_, err := os.Lstat(filename)
	if err == nil {
		return fmt.Errorf("output already exists: %s; choose another --output-file-name", filename)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// fetchToTemp downloads the planned tracks to files in directory and returns
// their paths, video first. The caller removes the directory.
func fetchToTemp(ctx context.Context, client *vimeo.Client, plan *vimeo.Plan, directory string, jobs int, progress func(int64)) ([]string, error) {
	var paths []string
	var files []*os.File
	var outputs []vimeo.Output
	closeFiles := func() error {
		var errs []error
		for _, file := range files {
			errs = append(errs, file.Close())
		}
		files = nil
		return errors.Join(errs...)
	}
	defer closeFiles()
	for _, track := range plan.Tracks() {
		file, err := os.CreateTemp(directory, "*.mp4")
		if err != nil {
			return nil, err
		}
		paths = append(paths, file.Name())
		files = append(files, file)
		outputs = append(outputs, vimeo.Output{Track: track, Writer: file})
	}
	if err := client.Fetch(ctx, outputs, jobs, progress); err != nil {
		return nil, err
	}
	return paths, closeFiles()
}

func reserveTemp(directory string) (string, error) {
	file, err := os.CreateTemp(directory, "*.mp4")
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func publishFilesContext(ctx context.Context, files ...stagedFile) error {
	return publishFilesWithLinkContext(ctx, os.Link, files...)
}

func publishFilesWithLink(link func(string, string) error, files ...stagedFile) error {
	return publishFilesWithLinkContext(context.Background(), link, files...)
}

func publishFilesWithLinkContext(ctx context.Context, link func(string, string) error, files ...stagedFile) error {
	created := make([]publishedFile, 0, len(files))
	rollback := func() {
		for _, previous := range created {
			removeIfUnchanged(previous)
		}
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			rollback()
			return err
		}
		published, err := publishFileContext(ctx, link, file)
		if err != nil {
			rollback()
			return fmt.Errorf("publishing %s failed: %w", file.final, err)
		}
		created = append(created, published)
	}
	if err := ctx.Err(); err != nil {
		rollback()
		return err
	}
	return nil
}

func publishFileContext(ctx context.Context, link func(string, string) error, file stagedFile) (publishedFile, error) {
	temporaryInfo, err := os.Stat(file.temporary)
	if err != nil {
		return publishedFile{}, err
	}
	if err := link(file.temporary, file.final); err == nil {
		return publishedFile{file.final, temporaryInfo}, nil
	}

	// Some filesystems do not support hard links. Copying to an exclusively
	// created destination keeps the no-overwrite guarantee on those volumes.
	source, err := os.Open(file.temporary)
	if err != nil {
		return publishedFile{}, err
	}
	defer source.Close()
	destination, err := os.OpenFile(file.final, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return publishedFile{}, err
	}
	info, statErr := destination.Stat()
	if statErr != nil {
		destination.Close()
		return publishedFile{}, statErr
	}
	published := publishedFile{file.final, info}
	_, copyErr := io.Copy(destination, &cancelableReader{ctx: ctx, input: source})
	closeErr := destination.Close()
	if copyErr != nil {
		removeIfUnchanged(published)
		return publishedFile{}, copyErr
	}
	if closeErr != nil {
		removeIfUnchanged(published)
		return publishedFile{}, closeErr
	}
	return published, nil
}

type cancelableReader struct {
	ctx   context.Context
	input io.Reader
}

func (r *cancelableReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.input.Read(data)
}

func removeIfUnchanged(file publishedFile) {
	current, err := os.Stat(file.path)
	if err == nil && os.SameFile(file.info, current) {
		os.Remove(file.path)
	}
}

func findFFmpeg(configuredPath string) (string, error) {
	return findFFmpegContext(context.Background(), configuredPath)
}

func findFFmpegContext(ctx context.Context, configuredPath string) (string, error) {
	var path string
	var err error
	if configuredPath != "" {
		path, err = filepath.Abs(configuredPath)
		if err != nil {
			return "", fmt.Errorf("invalid --ffmpeg-path: %w", err)
		}
	} else {
		path, err = exec.LookPath("ffmpeg")
		if errors.Is(err, exec.ErrDot) {
			return "", errors.New("ffmpeg was found only through the current directory; pass --ffmpeg-path with the intended executable path or install ffmpeg in an absolute PATH directory")
		}
		if err != nil {
			return "", fmt.Errorf("ffmpeg is required for --combine: %w", err)
		}
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := exec.CommandContext(checkCtx, path, "-version").Run(); err != nil {
		if checkCtx.Err() != nil {
			return "", fmt.Errorf("ffmpeg version check stopped: %w", checkCtx.Err())
		}
		return "", fmt.Errorf("ffmpeg cannot run: %w", err)
	}
	return path, nil
}

const maxFFmpegErrorBytes = 4096

type ffmpegErrorOutput struct {
	mu   sync.Mutex
	tail []byte
}

func (o *ffmpegErrorOutput) Write(data []byte) (int, error) {
	written := len(data)
	o.mu.Lock()
	defer o.mu.Unlock()
	if written >= maxFFmpegErrorBytes {
		o.tail = append(o.tail[:0], data[written-maxFFmpegErrorBytes:]...)
		return written, nil
	}
	if excess := len(o.tail) + written - maxFFmpegErrorBytes; excess > 0 {
		copy(o.tail, o.tail[excess:])
		o.tail = o.tail[:len(o.tail)-excess]
	}
	o.tail = append(o.tail, data...)
	return written, nil
}

func (o *ffmpegErrorOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.tail)
}

func combineVideoAndAudio(ffmpegPath, videoFilename, audioFilename, outputFilename string) error {
	return combineVideoAndAudioContext(context.Background(), ffmpegPath, videoFilename, audioFilename, outputFilename)
}

func combineVideoAndAudioContext(ctx context.Context, ffmpegPath, videoFilename, audioFilename, outputFilename string) error {
	command := exec.CommandContext(ctx, ffmpegPath, "-nostdin", "-y", "-loglevel", "error",
		"-i", videoFilename, "-i", audioFilename,
		"-map", "0:v:0", "-map", "1:a:0", "-c", "copy", outputFilename)
	command.WaitDelay = 5 * time.Second
	output := new(ffmpegErrorOutput)
	command.Stdout = output
	command.Stderr = output
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("ffmpeg failed: %w: %s", err, strings.TrimSpace(output.String()))
	}
	info, err := os.Stat(outputFilename)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("ffmpeg produced an empty output")
	}
	if err := os.Chmod(outputFilename, 0600); err != nil {
		return err
	}
	return nil
}
