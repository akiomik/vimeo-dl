package mp4

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
)

type boxData struct {
	kind    string
	payload []byte
}

func children(data []byte) ([]boxData, error) {
	var boxes []boxData
	for len(data) > 0 {
		if len(data) < 8 {
			return nil, fmt.Errorf("truncated box")
		}
		size := binary.BigEndian.Uint32(data)
		if size < 8 || uint64(size) > uint64(len(data)) {
			return nil, fmt.Errorf("box %q has an invalid size", data[4:8])
		}
		boxes = append(boxes, boxData{string(data[4:8]), data[8:size]})
		data = data[size:]
	}
	return boxes, nil
}

func count(boxes []boxData, kind string) int {
	n := 0
	for _, box := range boxes {
		if box.kind == kind {
			n++
		}
	}
	return n
}

// find returns the payload of the first box at the path.
func find(boxes []boxData, path ...string) ([]byte, error) {
	for _, box := range boxes {
		if box.kind != path[0] {
			continue
		}
		if len(path) == 1 {
			return box.payload, nil
		}
		inner, err := children(box.payload)
		if err != nil {
			return nil, err
		}
		return find(inner, path[1:]...)
	}
	return nil, fmt.Errorf("%s is missing", path[0])
}

// reader decodes big-endian fields and remembers whether the data ran out.
type reader struct {
	data   []byte
	failed bool
}

func (r *reader) take(n int) []byte {
	if len(r.data) < n {
		r.failed = true
		r.data = nil
		return make([]byte, n)
	}
	field := r.data[:n]
	r.data = r.data[n:]
	return field
}

func (r *reader) skip(n int)  { r.take(n) }
func (r *reader) u32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) u64() uint64 { return binary.BigEndian.Uint64(r.take(8)) }

func (r *reader) versionFlags() (version byte, flags uint32) {
	value := r.u32()
	return byte(value >> 24), value & 0xffffff
}

func box(kind string, parts ...[]byte) []byte {
	size := 8
	for _, part := range parts {
		size += len(part)
	}
	data := make([]byte, 0, size)
	data = binary.BigEndian.AppendUint32(data, uint32(size))
	data = append(data, kind...)
	for _, part := range parts {
		data = append(data, part...)
	}
	return data
}

// table builds a full box with an entry count and rows of 32-bit values.
func table(kind string, version byte, rows int, values []uint32) []byte {
	data := make([]byte, 0, 8+4*len(values))
	data = append(data, version, 0, 0, 0)
	data = binary.BigEndian.AppendUint32(data, uint32(rows))
	for _, value := range values {
		data = binary.BigEndian.AppendUint32(data, value)
	}
	return box(kind, data)
}

func movieTimescale(boxes []boxData) (uint32, error) {
	header, err := find(boxes, "mvhd")
	if err != nil {
		return 0, err
	}
	r := reader{data: header}
	if version, _ := r.versionFlags(); version == 1 {
		r.skip(16)
	} else {
		r.skip(8)
	}
	timescale := r.u32()
	if r.failed || timescale == 0 {
		return 0, fmt.Errorf("invalid mvhd")
	}
	return timescale, nil
}

// buildMovie writes the index. Edits and track durations count in the movie
// timescale, and the one of the video can be as coarse as its frame rate. The
// timescale of the audio samples replaces it, so that no sound is cut off.
func buildMovie(tracks []*track, mediaOffset int64, wide bool) ([]byte, error) {
	boxes, err := children(tracks[0].movie)
	if err != nil {
		return nil, err
	}
	header, err := find(boxes, "mvhd")
	if err != nil {
		return nil, err
	}
	timescale := tracks[len(tracks)-1].timescale

	var parts [][]byte
	var longest uint64
	for _, t := range tracks {
		edits, err := t.edits(timescale)
		if err != nil {
			return nil, err
		}
		var duration uint64
		for _, e := range edits {
			duration += e.duration
		}
		longest = max(longest, duration)
		trak, err := t.buildTrack(edits, duration, mediaOffset, wide)
		if err != nil {
			return nil, err
		}
		parts = append(parts, trak)
	}
	// mvhd: creation, modification, timescale, duration, then 76 fixed bytes
	// and the next track ID.
	if header, err = withDuration(header, 1, longest); err != nil || len(header) < 24 {
		return nil, fmt.Errorf("invalid mvhd")
	}
	binary.BigEndian.PutUint32(header[20:], timescale)
	binary.BigEndian.PutUint32(header[len(header)-4:], uint32(len(tracks)+1))
	return box("moov", append([][]byte{box("mvhd", header)}, parts...)...), nil
}

