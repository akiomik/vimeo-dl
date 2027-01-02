// Package mp4 combines one fragmented video track and one fragmented audio
// track into a regular MP4 file. Samples are copied, never decoded.
package mp4

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
)

const (
	// maxMetadataSize bounds the moov and moof boxes that are read into memory.
	maxMetadataSize = 16 << 20
	// maxIndexSize is above the largest index that maxSamples allows.
	maxIndexSize = 1 << 30
)

// maxSamples is enough for three days at 60 frames per second. Only the fuzz
// test lowers it.
var maxSamples = 1 << 24

// Mux reads two fragmented MP4 files, each with one track, and writes one MP4
// file with both tracks and the index in front of the media data.
func Mux(ctx context.Context, output io.Writer, video, audio io.ReaderAt, videoSize, audioSize int64) error {
	tracks := make([]*track, 2)
	for i, input := range []struct {
		name   string
		reader io.ReaderAt
		size   int64
	}{{"video", video, videoSize}, {"audio", audio, audioSize}} {
		track, err := readTrack(input.reader, input.size)
		if err != nil {
			return fmt.Errorf("%s track: %w", input.name, err)
		}
		track.id = uint32(i + 1)
		switch {
		case input.name != "audio":
			track.roll = nil
		case track.roll == nil && track.entry == "mp4a":
			// Players by Apple drop the first 2112 samples of AAC, unless this
			// says that the edit list already leaves out the priming samples:
			// https://developer.apple.com/documentation/quicktime-file-format/using_track_structures_to_represent_encode_delay_explictly
			// One packet before the first one is what AAC needs to decode.
			track.roll = []byte{0xff, 0xff}
		}
		tracks[i] = track
	}
	return write(ctx, output, tracks)
}

type sample struct {
	size        uint32
	duration    uint32
	composition int32
	sync        bool
}

// chunk is a run of samples that are contiguous in the input.
type chunk struct {
	track       *track
	input       int64 // offset in the input
	size        int64
	output      int64 // offset in the output
	time        uint64
	samples     int
	description uint32
}

type track struct {
	id        uint32
	input     io.ReaderAt
	movie     []byte // moov payload
	entry     string // kind of the first sample entry, which names the codec
	timescale uint32
	samples   []sample
	chunks    []*chunk
	end       uint64 // decode time after the last sample
	// roll is how many samples a player decodes before the one it seeks to. It
	// is kept for audio, where it is the same for every sample.
	roll []byte
}

// defaults are the trex values that fragments fall back to.
type defaults struct{ trackID, description, duration, size, flags uint32 }

func readTrack(input io.ReaderAt, size int64) (*track, error) {
	t := &track{input: input}
	var trex defaults
	for offset := int64(0); offset < size; {
		kind, header, length, err := readHeader(input, offset, size)
		if err != nil {
			return nil, err
		}
		if kind == "moov" || kind == "moof" {
			if length > maxMetadataSize {
				return nil, fmt.Errorf("%s is too large", kind)
			}
			payload := make([]byte, length-header)
			if _, err := input.ReadAt(payload, offset+header); err != nil {
				return nil, err
			}
			if kind == "moov" {
				if t.movie != nil {
					return nil, errors.New("more than one moov")
				}
				t.movie = payload
				if trex, err = t.readMovie(); err != nil {
					return nil, err
				}
			} else {
				if t.movie == nil {
					return nil, errors.New("fragment before moov")
				}
				if err := t.readFragment(payload, offset, size, trex); err != nil {
					return nil, err
				}
			}
		}
		offset += length
	}
	if len(t.samples) == 0 {
		return nil, errors.New("no samples")
	}
	return t, nil
}

func readHeader(input io.ReaderAt, offset, end int64) (kind string, header, length int64, err error) {
	var buffer [16]byte
	if end-offset < 8 {
		return "", 0, 0, errors.New("truncated box")
	}
	if _, err := input.ReadAt(buffer[:8], offset); err != nil {
		return "", 0, 0, err
	}
	header, length = 8, int64(binary.BigEndian.Uint32(buffer[:4]))
	switch length {
	case 0:
		length = end - offset
	case 1:
		if end-offset < 16 {
			return "", 0, 0, errors.New("truncated box")
		}
		if _, err := input.ReadAt(buffer[8:], offset+8); err != nil {
			return "", 0, 0, err
		}
		header, length = 16, int64(binary.BigEndian.Uint64(buffer[8:]))
	}
	if length < header || length > end-offset {
		return "", 0, 0, fmt.Errorf("box %q has an invalid size", buffer[4:8])
	}
	return string(buffer[4:8]), header, length, nil
}

