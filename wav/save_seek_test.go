// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"zikichombo.org/sound/freq"
	"zikichombo.org/sound/sample"
)

// testSource is a sound.Source backed by a value generator, able to
// inject a failure after a chosen number of frames.
type testSource struct {
	ch      int
	rate    freq.T
	nF      int
	val     func(f, c int) float64
	pos     int
	failAt  int // frame index at which to fail; negative disables
	failErr error
}

func newTestSource(ch, nF int, val func(f, c int) float64) *testSource {
	return &testSource{
		ch:      ch,
		rate:    44100 * freq.Hertz,
		nF:      nF,
		val:     val,
		failAt:  -1,
		failErr: errors.New("injected source failure")}
}

func (s *testSource) Channels() int       { return s.ch }
func (s *testSource) SampleRate() freq.T  { return s.rate }
func (s *testSource) Close() error        { return nil }
func (s *testSource) Codec() sample.Codec { return sample.SFloat32L }

func (s *testSource) Receive(dst []float64) (int, error) {
	nC := s.ch
	nF := len(dst) / nC
	if nF == 0 {
		return 0, nil
	}
	if s.pos >= s.nF {
		return 0, io.EOF
	}
	n := nF
	if rem := s.nF - s.pos; n > rem {
		n = rem
	}
	if s.failAt >= 0 && s.pos+n > s.failAt {
		n = s.failAt - s.pos
	}
	if n <= 0 {
		return 0, s.failErr
	}
	stride := nF
	if n < nF {
		stride = n
	}
	for f := 0; f < n; f++ {
		for c := 0; c < nC; c++ {
			dst[c*stride+f] = s.val(s.pos+f, c)
		}
	}
	s.pos += n
	return n, nil
}

func rampVal(f, c int) float64 {
	return float64((f*7+c*3)%2000)/2000.0 - 0.5
}

func tmpPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

// receiveAll drains a decoder, returning the deinterleaved samples
// with stride nF (the decoder's total frame count).
func receiveAll(t *testing.T, dec *Decoder, nF int) []float64 {
	t.Helper()
	nC := dec.Channels()
	out := make([]float64, nF*nC)
	buf := make([]float64, 1024*nC)
	off := 0
	for {
		n, err := dec.Receive(buf)
		for f := 0; f < n; f++ {
			for c := 0; c < nC; c++ {
				out[c*nF+off+f] = buf[c*n+f]
			}
		}
		off += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
	}
	if off != nF {
		t.Fatalf("received %d frames, expected %d", off, nF)
	}
	return out
}

func TestSaveLoadRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		ch   int
		nF   int
	}{
		{"mono", 1, 5000},   // not a multiple of the 1024 frame buffer
		{"stereo", 2, 3000}, // exercises partial-buffer compaction
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tmpPath(t, "roundtrip.wav")
			src := newTestSource(tc.ch, tc.nF, rampVal)
			if err := Save(src, path); err != nil {
				t.Fatalf("save: %v", err)
			}
			dec, err := Load(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			defer dec.Close()
			if dec.Channels() != tc.ch {
				t.Fatalf("channels %d != %d", dec.Channels(), tc.ch)
			}
			if dec.SampleRate() != 44100*freq.Hertz {
				t.Fatalf("sample rate %s != 44100Hz", dec.SampleRate())
			}
			if dec.Len() != int64(tc.nF) {
				t.Fatalf("len %d != %d", dec.Len(), tc.nF)
			}
			got := receiveAll(t, dec, tc.nF)
			for f := 0; f < tc.nF; f++ {
				for c := 0; c < tc.ch; c++ {
					want := rampVal(f, c)
					if math.Abs(got[c*tc.nF+f]-want) > 1e-4 {
						t.Fatalf("frame %d ch %d: got %f want %f", f, c, got[c*tc.nF+f], want)
					}
				}
			}
		})
	}
}

func TestSaveFailureLeavesNoCompleteWav(t *testing.T) {
	path := tmpPath(t, "fail.wav")
	src := newTestSource(1, 8000, rampVal)
	src.failAt = 1500
	if err := Save(src, path); err == nil {
		t.Fatal("expected save error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed save left file behind (stat err=%v)", err)
	}
}

