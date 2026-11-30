package mp3

import (
	"bytes"
	"io"
	"testing"
)

// -------------------------------------------------------------------------------------
// A fake MP3 decoder used to exercise the Seek/position bookkeeping of the
// wrapper without a real MP3 file. It mirrors go-mp3's behaviour that matters
// here: reads are sequential over a fixed byte length, and a freshly created
// decoder always starts at position 0.

type fakeDecoder struct {
	data []byte
	pos  int64
}

func (f *fakeDecoder) Read(b []byte) (int, error) {
	if f.pos >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.data[f.pos:])
	f.pos += int64(n)
	return n, nil
}

func (f *fakeDecoder) Length() int64   { return int64(len(f.data)) }
func (f *fakeDecoder) SampleRate() int { return 44100 }

// fakeSource ignores real audio parsing; every "decoder" is built from the same
// deterministic byte stream.
type fakeSource struct {
	data []byte
	pos  int64
}

func (s *fakeSource) Read(b []byte) (int, error) {
	if s.pos >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(b, s.data[s.pos:])
	s.pos += int64(n)
	return n, nil
}

func (s *fakeSource) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += s.pos
	case io.SeekEnd:
		offset += int64(len(s.data))
	}
	if offset < 0 {
		return 0, io.EOF
	}
	s.pos = offset
	return offset, nil
}

func newFakeDecoded(data []byte) *decoded {
	src := &fakeSource{data: data}
	build := func(io.ReadSeeker) (mp3Decoder, error) {
		return &fakeDecoder{data: data}, nil
	}
	dec, _ := build(src)
	return &decoded{dec: dec, newDecoder: build, src: src}
}

func makeData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	return b
}

// -------------------------------------------------------------------------------------

func TestSeekAfterReadMatchesSequential(t *testing.T) {
	data := makeData(10000)
	d := newFakeDecoded(data)

	if _, err := io.ReadFull(d, make([]byte, 2500)); err != nil {
		t.Fatalf("initial read: %v", err)
	}

	for _, off := range []int64{0, 1, 4, 2500, 5000, 9999, 10000} {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		if pos != off {
			t.Fatalf("seek %d -> %d", off, pos)
		}
		buf := make([]byte, 64)
		n, err := d.Read(buf)
		if off == int64(len(data)) {
			if n != 0 || err != io.EOF {
				t.Fatalf("read at end: n=%d err=%v", n, err)
			}
			continue
		}
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], data[off:off+int64(n)]) {
			t.Fatalf("read at %d mismatch", off)
		}
	}
}

func TestSeekBackwardRebuildsDecoder(t *testing.T) {
	data := makeData(8000)
	d := newFakeDecoded(data)

	if _, err := io.ReadFull(d, make([]byte, 6000)); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	// Jump backwards: the wrapper must rebuild the decoder from the start and
	// skip forward, so the bytes still match sequential decoding.
	pos, err := d.Seek(1000, io.SeekStart)
	if err != nil {
		t.Fatalf("seek: %v", err)
	}
	if pos != 1000 {
		t.Fatalf("pos = %d", pos)
	}
	buf := make([]byte, 100)
	n, err := d.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(buf[:n], data[1000:1000+int64(n)]) {
		t.Fatalf("backward seek read mismatch")
	}
}

func TestSeekCurrentPosition(t *testing.T) {
	data := makeData(5000)
	d := newFakeDecoded(data)
	if _, err := io.ReadFull(d, make([]byte, 777)); err != nil {
		t.Fatalf("read: %v", err)
	}
	pos, err := d.Seek(0, io.SeekCurrent)
	if err != nil || pos != 777 {
		t.Fatalf("current: pos=%d err=%v", pos, err)
	}
	pos, err = d.Seek(23, io.SeekCurrent)
	if err != nil || pos != 800 {
		t.Fatalf("current+23: pos=%d err=%v", pos, err)
	}
	buf := make([]byte, 16)
	n, _ := d.Read(buf)
	if !bytes.Equal(buf[:n], data[800:800+int64(n)]) {
		t.Fatalf("read after seek current mismatch")
	}
}

func TestSeekEnd(t *testing.T) {
	data := makeData(4000)
	d := newFakeDecoded(data)

	pos, err := d.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatalf("seek end: %v", err)
	}
	if pos != int64(len(data)) {
		t.Fatalf("seek end -> %d", pos)
	}
	buf := make([]byte, 8)
	n, err := d.Read(buf)
	if n != 0 || err != io.EOF {
		t.Fatalf("read after seek end: n=%d err=%v", n, err)
	}

	d = newFakeDecoded(data)
	pos, err = d.Seek(-100, io.SeekEnd)
	if err != nil {
		t.Fatalf("seek end-100: %v", err)
	}
	if pos != int64(len(data))-100 {
		t.Fatalf("seek end-100 -> %d", pos)
	}
	n, _ = d.Read(buf)
	if !bytes.Equal(buf[:n], data[pos:pos+int64(n)]) {
		t.Fatalf("read after seek end mismatch")
	}
}

func TestSeekClampsOutOfRange(t *testing.T) {
	data := makeData(3000)
	d := newFakeDecoded(data)

	pos, err := d.Seek(-500, io.SeekStart)
	if err != nil {
		t.Fatalf("seek negative: %v", err)
	}
	if pos != 0 {
		t.Fatalf("negative seek clamped to %d, want 0", pos)
	}

	pos, err = d.Seek(int64(len(data))+500, io.SeekStart)
	if err != nil {
		t.Fatalf("seek past end: %v", err)
	}
	if pos != int64(len(data)) {
		t.Fatalf("past-end seek clamped to %d", pos)
	}
	n, err := d.Read(make([]byte, 4))
	if n != 0 || err != io.EOF {
		t.Fatalf("read after past-end seek: n=%d err=%v", n, err)
	}
}

func TestSeekInterleavedChunks(t *testing.T) {
	data := makeData(50000)
	d := newFakeDecoded(data)

	offsets := []int64{0, 25000, 12000, 40000, 100, 49999, 0, 30000}
	chunk := 37
	for _, off := range offsets {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("seek %d: %v", off, err)
		}
		for pos < int64(len(data)) {
			buf := make([]byte, chunk)
			n, err := d.Read(buf)
			if n > 0 {
				if !bytes.Equal(buf[:n], data[pos:pos+int64(n)]) {
					t.Fatalf("read at %d mismatch", pos)
				}
				pos += int64(n)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("read: %v", err)
			}
		}
	}
}
