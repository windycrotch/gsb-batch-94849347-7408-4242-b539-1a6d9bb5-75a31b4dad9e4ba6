package wav_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/qiniu/audio"
	"github.com/qiniu/audio/wav"
)

// -------------------------------------------------------------------------------------
// Test helpers: build a self-contained WAV file in memory. No real audio file or
// sound card is needed.

type wavOptions struct {
	frames     int
	sampleRate int
	channels   int
	bits       int
	extraChunk []byte // an unknown chunk placed before the data chunk
	tail       []byte // bytes appended after the data chunk
}

func pcmSample(frame, channel, bits int) []byte {
	// A deterministic, easily recognizable pattern.
	var v int64
	if channel == 0 {
		v = int64(frame*7+3) - 0x4000
	} else {
		v = -(int64(frame*5 + 11)) + 0x2000
	}
	if bits == 8 {
		return []byte{byte(v + 0x80)}
	}
	b := make([]byte, 2)
	binary.LittleEndian.PutUint16(b, uint16(int16(v)))
	return b
}

func makeWAV(o wavOptions) []byte {
	if o.channels == 0 {
		o.channels = 2
	}
	if o.sampleRate == 0 {
		o.sampleRate = 44100
	}
	if o.bits == 0 {
		o.bits = 16
	}
	blockAlign := o.channels * o.bits / 8
	var data []byte
	for f := 0; f < o.frames; f++ {
		for c := 0; c < o.channels; c++ {
			data = append(data, pcmSample(f, c, o.bits)...)
		}
	}

	var body bytes.Buffer
	body.WriteString("WAVE")

	// fmt chunk
	var fmt_ [16]byte
	binary.LittleEndian.PutUint16(fmt_[0:], 1) // PCM
	binary.LittleEndian.PutUint16(fmt_[2:], uint16(o.channels))
	binary.LittleEndian.PutUint32(fmt_[4:], uint32(o.sampleRate))
	binary.LittleEndian.PutUint32(fmt_[8:], uint32(o.sampleRate*blockAlign))
	binary.LittleEndian.PutUint16(fmt_[12:], uint16(blockAlign))
	binary.LittleEndian.PutUint16(fmt_[14:], uint16(o.bits))
	writeChunk(&body, "fmt ", fmt_[:])

	if o.extraChunk != nil {
		writeChunk(&body, "LIST", o.extraChunk)
	}

	writeChunk(&body, "data", data)
	body.Write(o.tail)

	var out bytes.Buffer
	out.WriteString("RIFF")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(body.Len()))
	out.Write(sz[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func writeChunk(w *bytes.Buffer, id string, payload []byte) {
	w.WriteString(id)
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(payload)))
	w.Write(sz[:])
	w.Write(payload)
}

func decodeWAV(t *testing.T, raw []byte) audio.Decoded {
	t.Helper()
	d, format, err := audio.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if format != "wav" {
		t.Fatalf("format = %q, want wav", format)
	}
	return d
}

// rawPCM returns the PCM payload that makeWAV embeds for the data chunk.
func rawPCM(o wavOptions) []byte {
	if o.channels == 0 {
		o.channels = 2
	}
	if o.bits == 0 {
		o.bits = 16
	}
	var data []byte
	for f := 0; f < o.frames; f++ {
		for c := 0; c < o.channels; c++ {
			data = append(data, pcmSample(f, c, o.bits)...)
		}
	}
	return data
}

func readFull(t *testing.T, d audio.Decoded, n int) ([]byte, error) {
	t.Helper()
	b := make([]byte, n)
	m, err := io.ReadFull(d, b)
	return b[:m], err
}

func baseline(t *testing.T, raw []byte) []byte {
	t.Helper()
	d := decodeWAV(t, raw)
	all, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	return all
}

// -------------------------------------------------------------------------------------

