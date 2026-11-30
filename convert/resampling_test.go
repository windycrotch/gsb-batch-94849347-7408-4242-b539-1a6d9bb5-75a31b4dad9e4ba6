package convert_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/qiniu/audio/convert"
)

// -------------------------------------------------------------------------------------
// A deterministic in-memory stereo16 source. It deliberately returns short reads
// and exposes its physical seek position so that the resampler's use of the
// source can be observed.

type memSource struct {
	data []byte
	pos  int64
	// maxRead, when > 0, caps the size of every single Read call.
	maxRead int
	seeks   int
}

func newMemSource(frames int) *memSource {
	data := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		l := int16((i*131 + 17) & 0x7FFF)
		r := int16((i*67 + 5) & 0x7FFF)
		binary.LittleEndian.PutUint16(data[4*i:], uint16(l))
		binary.LittleEndian.PutUint16(data[4*i+2:], uint16(r))
	}
	return &memSource{data: data}
}

func (m *memSource) Read(p []byte) (int, error) {
	if m.pos >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := len(p)
	if m.maxRead > 0 && n > m.maxRead {
		n = m.maxRead
	}
	if rem := int64(len(m.data)) - m.pos; int64(n) > rem {
		n = int(rem)
	}
	copied := copy(p[:n], m.data[m.pos:])
	m.pos += int64(copied)
	return copied, nil
}

func (m *memSource) Seek(offset int64, whence int) (int64, error) {
	m.seeks++
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += m.pos
	case io.SeekEnd:
		offset += int64(len(m.data))
	}
	if offset < 0 {
		offset = 0
	}
	m.pos = offset
	return offset, nil
}

// -------------------------------------------------------------------------------------

func readAllFrom(t *testing.T, r io.Reader) []byte {
	t.Helper()
	all, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	return all
}

func wantLen(b []byte) int64 { return int64(len(b)) }

func TestResampleSequentialMatchesBaseline(t *testing.T) {
	const frames = 20000
	src := newMemSource(frames)
	base := convert.NewResampling(src, int64(len(src.data)), 44100, 22050)
	// Read in small, unevenly-sized chunks: the output must not depend on read
	// sizes.
	var got []byte
	sizes := []int{4, 12, 6, 20, 8}
	for i := 0; ; i++ {
		buf := make([]byte, sizes[i%len(sizes)])
		n, err := base.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}

	src2 := newMemSource(frames)
	ref := convert.NewResampling(src2, int64(len(src2.data)), 44100, 22050)
	want := readAllFrom(t, ref)
	if !bytes.Equal(got, want) {
		t.Fatalf("odd-chunk sequential read differs from ReadAll (%d vs %d bytes)", len(got), len(want))
	}
}

func TestResampleSeekConsistency(t *testing.T) {
	const frames = 60000 // spans many 4096-frame source blocks
	const from, to = 48000, 24000

	src := newMemSource(frames)
	ref := convert.NewResampling(src, int64(len(src.data)), from, to)
	want := readAllFrom(t, ref)
	length := ref.Length()

	if length != int64(len(want)) {
		t.Fatalf("Length()=%d, actual output %d", length, len(want))
	}

	offsets := []int64{
		0,
		4,
		1001,
		4096 * 4, // block boundary
		4096*4 + 3,
		length / 2,
		length / 3,
		length - 64,
		length - 1,
		length,
	}
	for _, off := range offsets {
		for _, chunk := range []int{4, 13, 256, 4096} {
			src2 := newMemSource(frames)
			r := convert.NewResampling(src2, int64(len(src2.data)), from, to)
			pos, err := r.Seek(off, io.SeekStart)
			if err != nil {
				t.Fatalf("seek %d: %v", off, err)
			}
			if pos != off {
				t.Fatalf("seek %d -> %d", off, pos)
			}
			buf := make([]byte, chunk)
			n, err := r.Read(buf)
			if off == length {
				if n != 0 || err != io.EOF {
					t.Fatalf("seek end read: n=%d err=%v", n, err)
				}
				continue
			}
			if err != nil && err != io.EOF {
				t.Fatalf("read at %d (chunk %d): %v", off, chunk, err)
			}
			end := off + int64(n)
			if end > length {
				end = length
			}
			if !bytes.Equal(buf[:n], want[off:end]) {
				t.Fatalf("read at %d (chunk %d) mismatch", off, chunk)
			}
		}
	}
}

