// The MIT License (MIT)
//
// Copyright (c) 2019 Amangeldi Kadyl
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of
// this software and associated documentation files (the "Software"), to deal in
// the Software without restriction, including without limitation the rights to
// use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
// the Software, and to permit persons to whom the Software is furnished to do so,
// subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
// FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
// COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
// IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
// CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package decoder

import (
	"bytes"
	"context"
	"errors"
	"image"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/kolesa-team/go-webp/v2/internal/status"
	"github.com/kolesa-team/go-webp/v2/utils"
)

// parityFiles cover every codec path: plain lossy, lossy with alpha and
// lossless (with and without alpha).
var parityFiles = []string{
	"m4_q75.webp",             // 675x900 lossy, opaque
	"100x150_lossy.webp",      // 100x150 lossy, alpha
	"webp-logo-lossy.webp",    // 3000x2000 lossy, alpha
	"100x150_lossless.webp",   // 100x150 lossless, opaque
	"webp-logo-lossless.webp", // 3000x2000 lossless, alpha
}

// parityOptions is the full matrix of the post-decode transformations, with
// and without the helper goroutines.
func parityOptions(w, h int) []*Options {
	opts := []*Options{
		nil,
		{UseThreads: true},
		{Flip: true},
		{Flip: true, UseThreads: true},
		{NoFancyUpsampling: true, BypassFiltering: true},
		{Scale: image.Rect(0, 0, w/2+3, h/3+1)},
		{Scale: image.Rect(0, 0, w/2+3, h/3+1), UseThreads: true},
		{Scale: image.Rect(0, 0, 2*w, 2*h+1), Flip: true},
	}
	if w > 20 && h > 20 {
		opts = append(opts,
			&Options{Crop: image.Rect(7, 5, w-14, h-10)},
			&Options{Crop: image.Rect(6, 4, w-12, h-8), UseThreads: true},
			&Options{Crop: image.Rect(0, 3, w, h-6), Flip: true}, // full width
			&Options{Crop: image.Rect(10, 8, w/2, h/2), Scale: image.Rect(0, 0, w/3+1, h/4+1)},
			&Options{Crop: image.Rect(10, 8, w/2, h/2), Scale: image.Rect(0, 0, w/3+1, h/4+1), Flip: true, UseThreads: true},
		)
	}
	return opts
}

// smallBuf returns an image whose Pix has exactly capacity c (no spare
// capacity hiding behind a shorter length, unlike dirty), filled with a
// recognizable pattern and carrying bogus headers.
func smallBuf(c int) *image.NRGBA {
	pix := make([]byte, c)
	for i := range pix {
		pix[i] = byte(0x6b ^ i*11)
	}
	return &image.NRGBA{Pix: pix, Stride: 7, Rect: image.Rect(2, 3, 5, 6)}
}

// sameImage checks every pixel-related field of two decoded images.
func sameImage(t *testing.T, want, got *image.NRGBA, msg string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: nil image", msg)
	}
	if got.Rect != want.Rect {
		t.Errorf("%s: Rect = %v, want %v", msg, got.Rect, want.Rect)
	}
	if got.Stride != want.Stride {
		t.Errorf("%s: Stride = %d, want %d", msg, got.Stride, want.Stride)
	}
	if len(got.Pix) != len(want.Pix) {
		t.Errorf("%s: len(Pix) = %d, want %d", msg, len(got.Pix), len(want.Pix))
		return
	}
	if !bytes.Equal(want.Pix, got.Pix) {
		t.Errorf("%s: pixels differ from the reference decode", msg)
	}
}