func TestSaveRetryAfterFailure(t *testing.T) {
	path := tmpPath(t, "retry.wav")

	// 1. A long save succeeds.
	long := newTestSource(1, 8000, rampVal)
	if err := Save(long, path); err != nil {
		t.Fatalf("save long: %v", err)
	}

	// 2. A save that fails mid-stream; the partial file must go away.
	fail := newTestSource(1, 8000, rampVal)
	fail.failAt = 1500
	if err := Save(fail, path); err == nil {
		t.Fatal("expected save error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed save left file behind (stat err=%v)", err)
	}

	// 3. A shorter retry to the same path must produce a file whose
	// RIFF length, data length and frame count match the new content,
	// with no trailing bytes from the earlier longer save.
	const nF = 2000
	short := newTestSource(1, nF, rampVal)
	if err := Save(short, path); err != nil {
		t.Fatalf("save retry: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	format := NewFormat(1, 44100*freq.Hertz, sample.SFloat32L)
	dataBytes := nF * int(format.Bytes()) * 1
	wantSize := hdrChunkSize + format.chunkSize() + chunkHdrSize + dataBytes
	if len(raw) != wantSize {
		t.Fatalf("file size %d, expected %d (stale tail bytes?)", len(raw), wantSize)
	}
	riffLen := binary.LittleEndian.Uint32(raw[4:8])
	if int(riffLen) != len(raw)-8 {
		t.Errorf("RIFF length %d, expected %d", riffLen, len(raw)-8)
	}
	dataLenOff := hdrChunkSize + format.chunkSize() + 4
	dataLen := binary.LittleEndian.Uint32(raw[dataLenOff : dataLenOff+4])
	if int(dataLen) != dataBytes {
		t.Errorf("data length %d, expected %d", dataLen, dataBytes)
	}

	dec, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	defer dec.Close()
	if dec.Len() != nF {
		t.Fatalf("len %d != %d", dec.Len(), nF)
	}
	got := receiveAll(t, dec, nF)
	for f := 0; f < nF; f++ {
		if math.Abs(got[f]-rampVal(f, 0)) > 1e-4 {
			t.Fatalf("frame %d: got %f want %f", f, got[f], rampVal(f, 0))
		}
	}
}

func TestSeekToEndAndBeyond(t *testing.T) {
	const N = 3000
	format := NewMonoFmt()
	path := tmpPath(t, "end.wav")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	d := make([]float64, N)
	for i := range d {
		d[i] = float64(i) / float64(N)
	}
	if err := encode(d, format, f); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	buf := make([]float64, 16)
	for _, pos := range []int64{N, N + 1, 1 << 20} {
		if err := dec.Seek(pos); err != nil {
			t.Fatalf("seek %d: %v", pos, err)
		}
		if n, err := dec.Receive(buf); n != 0 || err != io.EOF {
			t.Fatalf("seek %d: receive = %d, %v; want 0, EOF", pos, n, err)
		}
	}
	// Seeking back into the file still works after hitting EOF.
	if err := dec.Seek(0); err != nil {
		t.Fatal(err)
	}
	n, err := dec.Receive(buf[:1])
	if err != nil || n != 1 {
		t.Fatalf("receive after seek 0: %d, %v", n, err)
	}
	if math.Abs(buf[0]-d[0]) > 1e-3 {
		t.Fatalf("got %f want %f", buf[0], d[0])
	}
	if err := dec.Seek(-1); err == nil {
		t.Fatal("expected error for negative seek")
	}
}

func TestSeekReceiveInterleaved(t *testing.T) {
	const N = 5000
	format := NewMonoFmt()
	path := tmpPath(t, "interleave.wav")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	d := make([]float64, N)
	for i := range d {
		d[i] = float64(i)/float64(N) - 0.5
	}
	if err := encode(d, format, f); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	rng := rand.New(rand.NewSource(42))
	buf := make([]float64, 1)
	for i := 0; i < 2000; i++ {
		frm := rng.Intn(N + 1) // include EOF position
		if err := dec.Seek(int64(frm)); err != nil {
			t.Fatal(err)
		}
		if p := dec.Pos(); p != int64(frm) {
			t.Fatalf("after seek %d, Pos() = %d", frm, p)
		}
		want := time.Duration(frm) * format.SampleRate().Period()
		if w := dec.When(); w != want {
			t.Fatalf("after seek %d, When() = %s, want %s", frm, w, want)
		}
		n, err := dec.Receive(buf)
		if frm == N {
			if n != 0 || err != io.EOF {
				t.Fatalf("at end: receive = %d, %v; want 0, EOF", n, err)
			}
			continue
		}
		if err != nil || n != 1 {
			t.Fatalf("frame %d: receive = %d, %v", frm, n, err)
		}
		if math.Abs(buf[0]-d[frm]) > 1e-3 {
			t.Fatalf("frame %d: got %f want %f", frm, buf[0], d[frm])
		}
		if p := dec.Pos(); p != int64(frm+1) {
			t.Fatalf("after receive, Pos() = %d, want %d", p, frm+1)
		}
	}
}

func TestConcurrentSeekReceive(t *testing.T) {
	const N = 4000
	format := NewMonoFmt()
	path := tmpPath(t, "concurrent.wav")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	d := make([]float64, N)
	for i := range d {
		d[i] = float64(i) / float64(N)
	}
	if err := encode(d, format, f); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			buf := make([]float64, 1)
			for i := 0; i < 500; i++ {
				frm := rng.Intn(N)
				if err := dec.Seek(int64(frm)); err != nil {
					errs <- err
					return
				}
				_ = dec.Pos()
				_ = dec.When()
				n, err := dec.Receive(buf)
				if err == io.EOF {
					continue // another goroutine moved the position to the end
				}
				if err != nil {
					errs <- err
					return
				}
				if n != 1 {
					errs <- errors.New("short receive")
					return
				}
				// The sample must correspond to some frame of the
				// file: value*N is within one 16-bit quantum
				// (N/32768 = 0.122 frames, encoding truncates) of
				// an integer in [0, N).
				k := math.Round(buf[0] * N)
				if math.Abs(buf[0]*float64(N)-k) > 0.15 || k < 0 || k >= N {
					errs <- errors.New("misaligned sample")
					return
				}
			}
		}(int64(g))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestConcurrentSaveSamePath(t *testing.T) {
	path := tmpPath(t, "race.wav")
	const nF = 2000
	var wg sync.WaitGroup
	var mu sync.Mutex
	var oks int
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src := newTestSource(1, nF, rampVal)
			err := Save(src, path)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				oks++
				return
			}
			if !errors.Is(err, ErrSaveInProgress) {
				t.Errorf("unexpected save error: %v", err)
			}
		}()
	}
	wg.Wait()
	if oks < 1 {
		t.Fatal("no concurrent save succeeded")
	}
	// The surviving file must be a complete, self-consistent stream.
	dec, err := Load(path)
	if err != nil {
		t.Fatalf("load after concurrent saves: %v", err)
	}
	defer dec.Close()
	if dec.Len() != nF {
		t.Fatalf("len %d != %d", dec.Len(), nF)
	}
	got := receiveAll(t, dec, nF)
	for f := 0; f < nF; f++ {
		if math.Abs(got[f]-rampVal(f, 0)) > 1e-4 {
			t.Fatalf("frame %d: got %f want %f (interleaved save?)", f, got[f], rampVal(f, 0))
		}
	}
}

func TestDecoderCloseSemantics(t *testing.T) {
	path := tmpPath(t, "close.wav")
	src := newTestSource(1, 100, rampVal)
	if err := Save(src, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Receive(make([]float64, 8)); !errors.Is(err, ErrClosed) {
		t.Fatalf("receive after close: %v", err)
	}
	if err := dec.Seek(0); !errors.Is(err, ErrClosed) {
		t.Fatalf("seek after close: %v", err)
	}
	if err := dec.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("second close: %v", err)
	}
}

func TestEncoderCloseSemantics(t *testing.T) {
	path := tmpPath(t, "encclose.wav")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := NewEncoder(NewMonoFmt(), f)
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.Send(make([]float64, 64)); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Send(make([]float64, 64)); !errors.Is(err, ErrClosed) {
		t.Fatalf("send after close: %v", err)
	}
	if err := enc.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("second close: %v", err)
	}
}