func TestResampleSeekBackwardThenRead(t *testing.T) {
	const frames = 50000
	const from, to = 32000, 16000

	src := newMemSource(frames)
	ref := convert.NewResampling(src, int64(len(src.data)), from, to)
	want := readAllFrom(t, ref)

	src2 := newMemSource(frames)
	r := convert.NewResampling(src2, int64(len(src2.data)), from, to)
	// Read deep into the stream first, evicting early blocks from the cache.
	if _, err := io.ReadFull(r, make([]byte, 4096*4*3)); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	// Then jump backwards across many blocks; the evicted blocks must be
	// re-read from the source and must still hold the right data.
	for _, off := range []int64{wantLen(want) / 10, 0, 4096, 4096 * 2, 4096 * 5} {
		pos, err := r.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		buf := make([]byte, 1000)
		n, err := r.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], want[pos:pos+int64(n)]) {
			t.Fatalf("read at %d after backward seek mismatch", off)
		}
	}
}

func TestResamplePingPongAcrossBlocks(t *testing.T) {
	const frames = 100000 // ~24 source blocks, cache holds only 4
	const from, to = 44100, 22050

	src := newMemSource(frames)
	ref := convert.NewResampling(src, int64(len(src.data)), from, to)
	want := readAllFrom(t, ref)
	length := int64(len(want))

	src2 := newMemSource(frames)
	r := convert.NewResampling(src2, int64(len(src2.data)), from, to)
	r.Seek(0, io.SeekEnd)

	// Jump back and forth over many blocks, evicting cached blocks in between.
	offsets := []int64{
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
	}
	for i, off := range offsets {
		pos, err := r.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d (%d): %v", i, off, err)
		}
		buf := make([]byte, 64)
		n, err := r.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("read %d (%d): %v", i, off, err)
		}
		if !bytes.Equal(buf[:n], want[pos:pos+int64(n)]) {
			t.Fatalf("iteration %d at %d: mismatch", i, off)
		}
	}
}

// TestResampleSmallReadsAfterSeek covers reading a few bytes at a time right
// after a Seek, including unaligned offsets.
func TestResampleSmallReadsAfterSeek(t *testing.T) {
	const frames = 30000
	const from, to = 8000, 16000 // upsampling

	src := newMemSource(frames)
	ref := convert.NewResampling(src, int64(len(src.data)), from, to)
	want := readAllFrom(t, ref)
	length := int64(len(want))

	for _, off := range []int64{0, 1, 2, 3, 4, 4097, 10001, length / 2, length - 5} {
		src2 := newMemSource(frames)
		r := convert.NewResampling(src2, int64(len(src2.data)), from, to)
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatalf("seek: %v", err)
		}
		for read := 1; read <= 9; read++ {
			buf := make([]byte, read)
			n, err := r.Read(buf)
			if off+int64(n) > length {
				t.Fatalf("read past length at %d", off)
			}
			if !bytes.Equal(buf[:n], want[off:off+int64(n)]) {
				t.Fatalf("off=%d read=%d mismatch", off, read)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			off += int64(n)
		}
	}
}

func TestResampleSeekCurrentAndEnd(t *testing.T) {
	const frames = 20000
	const from, to = 44100, 22050

	src := newMemSource(frames)
	ref := convert.NewResampling(src, int64(len(src.data)), from, to)
	want := readAllFrom(t, ref)
	length := int64(len(want))

	src2 := newMemSource(frames)
	r := convert.NewResampling(src2, int64(len(src2.data)), from, to)
	if _, err := io.ReadFull(r, make([]byte, 1234)); err != nil {
		t.Fatalf("read: %v", err)
	}
	pos, err := r.Seek(0, io.SeekCurrent)
	if err != nil || pos != 1234 {
		t.Fatalf("seek current: pos=%d err=%v", pos, err)
	}
	pos, err = r.Seek(100, io.SeekCurrent)
	if err != nil || pos != 1334 {
		t.Fatalf("seek current +100: pos=%d err=%v", pos, err)
	}
	buf := make([]byte, 50)
	n, err := r.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(buf[:n], want[pos:pos+int64(n)]) {
		t.Fatalf("read after seek current mismatch")
	}

	pos, err = r.Seek(-16, io.SeekEnd)
	if err != nil || pos != length-16 {
		t.Fatalf("seek end-16: pos=%d err=%v", pos, err)
	}
	n, err = r.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(buf[:n], want[pos:pos+int64(n)]) {
		t.Fatalf("read after seek end mismatch")
	}
}

// TestResampleShortReadsFromSource verifies the resampler copes with a source
// that returns short reads (e.g. a network stream).
func TestResampleShortReadsFromSource(t *testing.T) {
	const frames = 20000
	const from, to = 44100, 44100 // 1:1, still exercised through the cache

	srcA := newMemSource(frames)
	full := readAllFrom(t, convert.NewResampling(srcA, int64(len(srcA.data)), from, to))

	srcB := newMemSource(frames)
	srcB.maxRead = 7 // force many partial reads
	short := readAllFrom(t, convert.NewResampling(srcB, int64(len(srcB.data)), from, to))

	if !bytes.Equal(full, short) {
		t.Fatalf("short-read source produced different output")
	}
}

var _ io.ReadSeeker = (*memSource)(nil)