// TestEntriesPixelParity drives Decode, DecodeInto (buffer reused and buffer
// too small) and DecodeContext / DecodeIntoContext through the whole crop x
// scale x flip x threads matrix: every entry must produce the exact same
// pixels, rect and stride.
func TestEntriesPixelParity(t *testing.T) {
	files := parityFiles
	if testing.Short() {
		files = []string{"m4_q75.webp", "100x150_lossy.webp", "100x150_lossless.webp"}
	}
	for _, file := range files {
		data := readFile(t, file)
		f := newDec(t, data, nil).GetFeatures()
		for _, o := range parityOptions(f.Width, f.Height) {
			msg := file + " " + optName(o)
			want := decode(t, data, o)
			n := len(want.Pix)

			// Decode is the baseline.
			base, err := newDec(t, data, o).Decode()
			if err != nil {
				t.Fatalf("%s: Decode: %v", msg, err)
			}
			sameImage(t, want, base.(*image.NRGBA), msg+" Decode")

			// DecodeInto with a large enough dirty buffer: the memory is
			// reused and the pixels equal Decode.
			big := dirty(n + 17)
			bigCap := cap(big.Pix)
			into, err := newDec(t, data, o).DecodeInto(big)
			if err != nil {
				t.Fatalf("%s: DecodeInto(big): %v", msg, err)
			}
			if into != big {
				t.Errorf("%s: DecodeInto returned %p, want dst %p", msg, into, big)
			}
			if cap(into.Pix) != bigCap {
				t.Errorf("%s: reused buffer lost its capacity: %d, want %d", msg, cap(into.Pix), bigCap)
			}
			sameImage(t, want, into, msg+" DecodeInto(reuse)")

			// DecodeInto with a too-small dirty buffer: a new image comes
			// back and dst is not modified at all. The fixed small capacity
			// stays below every output in the matrix (the smallest crop is
			// still wider than 16 pixels).
			small := smallBuf(16)
			smallBefore := *small
			smallPix := bytes.Clone(small.Pix)
			fresh, err := newDec(t, data, o).DecodeInto(small)
			if err != nil {
				t.Fatalf("%s: DecodeInto(small): %v", msg, err)
			}
			if fresh == small {
				t.Errorf("%s: DecodeInto returned the undersized dst itself, want a new image", msg)
			}
			if !reflect.DeepEqual(smallBefore, *small) {
				t.Errorf("%s: undersized dst header was modified", msg)
			}
			if !bytes.Equal(smallPix, small.Pix) {
				t.Errorf("%s: undersized dst pixels were modified", msg)
			}
			sameImage(t, want, fresh, msg+" DecodeInto(new)")

			// DecodeContext with a live context: same pixels as Decode.
			ctxImg, err := newDec(t, data, o).DecodeContext(context.Background())
			if err != nil {
				t.Fatalf("%s: DecodeContext: %v", msg, err)
			}
			sameImage(t, want, ctxImg.(*image.NRGBA), msg+" DecodeContext")

			// DecodeIntoContext, both buffer sizes: same pixels, and the
			// large buffer is the one returned.
			ctxBig := dirty(n + 5)
			ctxInto, err := newDec(t, data, o).DecodeIntoContext(context.Background(), ctxBig)
			if err != nil {
				t.Fatalf("%s: DecodeIntoContext(big): %v", msg, err)
			}
			if ctxInto != ctxBig {
				t.Errorf("%s: DecodeIntoContext returned %p, want dst %p", msg, ctxInto, ctxBig)
			}
			sameImage(t, want, ctxInto, msg+" DecodeIntoContext(reuse)")

			ctxSmall := smallBuf(16)
			ctxSmallBefore := *ctxSmall
			ctxFresh, err := newDec(t, data, o).DecodeIntoContext(context.Background(), ctxSmall)
			if err != nil {
				t.Fatalf("%s: DecodeIntoContext(small): %v", msg, err)
			}
			if ctxFresh == ctxSmall {
				t.Errorf("%s: DecodeIntoContext returned the undersized dst itself", msg)
			}
			if !reflect.DeepEqual(ctxSmallBefore, *ctxSmall) {
				t.Errorf("%s: undersized dst was modified by DecodeIntoContext", msg)
			}
			sameImage(t, want, ctxFresh, msg+" DecodeIntoContext(new)")
		}
	}
}