// edit is one row of an edit list. A start of -1 is a pause.
type edit struct {
	duration uint64 // in the movie timescale
	start    int64  // in the track timescale
	rate     uint32
}

// edits returns the edit list of the track, with durations in the given movie
// timescale. A fragmented file usually leaves the last duration at zero, because
// it is not known when the header is written. Zero means until the end. An edit
// can also cut the start, such as the priming samples of AAC.
func (t *track) edits(timescale uint32) ([]edit, error) {
	boxes, err := children(t.movie)
	if err != nil {
		return nil, err
	}
	// Edits count in display time, where reordered frames end later.
	var end, decode int64
	for _, s := range t.samples {
		end = max(end, decode+int64(s.composition)+int64(s.duration))
		decode += int64(s.duration)
	}
	own, err := movieTimescale(boxes)
	if err != nil {
		return nil, err
	}
	edits := []edit{{rate: 1 << 16}}
	if payload, err := find(boxes, "trak", "edts", "elst"); err == nil {
		r := reader{data: payload}
		version, _ := r.versionFlags()
		n := r.u32()
		edits = nil
		for i := uint32(0); i < n && !r.failed; i++ {
			if version == 1 {
				edits = append(edits, edit{r.u64(), int64(r.u64()), r.u32()})
			} else {
				edits = append(edits, edit{uint64(r.u32()), int64(int32(r.u32())), r.u32()})
			}
		}
		if r.failed || len(edits) == 0 {
			return nil, fmt.Errorf("invalid elst")
		}
	}
	last := &edits[len(edits)-1]
	if last.start < 0 || last.start > end {
		return nil, fmt.Errorf("invalid elst")
	}
	toEnd := last.duration == 0
	for i := range edits {
		edits[i].duration = rescale(edits[i].duration, own, timescale)
	}
	if toEnd {
		last.duration = rescale(uint64(end-last.start), t.timescale, timescale)
	}
	return edits, nil
}

func editList(edits []edit) []byte {
	data := binary.BigEndian.AppendUint32(nil, 1<<24)
	data = binary.BigEndian.AppendUint32(data, uint32(len(edits)))
	for _, e := range edits {
		data = binary.BigEndian.AppendUint64(data, e.duration)
		data = binary.BigEndian.AppendUint64(data, uint64(e.start))
		data = binary.BigEndian.AppendUint32(data, e.rate)
	}
	return box("elst", data)
}

// rescale rounds up, so that an edit never ends before its last sample.
func rescale(value uint64, from, to uint32) uint64 {
	high, low := bits.Mul64(value, uint64(to))
	low, carry := bits.Add64(low, uint64(from)-1, 0)
	if high += carry; high >= uint64(from) {
		return math.MaxUint64
	}
	result, _ := bits.Div64(high, low, uint64(from))
	return result
}

// withDuration rewrites mvhd, tkhd or mdhd as version 1 with a new duration.
// Each starts with two times and then has fields 32-bit words before the
// duration.
func withDuration(payload []byte, fields int, duration uint64) ([]byte, error) {
	r := reader{data: payload}
	version, flags := r.versionFlags()
	data := binary.BigEndian.AppendUint32(nil, 1<<24|flags)
	time := func() uint64 {
		if version == 1 {
			return r.u64()
		}
		return uint64(r.u32())
	}
	data = binary.BigEndian.AppendUint64(data, time())
	data = binary.BigEndian.AppendUint64(data, time())
	data = append(data, r.take(4*fields)...)
	time()
	data = binary.BigEndian.AppendUint64(data, duration)
	data = append(data, r.data...)
	if r.failed {
		return nil, fmt.Errorf("invalid header box")
	}
	return data, nil
}

