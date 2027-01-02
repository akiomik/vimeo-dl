package mp4

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mux(t testing.TB, video, audio []byte) ([]byte, error) {
	t.Helper()
	var output bytes.Buffer
	err := Mux(t.Context(), &output, bytes.NewReader(video), bytes.NewReader(audio), int64(len(video)), int64(len(audio)))
	return output.Bytes(), err
}

// playedSample is a sample as a player sees it, read back from the index.
type playedSample struct {
	presentation, decode int64
	duration             uint32
	sync                 bool
	data                 []byte
}

type playedTrack struct {
	id             uint32
	edits          []edit
	movieDuration  uint64 // in the movie timescale
	mediaDuration  uint64
	samples        []playedSample
	rollSamples    uint32
	sampleChunks   int
	wideOffsets    bool
	mediaTimescale uint32
}

func must[T any](t testing.TB) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// readPlayed reads a regular MP4 file without using the code that wrote it.
func readPlayed(t testing.TB, file []byte) []playedTrack {
	t.Helper()
	get := must[[]byte](t)
	top := must[[]boxData](t)(topLevel(file))
	if kinds := fmt.Sprint(top[0].kind, top[1].kind, top[2].kind, len(top)); kinds != "ftypmoovmdat3" {
		t.Fatalf("top-level boxes = %s", kinds)
	}
	var tracks []playedTrack
	for _, trak := range must[[]boxData](t)(children(top[1].payload)) {
		if trak.kind != "trak" {
			continue
		}
		boxes := must[[]boxData](t)(children(trak.payload))
		tkhd, mdhd := get(find(boxes, "tkhd")), get(find(boxes, "mdia", "mdhd"))
		track := playedTrack{
			id: binary.BigEndian.Uint32(tkhd[20:]), movieDuration: binary.BigEndian.Uint64(tkhd[28:]),
			mediaTimescale: binary.BigEndian.Uint32(mdhd[20:]), mediaDuration: binary.BigEndian.Uint64(mdhd[24:]),
		}
		var start int64
		if elst, err := find(boxes, "edts", "elst"); err == nil {
			r := reader{data: elst[8:]}
			for len(r.data) > 0 {
				track.edits = append(track.edits, edit{r.u64(), int64(r.u64()), r.u32()})
			}
			start = track.edits[len(track.edits)-1].start
		}
		tables := must[[]boxData](t)(children(get(find(boxes, "mdia", "minf", "stbl"))))
		rows := func(kind string, skip int) []uint32 {
			payload, err := find(tables, kind)
			if err != nil {
				return nil
			}
			var values []uint32
			for r := (reader{data: payload[skip:]}); len(r.data) > 0; {
				values = append(values, r.u32())
			}
			return values
		}
		expand := func(rows []uint32) (values []uint32) {
			for i := 0; i < len(rows); i += 2 {
				for range rows[i] {
					values = append(values, rows[i+1])
				}
			}
			return values
		}
		durations, compositions, sizes := expand(rows("stts", 8)), expand(rows("ctts", 8)), rows("stsz", 12)
		sync := map[uint32]bool{}
		syncs := rows("stss", 8)
		for _, number := range syncs {
			sync[number] = true
		}
		offsets := rows("stco", 8)
		if wide := rows("co64", 8); wide != nil {
			track.wideOffsets = true
			for i := 1; i < len(wide); i += 2 {
				offsets = append(offsets, wide[i])
			}
		}
		if groups := rows("sbgp", 12); groups != nil {
			track.rollSamples = groups[0]
		}
		track.sampleChunks = len(offsets)
		groups := rows("stsc", 8)
		next, decode := 0, int64(0)
		for chunk, offset := range offsets {
			for len(groups) > 3 && groups[3] == uint32(chunk+1) {
				groups = groups[3:]
			}
			for range groups[1] {
				s := playedSample{decode: decode - start, duration: durations[next], sync: syncs == nil || sync[uint32(next+1)]}
				s.presentation = s.decode
				if compositions != nil {
					s.presentation += int64(int32(compositions[next]))
				}
				s.data = file[offset : offset+sizes[next]]
				offset += sizes[next]
				decode += int64(durations[next])
				track.samples = append(track.samples, s)
				next++
			}
		}
		if next != len(sizes) || next != len(durations) || uint64(decode) != track.mediaDuration {
			t.Fatalf("the tables disagree: %d samples in chunks, %d sizes, %d durations, %d of %d ticks", next, len(sizes), len(durations), decode, track.mediaDuration)
		}
		tracks = append(tracks, track)
	}
	return tracks
}