// optName names an option set for failure messages.
func optName(o *Options) string {
	if o == nil {
		return "default"
	}
	var b bytes.Buffer
	if o.UseThreads {
		b.WriteString("threads ")
	}
	if o.Flip {
		b.WriteString("flip ")
	}
	if !o.Crop.Empty() {
		b.WriteString("crop ")
	}
	if !o.Scale.Empty() {
		b.WriteString("scale ")
	}
	if o.NoFancyUpsampling {
		b.WriteString("nofancy ")
	}
	if o.BypassFiltering {
		b.WriteString("nofilter ")
	}
	if o.AlphaDitheringStrength != 0 {
		b.WriteString("alphadither ")
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// brokenInputs are inputs that must fail with a recognizable status on every
// entry point: truncated streams, a stream with its payload densely
// corrupted (a sparse flip can land in bytes the codec never consults), and
// one whose frame header is destroyed (even a crop that decodes a small
// region still has to parse that header).
func brokenInputs(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, file := range []string{"m4_q75.webp", "100x150_lossy.webp", "100x150_lossless.webp", "webp-logo-lossy.webp", "webp-logo-lossless.webp"} {
		data := readFile(t, file)
		out[file+"-truncated"] = data[:len(data)/2]
		corrupt := bytes.Clone(data)
		// Flip every payload byte of the middle third: the RIFF container
		// stays parseable, but the entropy-coded data is destroyed.
		for i := len(corrupt) / 3; i < len(corrupt)*2/3; i++ {
			corrupt[i] ^= 0xa5
		}
		out[file+"-corrupt"] = corrupt
		header := bytes.Clone(data)
		// The frame chunk begins right after the 12-byte RIFF header and
		// its own 8-byte chunk header; clobber the frame header bytes every
		// decode path parses before any pixel is produced.
		for i := 20; i < 40 && i < len(header); i++ {
			header[i] = 0xff
		}
		out[file+"-header"] = header
	}
	return out
}

// TestEntriesBrokenInput runs truncated and corrupted data through all three
// entries: each failure has the same recognizable status error on every
// entry, and every dst stays exactly as it was before the call (headers for
// DecodeInto, headers and pixel bytes for the cancellable entries).
func TestEntriesBrokenInput(t *testing.T) {
	inputs := brokenInputs(t)
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := inputs[name]
		// A representative transform per sink shape; plain, threads, crop,
		// scale and flip must all surface the failure cleanly. Crops that
		// decode only a small region may never reach bytes corrupted far
		// away in the stream, in which case that combination is skipped.
		for _, o := range []*Options{
			nil,
			{UseThreads: true},
			{Crop: image.Rect(2, 2, 30, 20)},
			{Scale: image.Rect(0, 0, 40, 30)},
			{Flip: true},
			{Crop: image.Rect(2, 2, 30, 20), Scale: image.Rect(0, 0, 15, 10), Flip: true, UseThreads: true},
		} {
			msg := name + " " + optName(o)

			d0, err0 := NewDecoder(bytes.NewReader(data), o)
			if err0 != nil {
				// Rejected while reading the features: every entry must
				// reject it identically, before touching any dst.
				if code := status.CodeOf(err0); code == utils.Vp8StatusOk {
					t.Fatalf("%s: NewDecoder error without a status code: %v", msg, err0)
				}
				dst := dirty(1 << 20)
				before := *dst
				if _, err := NewDecoder(bytes.NewReader(data), o); err == nil || err.Error() != err0.Error() {
					t.Errorf("%s: DecodeInto's NewDecoder error differs: %v, want %q", msg, err, err0.Error())
				}
				ctx, cancel := context.WithCancel(context.Background())
				cd, err := NewDecoder(bytes.NewReader(data), o)
				if err == nil {
					// Construction succeeded here although the baseline
					// failed: report it through the context entry instead.
					if _, cerr := cd.DecodeIntoContext(ctx, dst); cerr == nil {
						t.Errorf("%s: DecodeIntoContext unexpectedly succeeded", msg)
					}
				} else if err.Error() != err0.Error() {
					t.Errorf("%s: DecodeIntoContext construction error differs: %v, want %q", msg, err, err0.Error())
				}
				cancel()
				if !reflect.DeepEqual(before, *dst) {
					t.Errorf("%s: dst changed when NewDecoder failed", msg)
				}
				continue
			}
			_, wantErr := d0.Decode()
			if wantErr == nil {
				// A crop that never reaches the corrupted region: nothing
				// to check on this combination.
				continue
			}
			wantCode := status.CodeOf(wantErr)
			if wantCode == utils.Vp8StatusOk {
				t.Fatalf("%s: Decode error carries no status code: %v", msg, wantErr)
			}

			// DecodeInto: error identical, dst headers unchanged.
			for _, size := range []int{0, 64, 1 << 20} {
				dst := dirty(size)
				before := *dst
				d, err := NewDecoder(bytes.NewReader(data), o)
				if err != nil {
					t.Fatalf("%s: NewDecoder: %v", msg, err)
				}
				img, err := d.DecodeInto(dst)
				if img != nil {
					t.Errorf("%s size %d: DecodeInto returned an image, want nil", msg, size)
				}
				if err == nil || err.Error() != wantErr.Error() {
					t.Fatalf("%s size %d: DecodeInto error %v, want %q", msg, size, err, wantErr.Error())
				}
				if code := status.CodeOf(err); code != wantCode {
					t.Errorf("%s size %d: code %v, want %v", msg, size, code, wantCode)
				}
				if !reflect.DeepEqual(before, *dst) {
					t.Errorf("%s size %d: DecodeInto changed the dst headers on error", msg, size)
				}
			}

			// DecodeContext / DecodeIntoContext: the failure is reported,
			// and the dst bytes and headers are byte-for-byte the call's
			// input, including a large enough buffer.
			for _, size := range []int{0, 64, 1 << 20} {
				dst := dirty(size)
				before := *dst
				pixBefore := bytes.Clone(dst.Pix)
				d, err := NewDecoder(bytes.NewReader(data), o)
				if err != nil {
					t.Fatalf("%s: NewDecoder: %v", msg, err)
				}
				img, err := d.DecodeIntoContext(context.Background(), dst)
				if img != nil {
					t.Errorf("%s size %d: DecodeIntoContext returned an image, want nil", msg, size)
				}
				if err == nil || status.CodeOf(err) != wantCode {
					t.Fatalf("%s size %d: DecodeIntoContext error %v, want code %v", msg, size, err, wantCode)
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("%s size %d: a broken stream must not look like a cancellation", msg, size)
				}
				if !reflect.DeepEqual(before, *dst) {
					t.Errorf("%s size %d: DecodeIntoContext changed the dst headers on error", msg, size)
				}
				if !bytes.Equal(pixBefore, dst.Pix) {
					t.Errorf("%s size %d: DecodeIntoContext left decoded bytes in dst", msg, size)
				}
			}
		}
	}
}

// TestCancelLeavesDstIntact cancels decodes mid-frame through every sink and
// checks that the caller's dst is byte-for-byte unchanged: no partially
// decoded rows may remain in it. Cancellation is driven both by an explicit
// cancel and by an expired deadline, with every thread option.
func TestCancelLeavesDstIntact(t *testing.T) {
	files := parityFiles
	if testing.Short() {
		files = []string{"m4_q75.webp", "100x150_lossy.webp", "100x150_lossless.webp"}
	}
	g := runtime.NumGoroutine()
	for _, file := range files {
		data := readFile(t, file)
		f := newDec(t, data, nil).GetFeatures()
		for _, o := range parityOptions(f.Width, f.Height) {
			want := decode(t, data, o)
			n := len(want.Pix)
			for _, size := range []int{max(n/3, 1), n, n + 1024} {
				dst := dirty(size)
				before := *dst
				pixBefore := bytes.Clone(dst.Pix)
				msg := file + " " + optName(o)

				img, err := newDec(t, data, o).DecodeIntoContext(newCountdown(2), dst)
				if img != nil {
					t.Fatalf("%s size %d: cancelled decode returned an image, want nil", msg, size)
				}
				checkAbort(t, err, context.Canceled, msg)
				if !reflect.DeepEqual(before, *dst) {
					t.Errorf("%s size %d: dst headers changed after cancellation", msg, size)
				}
				if !bytes.Equal(pixBefore, dst.Pix) {
					t.Errorf("%s size %d: partial decoded rows left in dst after cancellation", msg, size)
				}

				// A deadline that has already passed aborts before any row.
				dctx, dcancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				img, err = newDec(t, data, o).DecodeIntoContext(dctx, dst)
				dcancel()
				if img != nil {
					t.Errorf("%s size %d: expired-deadline decode returned an image", msg, size)
				}
				checkAbort(t, err, context.DeadlineExceeded, msg)
				if !reflect.DeepEqual(before, *dst) || !bytes.Equal(pixBefore, dst.Pix) {
					t.Errorf("%s size %d: dst changed after an expired deadline", msg, size)
				}
			}
		}
	}
	waitGoroutines(t, g)
}

// TestDecoderRecoversAfterCancel cancels a decode mid-frame and then reuses
// the same Decoder for a normal decode (with and without threads): the
// result must be the complete, correct picture, repeatedly.
func TestDecoderRecoversAfterCancel(t *testing.T) {
	files := parityFiles
	if testing.Short() {
		files = []string{"m4_q75.webp", "100x150_lossy.webp", "100x150_lossless.webp"}
	}
	g := runtime.NumGoroutine()
	for _, file := range files {
		data := readFile(t, file)
		f := newDec(t, data, nil).GetFeatures()
		for _, o := range parityOptions(f.Width, f.Height) {
			want := decode(t, data, o)
			d := newDec(t, data, o)
			for round := 0; round < 3; round++ {
				if _, err := d.DecodeIntoContext(newCountdown(1+round%3), dirty(len(want.Pix))); err == nil {
					t.Fatalf("%s %s round %d: cancellation did not happen", file, optName(o), round)
				} else if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s %s round %d: %v, want context.Canceled", file, optName(o), round, err)
				}
				// Reuse the very same Decoder: Decode, then DecodeContext.
				got, err := d.Decode()
				if err != nil {
					t.Fatalf("%s %s round %d: Decode after cancel: %v", file, optName(o), round, err)
				}
				sameImage(t, want, got.(*image.NRGBA), file+" recover Decode")

				ctxImg, err := d.DecodeContext(context.Background())
				if err != nil {
					t.Fatalf("%s %s round %d: DecodeContext after cancel: %v", file, optName(o), round, err)
				}
				sameImage(t, want, ctxImg.(*image.NRGBA), file+" recover DecodeContext")
			}
		}
	}
	waitGoroutines(t, g)
}