func TestSequentialRead(t *testing.T) {
	o := wavOptions{frames: 1000, bits: 16}
	raw := makeWAV(o)
	want := rawPCM(o)

	got := baseline(t, raw)
	if !bytes.Equal(got, want) {
		t.Fatalf("sequential read mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestSequentialRead8BitMono(t *testing.T) {
	o := wavOptions{frames: 777, channels: 1, bits: 8}
	raw := makeWAV(o)
	want := rawPCM(o)

	got := baseline(t, raw)
	if !bytes.Equal(got, want) {
		t.Fatalf("sequential read mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestSeekMiddleThenRead(t *testing.T) {
	o := wavOptions{frames: 3000, bits: 16}
	raw := makeWAV(o)
	want := baseline(t, raw)

	l := int64(len(want))
	for _, off := range []int64{0, 4, 100, 512, 4096, l / 3, l - 64, l} {
		d := decodeWAV(t, raw)
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		if pos != off {
			t.Fatalf("seek %d -> %d", off, pos)
		}
		got, err := readFull(t, d, 64)
		if off == int64(len(want)) {
			if err != io.EOF || len(got) != 0 {
				t.Fatalf("read at end: n=%d err=%v, want EOF", len(got), err)
			}
			continue
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		end := off + int64(len(got))
		if !bytes.Equal(got, want[off:end]) {
			t.Fatalf("read at %d mismatch", off)
		}
	}
}

func TestSeekEndThenReadEOF(t *testing.T) {
	o := wavOptions{frames: 500, bits: 16}
	raw := makeWAV(o)
	want := baseline(t, raw)

	d := decodeWAV(t, raw)
	pos, err := d.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatalf("seek end: %v", err)
	}
	if pos != int64(len(want)) {
		t.Fatalf("seek end -> %d, want %d", pos, len(want))
	}
	got, err := readFull(t, d, 32)
	if err != io.EOF || len(got) != 0 {
		t.Fatalf("read after seek end: n=%d err=%v, want EOF", len(got), err)
	}

	// Seek relative to the end and read the last bytes.
	d = decodeWAV(t, raw)
	pos, err = d.Seek(-16, io.SeekEnd)
	if err != nil {
		t.Fatalf("seek end-16: %v", err)
	}
	if pos != int64(len(want))-16 {
		t.Fatalf("seek end-16 -> %d", pos)
	}
	got, err = readFull(t, d, 16)
	if err != nil && err != io.ErrUnexpectedEOF {
		t.Fatalf("read tail: %v", err)
	}
	if !bytes.Equal(got, want[pos:]) {
		t.Fatalf("tail read mismatch")
	}
}

func TestSeekBeyondEndThenReadEOF(t *testing.T) {
	// The tail bytes must never be exposed: seeking past the data chunk gives
	// EOF, not the trailing chunk contents.
	o := wavOptions{frames: 400, bits: 16, tail: []byte("TRAILINGDATA-THAT-MUST-NOT-BE-READ")}
	raw := makeWAV(o)
	want := baseline(t, raw)

	for _, off := range []int64{int64(len(want)) + 1, int64(len(want)) + 64, int64(len(want)) + 1000} {
		d := decodeWAV(t, raw)
		if _, err := d.Seek(off, io.SeekStart); err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		got, err := readFull(t, d, 64)
		if err != io.EOF || len(got) != 0 {
			t.Fatalf("seek %d then read: n=%d err=%v, want EOF", off, len(got), err)
		}
	}
}

func TestSeekBackwardThenRead(t *testing.T) {
	o := wavOptions{frames: 2000, bits: 16}
	raw := makeWAV(o)
	want := baseline(t, raw)

	d := decodeWAV(t, raw)
	if _, err := io.ReadFull(d, make([]byte, 5000)); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	for _, off := range []int64{0, 100, 4096, 2} {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		got, err := readFull(t, d, 100)
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(got, want[pos:pos+int64(len(got))]) {
			t.Fatalf("read at %d after backward seek mismatch", off)
		}
	}
}

func TestSeekCurrent(t *testing.T) {
	o := wavOptions{frames: 1000, bits: 16}
	raw := makeWAV(o)
	want := baseline(t, raw)

	d := decodeWAV(t, raw)
	if _, err := io.ReadFull(d, make([]byte, 1000)); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	cur, err := d.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatalf("seek current: %v", err)
	}
	if cur != 1000 {
		t.Fatalf("current position = %d, want 1000", cur)
	}
	pos, err := d.Seek(234, io.SeekCurrent)
	if err != nil {
		t.Fatalf("seek current +234: %v", err)
	}
	if pos != 1234 {
		t.Fatalf("position = %d, want 1234", pos)
	}
	got, err := readFull(t, d, 64)
	if err != nil && err != io.ErrUnexpectedEOF {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, want[pos:pos+int64(len(got))]) {
		t.Fatalf("read after seek current mismatch")
	}
}

func TestSeekWithExtraChunk(t *testing.T) {
	// An unknown chunk before the data chunk shifts the data offset; Seek must
	// account for it.
	o := wavOptions{frames: 1500, bits: 16, extraChunk: bytes.Repeat([]byte{0xAB}, 36)}
	raw := makeWAV(o)
	want := baseline(t, raw)

	l := int64(len(want))
	for _, off := range []int64{0, 7, 1024, l / 2, l - 8} {
		d := decodeWAV(t, raw)
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		if pos != off {
			t.Fatalf("seek %d -> %d", off, pos)
		}
		got, err := readFull(t, d, 128)
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(got, want[off:off+int64(len(got))]) {
			t.Fatalf("read at %d with extra chunk mismatch", off)
		}
	}
}

func TestInterleavedSeekAndChunkedRead(t *testing.T) {
	o := wavOptions{frames: 4000, bits: 16, tail: []byte("tail")}
	raw := makeWAV(o)
	want := baseline(t, raw)

	d := decodeWAV(t, raw)
	l := int64(len(want))
	offsets := []int64{0, l / 2, l / 4, 2, l - 10, 100, l - 1, l / 3, 0}
	chunk := 37
	for _, off := range offsets {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		for {
			if pos >= int64(len(want)) {
				got, err := readFull(t, d, chunk)
				if err != io.EOF || len(got) != 0 {
					t.Fatalf("read at end: n=%d err=%v", len(got), err)
				}
				break
			}
			got, err := readFull(t, d, chunk)
			if len(got) == 0 {
				if err == io.EOF {
					break
				}
				t.Fatalf("zero read: %v", err)
			}
			if !bytes.Equal(got, want[pos:pos+int64(len(got))]) {
				t.Fatalf("read at %d mismatch", pos)
			}
			pos += int64(len(got))
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					break
				}
				t.Fatalf("read: %v", err)
			}
		}
	}
}

// TestDecodeDirectly exercises wav.Decode (not via audio.Decode) so both entry
// points are covered.
func TestDecodeDirectly(t *testing.T) {
	o := wavOptions{frames: 600, bits: 16}
	raw := makeWAV(o)
	want := rawPCM(o)

	d, err := wav.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	all, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if !bytes.Equal(all, want) {
		t.Fatalf("direct decode mismatch")
	}
}