// topLevel is children for boxes that can have a 64-bit size.
func topLevel(data []byte) ([]boxData, error) {
	var boxes []boxData
	for offset := int64(0); offset < int64(len(data)); {
		kind, header, length, err := readHeader(bytes.NewReader(data), offset, int64(len(data)))
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, boxData{kind, data[offset+header : offset+length]})
		offset += length
	}
	return boxes, nil
}

func TestMuxMatchesFFmpeg(t *testing.T) {
	file, err := mux(t, readFixture(t, "video.mp4"), readFixture(t, "audio.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	tracks := readPlayed(t, file)
	if len(tracks) != 2 {
		t.Fatalf("file has %d tracks", len(tracks))
	}
	for i, name := range []string{"video", "audio"} {
		var got strings.Builder
		for _, s := range tracks[i].samples {
			flag := "_"
			if s.sync {
				flag = "K"
			}
			fmt.Fprintf(&got, "%d,%d,%d,%s,%x\n", s.presentation, s.decode, len(s.data), flag, md5.Sum(s.data))
		}
		if want := string(readFixture(t, name+".csv")); got.String() != want {
			t.Errorf("%s samples differ from FFmpeg:\n%s\nwant:\n%s", name, got.String(), want)
		}
		if tracks[i].id != uint32(i+1) || tracks[i].sampleChunks < 2 {
			t.Errorf("%s has ID %d and %d chunks", name, tracks[i].id, tracks[i].sampleChunks)
		}
	}
	// Both tracks play for 1.2 s, without the priming samples of AAC.
	for i, want := range []uint64{57658, 57600} {
		if got := tracks[i].movieDuration; got != want {
			t.Errorf("track %d plays for %d/48000 s, want %d", i+1, got, want)
		}
	}
	// FFmpeg writes the same roll distance for AAC.
	if got := tracks[1].rollSamples; got != uint32(len(tracks[1].samples)) {
		t.Errorf("roll covers %d of %d audio samples", got, len(tracks[1].samples))
	}
}

// Vimeo counts the video in frames, also in its movie header.
func TestMuxPlaysAudioToItsEnd(t *testing.T) {
	video := simple()
	video.scale = 24
	audio := fragmented{fragments: []fragment{{durations: []uint32{21, 21, 21}}}}
	for name, edits := range map[string][]byte{
		"no edit list": nil, "open end": edts(0, 2, normal), "late start": edts(5, 0xffffffff, normal, 0, 2, normal),
	} {
		audio.edits = edits
		file, err := mux(t, video.bytes(), audio.bytes())
		if err != nil {
			t.Fatal(err)
		}
		want, start := uint64(63), int64(0)
		if edits != nil {
			want, start = 61, 2
		}
		tracks := readPlayed(t, file)
		played := tracks[1].edits
		if played == nil {
			played = []edit{{duration: tracks[1].movieDuration}}
		}
		if last := played[len(played)-1]; last.duration != want || last.start != start {
			t.Errorf("%s: audio plays %d ms from %d, want %d from %d", name, last.duration, last.start, want, start)
		}
	}
}

func TestMuxMarksAACPriming(t *testing.T) {
	audio := simple()
	for entry, want := range map[string]uint32{"mp4a": 3, "Opus": 0} {
		audio.entry = entry
		file, err := mux(t, audio.bytes(), audio.bytes())
		if err != nil {
			t.Fatal(err)
		}
		tracks := readPlayed(t, file)
		if tracks[0].rollSamples != 0 || tracks[1].rollSamples != want {
			t.Errorf("%s: roll covers %d video and %d audio samples, want 0 and %d", entry, tracks[0].rollSamples, tracks[1].rollSamples, want)
		}
		if got := fmt.Sprint(tracks[1].edits); want > 0 && got != "[{30 0 65536}]" {
			t.Errorf("%s: edits = %s, want the whole track", entry, got)
		}
	}
}

// fragmented describes a synthetic track. Every sample is 4 bytes.
type fragmented struct {
	traks     int
	scale     uint32 // movie timescale; the track always has testTimescale
	entry     string // kind of the sample entry
	edits     []byte // edts box
	tables    []byte // extra boxes in stbl
	fragments []fragment
}

type fragment struct {
	start        uint64
	durations    []uint32
	compositions []uint32
	baseOffset   bool   // absolute data offset in tfhd
	trafs        int    // number of traf boxes
	extra        []byte // extra boxes in traf
	shift        int32  // error in the data offset
}

func words(values ...uint32) []byte {
	var data []byte
	for _, value := range values {
		data = binary.BigEndian.AppendUint32(data, value)
	}
	return data
}

const testTimescale = 1000

func (f fragmented) bytes() []byte {
	matrix := make([]byte, 36)
	entry := f.entry
	if entry == "" {
		entry = "test"
	}
	tables := box("stbl", box("stsd", words(0, 1), box(entry, []byte("description"))), f.tables)
	trak := box("trak",
		box("tkhd", words(3, 0, 0, 9, 0, 0), make([]byte, 16), matrix, words(0, 0)),
		f.edits,
		box("mdia", box("mdhd", words(0, 0, 0, testTimescale, 0, 0)), box("minf", tables)))
	data := box("ftyp", []byte("isom\x00\x00\x00\x00"))
	data = append(data, box("moov",
		box("mvhd", words(0, 0, 0, cmp.Or(f.scale, testTimescale), 0), make([]byte, 76), words(2)),
		bytes.Repeat(trak, max(f.traks, 1)),
		box("mvex", box("trex", words(0, 9, 1, 0, 4, 0))))...)
	number := byte(0)
	for _, part := range f.fragments {
		moof := func(moofSize int) []byte {
			flags, base := uint32(0x20000), []byte(nil)
			dataOffset := uint32(moofSize + 8 + int(part.shift))
			if part.baseOffset {
				flags, base = 1, binary.BigEndian.AppendUint64(nil, uint64(len(data)+moofSize+8))
				dataOffset = uint32(part.shift)
			}
			run := words(0x101, uint32(len(part.durations)), dataOffset)
			if part.compositions != nil {
				binary.BigEndian.PutUint32(run, 1<<24|0x901)
			}
			for i, duration := range part.durations {
				run = append(run, words(duration)...)
				if part.compositions != nil {
					run = append(run, words(part.compositions[i])...)
				}
			}
			traf := box("traf", box("tfhd", words(flags, 9), base),
				box("tfdt", words(1<<24), binary.BigEndian.AppendUint64(nil, part.start)), box("trun", run), part.extra)
			return box("moof", bytes.Repeat(traf, max(part.trafs, 1)))
		}
		header := moof(len(moof(0)))
		var media []byte
		for range part.durations {
			media = append(media, 'S', number, number, number)
			number++
		}
		data = append(append(data, header...), box("mdat", media)...)
	}
	return data
}

func simple() fragmented {
	return fragmented{fragments: []fragment{{durations: []uint32{10, 10}}, {start: 20, durations: []uint32{10}}}}
}

func edts(rows ...uint32) []byte {
	return box("edts", box("elst", words(append([]uint32{0, uint32(len(rows) / 3)}, rows...)...)))
}

const normal = 1 << 16 // playback rate

func TestMuxConvertsEditsToTheSharedTimescale(t *testing.T) {
	// The audio file counts edits in units of 2 ms, the combined one in 1 ms.
	audio := fragmented{scale: 500, edits: edts(20, 0xffffffff, normal, 5, 0, normal), fragments: simple().fragments}
	file, err := mux(t, simple().bytes(), audio.bytes())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(readPlayed(t, file)[1].edits), "[{40 -1 65536} {10 0 65536}]"; got != want {
		t.Errorf("edits = %s, want %s", got, want)
	}
}

func TestMuxKeepsTiming(t *testing.T) {
	for name, tc := range map[string]struct {
		input fragmented
		want  string // decode time+composition of every sample, then the edits
	}{
		"plain": {simple(), "0+0 10+0 20+0 | 30"},
		"rounded durations": {fragmented{fragments: []fragment{
			{durations: []uint32{10, 11}}, {start: 20, durations: []uint32{9}}, {start: 30, durations: []uint32{10}},
		}}, "0+0 10+0 20+0 30+0 | 40"},
		"gap":             {fragmented{fragments: []fragment{{durations: []uint32{10}}, {start: 50, durations: []uint32{10}}}}, "0+0 50+0 | 60"},
		"absolute offset": {fragmented{fragments: []fragment{{durations: []uint32{10}, baseOffset: true}, {start: 10, durations: []uint32{10}, baseOffset: true}}}, "0+0 10+0 | 20"},
		"cut start": {fragmented{edits: edts(0, 5, normal), fragments: simple().fragments},
			"-5+0 5+0 15+0 | 25 from 5"},
		"cut end": {fragmented{edits: edts(10, 0, normal), fragments: simple().fragments},
			"0+0 10+0 20+0 | 10 from 0"},
		"late start": {fragmented{edits: edts(40, 0xffffffff, normal, 0, 0, normal), fragments: simple().fragments},
			"0+0 10+0 20+0 | 40 from -1, 30 from 0"},
		"reordered": {fragmented{edits: edts(0, 10, normal), fragments: []fragment{{durations: []uint32{10, 10, 10}, compositions: []uint32{10, 20, 0}}}},
			"-10+10 0+20 10+0 | 30 from 10"},
		"negative composition": {fragmented{fragments: []fragment{{durations: []uint32{10, 10, 10}, compositions: []uint32{0, 10, 0xfffffff6}}}},
			"0+0 10+10 20+-10 | 30"},
	} {
		t.Run(name, func(t *testing.T) {
			file, err := mux(t, tc.input.bytes(), simple().bytes())
			if err != nil {
				t.Fatal(err)
			}
			track := readPlayed(t, file)[0]
			var got []string
			for i, s := range track.samples {
				got = append(got, fmt.Sprintf("%d+%d", s.decode, s.presentation-s.decode))
				if want := []byte{'S', byte(i), byte(i), byte(i)}; !bytes.Equal(s.data, want) {
					t.Errorf("sample %d = %q, want %q", i, s.data, want)
				}
			}
			var edits []string
			for _, e := range track.edits {
				edits = append(edits, fmt.Sprintf("%d from %d", e.duration, e.start))
			}
			if edits == nil {
				edits = []string{fmt.Sprint(track.movieDuration)}
			}
			if summary := strings.Join(got, " ") + " | " + strings.Join(edits, ", "); summary != tc.want {
				t.Errorf("track = %s\nwant    %s", summary, tc.want)
			}
		})
	}
}

func TestMuxInterleavesTracksByTime(t *testing.T) {
	file, err := mux(t, simple().bytes(), simple().bytes())
	if err != nil {
		t.Fatal(err)
	}
	media := must[[]boxData](t)(topLevel(file))[2].payload
	if want := "S\x00\x00\x00S\x01\x01\x01" + "S\x00\x00\x00S\x01\x01\x01" + "S\x02\x02\x02" + "S\x02\x02\x02"; string(media) != want {
		t.Fatalf("media = %q, want %q", media, want)
	}
}

func TestMuxKeepsAudioRoll(t *testing.T) {
	roll := box("sgpd", words(1<<24), []byte("roll"), words(2, 1), []byte{0xff, 0xff})
	inTables, inFragment := simple(), simple()
	inTables.tables = roll
	inFragment.fragments[0].extra = roll
	for name, input := range map[string]fragmented{"stbl": inTables, "traf": inFragment} {
		file, err := mux(t, input.bytes(), input.bytes())
		if err != nil {
			t.Fatal(err)
		}
		tracks := readPlayed(t, file)
		if tracks[0].rollSamples != 0 || tracks[1].rollSamples != 3 {
			t.Errorf("%s: roll covers %d video and %d audio samples, want 0 and 3", name, tracks[0].rollSamples, tracks[1].rollSamples)
		}
	}
}

func TestMuxRejectsWhatItCannotKeep(t *testing.T) {
	change := func(edit func(*fragmented)) []byte {
		f := simple()
		edit(&f)
		return f.bytes()
	}
	plain := simple().bytes()
	for name, tc := range map[string]struct {
		input []byte
		want  string
	}{
		"encrypted":          {change(func(f *fragmented) { f.entry = "encv" }), "encrypted"},
		"two tracks":         {change(func(f *fragmented) { f.traks = 2 }), "2 tracks"},
		"two track runs":     {change(func(f *fragmented) { f.fragments[1].trafs = 2 }), "2 tracks"},
		"overlap":            {change(func(f *fragmented) { f.fragments[1].start = 10 }), "overlap"},
		"late first sample":  {change(func(f *fragmented) { f.fragments[0].start = 5 }), "start at zero"},
		"outside the file":   {change(func(f *fragmented) { f.fragments[1].shift = 1 }), "outside the file"},
		"before the file":    {change(func(f *fragmented) { f.fragments[0].shift = -10000 }), "invalid trun"},
		"no samples":         {change(func(f *fragmented) { f.fragments = nil }), "no samples"},
		"no track header":    {bytes.Replace(plain, []byte("tkhd"), []byte("free"), 1), "0 tkhd boxes"},
		"no header":          {plain[bytes.Index(plain, []byte("moof"))-4:], "before moov"},
		"cut":                {plain[:len(plain)-1], "outside the file"},
		"empty":              {nil, "no samples"},
		"not MP4":            {[]byte("<html><body>not a video</body></html>"), "invalid size"},
		"edit without media": {change(func(f *fragmented) { f.edits = box("edts", box("elst", words(0, 1, 10, 0xffffffff, 1))) }), "invalid elst"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, inputs := range [][2][]byte{{tc.input, plain}, {plain, tc.input}} {
				if _, err := mux(t, inputs[0], inputs[1]); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want %q", err, tc.want)
				}
			}
		})
	}
}

