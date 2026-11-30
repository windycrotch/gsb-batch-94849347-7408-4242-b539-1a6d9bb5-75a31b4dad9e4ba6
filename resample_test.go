package audio_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/qiniu/audio"
	"github.com/qiniu/audio/convert"
	_ "github.com/qiniu/audio/wav"
)

// -------------------------------------------------------------------------------------
// An end-to-end test of the decode -> resample chain using a self-made WAV
// stream. No real audio file or sound card is involved.

func makeStereoWAV(frames int) []byte {
	var data bytes.Buffer
	for f := 0; f < frames; f++ {
		// L
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], uint16(int16((f*131+17)&0x7FFF)))
		data.Write(b[:])
		// R
		binary.LittleEndian.PutUint16(b[:], uint16(int16((f*67+5)&0x7FFF)))
		data.Write(b[:])
	}

	var body bytes.Buffer
	body.WriteString("WAVE")

	var fmtChunk [16]byte
	binary.LittleEndian.PutUint16(fmtChunk[0:], 1) // PCM
	binary.LittleEndian.PutUint16(fmtChunk[2:], 2) // stereo
	binary.LittleEndian.PutUint32(fmtChunk[4:], 44100)
	binary.LittleEndian.PutUint32(fmtChunk[8:], 44100*4)
	binary.LittleEndian.PutUint16(fmtChunk[12:], 4)
	binary.LittleEndian.PutUint16(fmtChunk[14:], 16)
	body.WriteString("fmt ")
	writeU32(&body, uint32(len(fmtChunk)))
	body.Write(fmtChunk[:])

	body.WriteString("data")
	writeU32(&body, uint32(data.Len()))
	body.Write(data.Bytes())

	var out bytes.Buffer
	out.WriteString("RIFF")
	writeU32(&out, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func writeU32(w *bytes.Buffer, v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	w.Write(b[:])
}

func decodeAndResample(t *testing.T, raw []byte, to int) audio.Decoded {
	t.Helper()
	d, format, err := audio.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if format != "wav" {
		t.Fatalf("format = %q", format)
	}
	return convert.Resample(d, to)
}

// TestResampleChainSeekConsistency drives the whole wav+resample chain. The
// output of Seek followed by Read must equal the bytes sequentially read up to
// that position, including after jumping back and forth across several
// resampler cache blocks.
func TestResampleChainSeekConsistency(t *testing.T) {
	// 100000 stereo frames = 400000 source bytes = ~24 resampler cache blocks.
	raw := makeStereoWAV(100000)

	ref := decodeAndResample(t, raw, 22050)
	want, err := io.ReadAll(ref)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if len(want) == 0 {
		t.Fatal("no output")
	}
	length := int64(len(want))

	readAt := func(d audio.Decoded, off int64, n int) []byte {
		t.Helper()
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		if pos != off && off <= length {
			t.Fatalf("seek %d -> %d", off, pos)
		}
		buf := make([]byte, n)
		m, err := d.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		buf = buf[:m]
		if off+int64(m) > length {
			t.Fatalf("read past end at %d", off)
		}
		if !bytes.Equal(buf, want[off:off+int64(m)]) {
			t.Fatalf("read at %d mismatch", off)
		}
		return buf
	}

	// Each sub-test starts from a fresh chain so eviction history differs.
	for _, off := range []int64{
		0,
		4,
		4096*4 - 8, // just before a cache block boundary
		4096 * 4,   // block boundary
		4096 * 4 * 6,
		length / 2,
		length / 3,
	} {
		d := decodeAndResample(t, raw, 22050)
		readAt(d, off, 64)
	}

	// Ping-pong across blocks, reusing a single chain so the LRU evicts and
	// reloads blocks.
	d := decodeAndResample(t, raw, 22050)
	for i, off := range []int64{
		0,
		length - 4,
		length / 2,
		length / 4,
		length * 3 / 4,
		length / 2,
		0,
		length - 8,
		length / 3,
		length * 2 / 3,
	} {
		buf := readAt(d, off, 48)
		if len(buf) == 0 && i != 0 {
			t.Fatalf("iteration %d: empty read", i)
		}
	}

	// Seek to the end then Read must yield EOF.
	if _, err := d.Seek(0, io.SeekEnd); err != nil {
		t.Fatalf("seek end: %v", err)
	}
	n, err := d.Read(make([]byte, 16))
	if n != 0 || err != io.EOF {
		t.Fatalf("read after seek end: n=%d err=%v", n, err)
	}
}

// TestResampleChainSeekToEnd verifies a Seek to the end followed by Read returns
// EOF for the wav decoder even when the seek goes past the data chunk.
func TestResampleChainSeekToEnd(t *testing.T) {
	raw := makeStereoWAV(5000)
	d, _, err := audio.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := d.Seek(0, io.SeekEnd); err != nil {
		t.Fatalf("seek end: %v", err)
	}
	n, err := d.Read(make([]byte, 32))
	if n != 0 || err != io.EOF {
		t.Fatalf("read after seek end: n=%d err=%v", n, err)
	}

	// Seeking beyond the end must also produce EOF rather than trailing bytes.
	if _, err := d.Seek(1000000, io.SeekStart); err != nil {
		t.Fatalf("seek past end: %v", err)
	}
	n, err = d.Read(make([]byte, 32))
	if n != 0 || err != io.EOF {
		t.Fatalf("read after past-end seek: n=%d err=%v", n, err)
	}
}