// TestConcurrentIndependentDecoders runs many goroutines, each with its own
// Decoder and its own dst, decoding the same data through the transform
// matrix: the result of every goroutine equals the serial decode, with no
// data race (run with -race).
func TestConcurrentIndependentDecoders(t *testing.T) {
	const goroutines = 16
	files := parityFiles
	if testing.Short() {
		files = []string{"m4_q75.webp", "100x150_lossy.webp", "100x150_lossless.webp"}
	}
	g := runtime.NumGoroutine()
	for _, file := range files {
		data := readFile(t, file)
		f := newDec(t, data, nil).GetFeatures()
		opts := parityOptions(f.Width, f.Height)
		if testing.Short() {
			opts = opts[:min(6, len(opts))]
		}
		want := make([]*image.NRGBA, len(opts))
		for i, o := range opts {
			want[i] = decode(t, data, o)
		}
		var wg sync.WaitGroup
		for k := 0; k < goroutines; k++ {
			wg.Go(func() {
				for i, o := range opts {
					// Each goroutine owns its decoder and its dst.
					d, err := NewDecoder(bytes.NewReader(data), o)
					if err != nil {
						t.Errorf("%s %s: NewDecoder: %v", file, optName(o), err)
						return
					}
					dst := dirty(len(want[i].Pix) + 32)
					img, err := d.DecodeInto(dst)
					if err != nil {
						t.Errorf("%s %s: DecodeInto: %v", file, optName(o), err)
						return
					}
					if img != dst {
						t.Errorf("%s %s: buffer not reused", file, optName(o))
						return
					}
					if !bytes.Equal(want[i].Pix, img.Pix) {
						t.Errorf("%s %s: concurrent pixels differ from the serial decode", file, optName(o))
						return
					}
					// And the cancellable entry, with its own dst too.
					cdst := dirty(len(want[i].Pix) + 32)
					cdec, err := NewDecoder(bytes.NewReader(data), o)
					if err != nil {
						t.Errorf("%s %s: NewDecoder: %v", file, optName(o), err)
						return
					}
					cimg, err := cdec.DecodeIntoContext(context.Background(), cdst)
					if err != nil {
						t.Errorf("%s %s: DecodeIntoContext: %v", file, optName(o), err)
						return
					}
					if !bytes.Equal(want[i].Pix, cimg.Pix) {
						t.Errorf("%s %s: concurrent cancellable pixels differ from the serial decode", file, optName(o))
					}
				}
			})
		}
		wg.Wait()
	}
	waitGoroutines(t, g)
}

