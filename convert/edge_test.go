package convert_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/qiniu/audio/convert"
)

// TestResamplePartialFinalBlock checks sources whose frame count is smaller than
// a cache block or not a multiple of it. The final block is only partially
// filled by the source, and the tail samples must still be decoded correctly.
func TestResamplePartialFinalBlock(t *testing.T) {
	for _, frames := range []int{1, 2, 100, 4095, 4096, 4097, 8193, 13000} {
		src := newMemSource(frames)
		ref := convert.NewResampling(src, int64(len(src.data)), 44100, 22050)
		want, err := io.ReadAll(ref)
		if err != nil {
			t.Fatalf("frames=%d read all: %v", frames, err)
		}
		length := int64(len(want))
		for _, off := range []int64{0, length / 2, length - 4, length} {
			if off < 0 {
				continue
			}
			src2 := newMemSource(frames)
			r := convert.NewResampling(src2, int64(len(src2.data)), 44100, 22050)
			if _, err := r.Seek(off, io.SeekStart); err != nil {
				t.Fatalf("frames=%d seek %d: %v", frames, off, err)
			}
			buf := make([]byte, 32)
			n, err := r.Read(buf)
			if off == length {
				if n != 0 || err != io.EOF {
					t.Fatalf("frames=%d read at end: n=%d err=%v", frames, n, err)
				}
				continue
			}
			if err != nil && err != io.EOF {
				t.Fatalf("frames=%d read at %d: %v", frames, off, err)
			}
			if !bytes.Equal(buf[:n], want[off:off+int64(n)]) {
				t.Fatalf("frames=%d read at %d mismatch", frames, off)
			}
		}
	}
}