func TestMuxBoundsTheNumberOfSamples(t *testing.T) {
	// Without fields per sample, a few bytes can claim four billion of them.
	input := simple().bytes()
	run := bytes.Index(input, []byte("trun")) + 4
	binary.BigEndian.PutUint32(input[run:], 1)
	binary.BigEndian.PutUint32(input[run+4:], 0xffffffff)
	if _, err := mux(t, input, simple().bytes()); err == nil || !strings.Contains(err.Error(), "too many samples") {
		t.Fatalf("error = %v, want too many samples", err)
	}
}

// largeTrack repeats the last media bytes, so that a file above 4 GB needs no
// memory.
type largeTrack struct {
	head []byte
	size int64
}

func (l largeTrack) ReadAt(data []byte, offset int64) (int, error) {
	n := 0
	if offset < int64(len(l.head)) {
		n = copy(data, l.head[offset:])
	}
	clear(data[n:])
	if offset+int64(len(data)) > l.size {
		return int(l.size - offset), io.EOF
	}
	return len(data), nil
}

// headWriter keeps the start of the output.
type headWriter struct {
	head []byte
	size int64
}

func (w *headWriter) Write(data []byte) (int, error) {
	if room := 1<<16 - len(w.head); room > 0 {
		w.head = append(w.head, data[:min(room, len(data))]...)
	}
	w.size += int64(len(data))
	return len(data), nil
}