func (t *track) readMovie() (defaults, error) {
	var trex defaults
	boxes, err := children(t.movie)
	if err != nil {
		return trex, err
	}
	if n := count(boxes, "trak"); n != 1 {
		return trex, fmt.Errorf("moov has %d tracks, want 1", n)
	}
	mdhd, err := find(boxes, "trak", "mdia", "mdhd")
	if err != nil {
		return trex, err
	}
	r := reader{data: mdhd}
	if version, _ := r.versionFlags(); version == 1 {
		r.skip(16)
	} else {
		r.skip(8)
	}
	t.timescale = r.u32()
	if r.failed || t.timescale == 0 {
		return trex, errors.New("invalid mdhd")
	}
	stsd, err := find(boxes, "trak", "mdia", "minf", "stbl", "stsd")
	if err != nil {
		return trex, err
	}
	r = reader{data: stsd}
	r.skip(8)
	entries, err := children(r.data)
	if err != nil || r.failed || len(entries) == 0 {
		return trex, errors.New("invalid stsd")
	}
	for _, entry := range entries {
		if entry.kind == "encv" || entry.kind == "enca" {
			return trex, errors.New("the media is encrypted")
		}
	}
	t.entry = entries[0].kind
	if tables, err := find(boxes, "trak", "mdia", "minf", "stbl"); err == nil {
		if err := t.readRoll(tables); err != nil {
			return trex, err
		}
	}
	payload, err := find(boxes, "mvex", "trex")
	if err != nil {
		return trex, err
	}
	r = reader{data: payload}
	r.skip(4)
	trex = defaults{r.u32(), r.u32(), r.u32(), r.u32(), r.u32()}
	if r.failed {
		return trex, errors.New("invalid trex")
	}
	return trex, nil
}

// readRoll remembers the first roll distance among the sample groups.
func (t *track) readRoll(container []byte) error {
	boxes, err := children(container)
	if err != nil {
		return err
	}
	for _, box := range boxes {
		if box.kind != "sgpd" || t.roll != nil {
			continue
		}
		r := reader{data: box.payload}
		version, _ := r.versionFlags()
		if string(r.take(4)) != "roll" || version != 1 {
			continue
		}
		length := r.u32()
		if count := r.u32(); count == 0 {
			continue
		}
		if length == 0 {
			length = r.u32()
		}
		if distance := r.take(2); !r.failed && length == 2 {
			t.roll = distance
		}
	}
	return nil
}

const sampleIsNonSync = 0x10000

func (t *track) readFragment(payload []byte, moof, inputSize int64, values defaults) error {
	boxes, err := children(payload)
	if err != nil {
		return err
	}
	if n := count(boxes, "traf"); n != 1 {
		return fmt.Errorf("fragment has %d tracks, want 1", n)
	}
	traf, err := find(boxes, "traf")
	if err != nil {
		return err
	}
	if boxes, err = children(traf); err != nil {
		return err
	}
	if err := t.readRoll(traf); err != nil {
		return err
	}
	tfhd, err := find(boxes, "tfhd")
	if err != nil {
		return err
	}
	r := reader{data: tfhd}
	_, flags := r.versionFlags()
	if id := r.u32(); id != values.trackID {
		return fmt.Errorf("fragment is for track %d, want %d", id, values.trackID)
	}
	base := moof
	if flags&0x1 != 0 {
		base = int64(r.u64())
	}
	for _, field := range []struct {
		flag  uint32
		value *uint32
	}{{0x2, &values.description}, {0x8, &values.duration}, {0x10, &values.size}, {0x20, &values.flags}} {
		if flags&field.flag != 0 {
			*field.value = r.u32()
		}
	}
	if r.failed || base < 0 {
		return errors.New("invalid tfhd")
	}

	if tfdt, err := find(boxes, "tfdt"); err == nil {
		r := reader{data: tfdt}
		var start uint64
		if version, _ := r.versionFlags(); version == 1 {
			start = r.u64()
		} else {
			start = uint64(r.u32())
		}
		if r.failed {
			return errors.New("invalid tfdt")
		}
		if err := t.startAt(start); err != nil {
			return err
		}
	}

	offset := base
	for _, box := range boxes {
		if box.kind != "trun" {
			continue
		}
		if offset, err = t.readRun(box.payload, base, offset, inputSize, values); err != nil {
			return err
		}
	}
	return nil
}