// TestCancelThenConcurrent confirms decoders cancelled on one goroutine do
// not disturb decoders running concurrently on others: every output still
// matches the serial baseline.
func TestCancelThenConcurrent(t *testing.T) {
	const goroutines = 12
	data := readFile(t, "webp-logo-lossy.webp")
	small := readFile(t, "100x150_lossless.webp")
	wantBig := decode(t, data, &Options{UseThreads: true})
	wantSmall := decode(t, small, &Options{Scale: image.Rect(0, 0, 40, 60), Flip: true})
	g := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for k := 0; k < goroutines; k++ {
		wg.Go(func() {
			// First cancel a decode on this goroutine's own decoder.
			cd, err := NewDecoder(bytes.NewReader(data), &Options{UseThreads: true})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := cd.DecodeContext(newCountdown(1)); !errors.Is(err, context.Canceled) {
				t.Errorf("cancel: %v, want context.Canceled", err)
			}
			// Then a normal decode on a fresh decoder, concurrently with
			// everyone else.
			if k%2 == 0 {
				nd, err := NewDecoder(bytes.NewReader(data), &Options{UseThreads: true})
				if err != nil {
					t.Error(err)
					return
				}
				img, err := nd.Decode()
				if err != nil {
					t.Errorf("decode: %v", err)
					return
				}
				if !bytes.Equal(wantBig.Pix, img.(*image.NRGBA).Pix) {
					t.Error("post-cancel concurrent pixels differ")
				}
			} else {
				dst := dirty(len(wantSmall.Pix) + 8)
				sd, err := NewDecoder(bytes.NewReader(small), &Options{Scale: image.Rect(0, 0, 40, 60), Flip: true})
				if err != nil {
					t.Error(err)
					return
				}
				img, err := sd.DecodeInto(dst)
				if err != nil {
					t.Errorf("decode into: %v", err)
					return
				}
				if !bytes.Equal(wantSmall.Pix, img.Pix) {
					t.Error("post-cancel concurrent scaled pixels differ")
				}
			}
		})
	}
	wg.Wait()
	waitGoroutines(t, g)
}