func TestMuxWritesWideOffsets(t *testing.T) {
	if testing.Short() {
		t.Skip("copies 4 GB in memory")
	}
	input := simple().bytes()
	// One sample of almost 4 GB in an mdat box that runs to the end.
	mdat := bytes.LastIndex(input, []byte("mdat")) - 4
	moof := bytes.LastIndex(input[:mdat], []byte("moof")) - 4
	const sampleSize = 0xfffffff0
	run := box("trun", words(0x301, 1, uint32(mdat-moof+12), 10, sampleSize))
	traf := box("traf", box("tfhd", words(0x20000, 9)), box("tfdt", words(0, 20)), run)
	head := append(append([]byte(nil), input[:moof]...), box("moof", traf)...)
	head = append(head, words(0)...)
	head = append(head, "mdat"...)
	size := int64(len(head)) + sampleSize + 64
	var output headWriter
	err := Mux(t.Context(), &output, largeTrack{head, size}, bytes.NewReader(input), size, int64(len(input)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.head, []byte("co64")) || bytes.Contains(output.head, []byte("stco")) {
		t.Fatal("offsets above 4 GB need co64")
	}
	if output.size < sampleSize {
		t.Fatalf("output has %d bytes", output.size)
	}
}

func TestMuxStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	input := simple().bytes()
	err := Mux(ctx, io.Discard, bytes.NewReader(input), bytes.NewReader(input), int64(len(input)), int64(len(input)))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
}

func FuzzMux(f *testing.F) {
	for _, name := range []string{"video.mp4", "audio.mp4", "vimeo-video.mp4", "vimeo-audio.mp4"} {
		f.Add(readFixture(f, name))
	}
	f.Add(simple().bytes())
	plain := simple().bytes()
	// A few bytes can claim the largest number of samples, and such inputs would
	// take up all of the time.
	defer func(limit int) { maxSamples = limit }(maxSamples)
	maxSamples = 1 << 12
	f.Fuzz(func(t *testing.T, input []byte) {
		file, err := mux(t, input, plain)
		if err != nil {
			return
		}
		// Whatever is accepted has an index that matches the media data.
		if tracks := readPlayed(t, file); len(tracks) != 2 {
			t.Fatalf("file has %d tracks", len(tracks))
		}
	})
}