// startAt moves the end of the track to the start of the next fragment. The last
// sample lasts until then, whatever duration it has in its own fragment: start
// times are exact, while durations can be rounded.
func (t *track) startAt(start uint64) error {
	if start == t.end {
		return nil
	}
	if len(t.samples) == 0 {
		return errors.New("track does not start at zero")
	}
	last := &t.samples[len(t.samples)-1]
	lastStart := t.end - uint64(last.duration)
	if start <= lastStart {
		return errors.New("fragments overlap")
	}
	if start-lastStart > math.MaxUint32 {
		return errors.New("gap between fragments is too long")
	}
	last.duration = uint32(start - lastStart)
	t.end = start
	return nil
}

func (t *track) readRun(payload []byte, base, offset, inputSize int64, values defaults) (int64, error) {
	r := reader{data: payload}
	_, flags := r.versionFlags()
	n := r.u32()
	if flags&0x1 != 0 {
		offset = base + int64(int32(r.u32()))
	}
	firstFlags := values.flags
	if flags&0x4 != 0 {
		firstFlags = r.u32()
	}
	width := 0
	for _, flag := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&flag != 0 {
			width += 4
		}
	}
	if r.failed || int64(len(r.data)) < int64(n)*int64(width) || offset < 0 {
		return 0, errors.New("invalid trun")
	}
	if n == 0 {
		return offset, nil
	}
	if int64(n) > int64(maxSamples-len(t.samples)) {
		return 0, errors.New("too many samples")
	}
	c := &chunk{track: t, input: offset, time: t.end, description: values.description}
	for i := uint32(0); i < n; i++ {
		s := sample{size: values.size, duration: values.duration}
		sampleFlags := values.flags
		if i == 0 {
			sampleFlags = firstFlags
		}
		if flags&0x100 != 0 {
			s.duration = r.u32()
		}
		if flags&0x200 != 0 {
			s.size = r.u32()
		}
		if flags&0x400 != 0 {
			sampleFlags = r.u32()
		}
		if flags&0x800 != 0 {
			s.composition = int32(r.u32())
		}
		s.sync = sampleFlags&sampleIsNonSync == 0
		c.size += int64(s.size)
		t.end += uint64(s.duration)
		if c.size > inputSize-offset {
			return 0, errors.New("samples lie outside the file")
		}
		t.samples = append(t.samples, s)
	}
	c.samples = int(n)
	t.chunks = append(t.chunks, c)
	return offset + c.size, nil
}

func write(ctx context.Context, output io.Writer, tracks []*track) error {
	var chunks []*chunk
	var mediaSize int64
	for _, t := range tracks {
		chunks = append(chunks, t.chunks...)
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		return float64(chunks[i].time)/float64(chunks[i].track.timescale) < float64(chunks[j].time)/float64(chunks[j].track.timescale)
	})
	for _, c := range chunks {
		c.output = mediaSize
		mediaSize += c.size
	}

	fileType := box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2mp41"))
	// The index comes first, so its size decides the offsets that it holds. The
	// size does not depend on their values.
	wide := mediaSize > math.MaxUint32-maxIndexSize
	movie, err := buildMovie(tracks, 0, wide)
	if err != nil {
		return err
	}
	header := make([]byte, 16)
	binary.BigEndian.PutUint32(header, 1)
	copy(header[4:], "mdat")
	binary.BigEndian.PutUint64(header[8:], uint64(mediaSize+16))
	if movie, err = buildMovie(tracks, int64(len(fileType)+len(movie)+len(header)), wide); err != nil {
		return err
	}
	// Chunks can be a single sample, so small writes are collected.
	buffer := bufio.NewWriterSize(output, 1<<20)
	for _, data := range [][]byte{fileType, movie, header} {
		if _, err := buffer.Write(data); err != nil {
			return err
		}
	}
	for _, c := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.Copy(buffer, io.NewSectionReader(c.track.input, c.input, c.size)); err != nil {
			return err
		}
	}
	return buffer.Flush()
}