// buildTrack copies the trak box of the input with the durations, the track ID
// and the sample tables filled in. Boxes that it does not know are kept.
func (t *track) buildTrack(edits []edit, duration uint64, mediaOffset int64, wide bool) ([]byte, error) {
	boxes, err := children(t.movie)
	if err != nil {
		return nil, err
	}
	// rebuild goes down only the known path, so nested boxes cannot make it deep.
	var rebuild func(path string, payload []byte) ([]byte, error)
	rebuild = func(path string, payload []byte) ([]byte, error) {
		kind := path[len(path)-4:]
		switch path {
		case "trak.tkhd":
			header, err := withDuration(payload, 2, duration)
			if err != nil {
				return nil, err
			}
			binary.BigEndian.PutUint32(header[20:], t.id)
			return box(kind, header), nil
		case "trak.mdia.mdhd":
			header, err := withDuration(payload, 1, t.end)
			return box(kind, header), err
		case "trak.edts.elst":
			return editList(edits), nil
		case "trak.mdia.minf.stbl":
			return t.sampleTables(payload, mediaOffset, wide)
		case "trak", "trak.edts", "trak.mdia", "trak.mdia.minf":
			inner, err := children(payload)
			if err != nil {
				return nil, err
			}
			if headers := count(inner, "tkhd"); path == "trak" && headers != 1 {
				return nil, fmt.Errorf("the track has %d tkhd boxes", headers)
			}
			var parts [][]byte
			for _, child := range inner {
				part, err := rebuild(path+"."+child.kind, child.payload)
				if err != nil {
					return nil, err
				}
				parts = append(parts, part)
				// The roll distance counts only together with an edit list.
				if child.kind == "tkhd" && t.roll != nil && count(inner, "edts") == 0 {
					parts = append(parts, box("edts", editList(edits)))
				}
			}
			return box(kind, parts...), nil
		}
		return box(kind, payload), nil
	}
	trak, err := find(boxes, "trak")
	if err != nil {
		return nil, err
	}
	return rebuild("trak", trak)
}

func (t *track) sampleTables(payload []byte, mediaOffset int64, wide bool) ([]byte, error) {
	boxes, err := children(payload)
	if err != nil {
		return nil, err
	}
	description, err := find(boxes, "stsd")
	if err != nil {
		return nil, err
	}
	var durations, compositions, syncs []uint32
	sizes := make([]uint32, 0, len(t.samples)+1)
	sizes = append(sizes, uint32(len(t.samples)))
	allSync, reordered := true, false
	version := byte(0)
	run := func(rows []uint32, value uint32) []uint32 {
		if n := len(rows); n > 0 && rows[n-1] == value {
			rows[n-2]++
			return rows
		}
		return append(rows, 1, value)
	}
	for i, s := range t.samples {
		durations = run(durations, s.duration)
		compositions = run(compositions, uint32(s.composition))
		sizes = append(sizes, s.size)
		if s.sync {
			syncs = append(syncs, uint32(i+1))
		} else {
			allSync = false
		}
		if s.composition != 0 {
			reordered = true
		}
		if s.composition < 0 {
			version = 1
		}
	}
	parts := [][]byte{box("stsd", description), table("stts", 0, len(durations)/2, durations)}
	if reordered {
		parts = append(parts, table("ctts", version, len(compositions)/2, compositions))
	}
	if !allSync {
		parts = append(parts, table("stss", 0, len(syncs), syncs))
	}

	var groups, offsets []uint32
	for i, c := range t.chunks {
		if n := len(groups); n == 0 || groups[n-2] != uint32(c.samples) || groups[n-1] != c.description {
			groups = append(groups, uint32(i+1), uint32(c.samples), c.description)
		}
		offset := uint64(c.output + mediaOffset)
		if wide {
			offsets = append(offsets, uint32(offset>>32))
		}
		offsets = append(offsets, uint32(offset))
	}
	kind := "stco"
	if wide {
		kind = "co64"
	}
	parts = append(parts,
		table("stsc", 0, len(groups)/3, groups),
		table("stsz", 0, 0, sizes), // the first value is the sample count
		table(kind, 0, len(t.chunks), offsets))
	if t.roll != nil {
		one := []byte{0, 0, 0, 1}
		samples := binary.BigEndian.AppendUint32(nil, uint32(len(t.samples)))
		parts = append(parts,
			box("sgpd", []byte{1, 0, 0, 0}, []byte("roll"), []byte{0, 0, 0, 2}, one, t.roll),
			box("sbgp", []byte{0, 0, 0, 0}, []byte("roll"), one, samples, one))
	}
	return box("stbl", parts...), nil
}
