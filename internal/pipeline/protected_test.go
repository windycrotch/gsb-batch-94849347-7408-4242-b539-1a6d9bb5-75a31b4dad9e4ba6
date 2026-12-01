// The MIT License (MIT)
//
// Copyright (c) 2019 Amangeldy Kadyl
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

package pipeline

import (
	"bytes"
	"image"
	"math/rand"
	"reflect"
	"testing"

	"github.com/kolesa-team/go-webp/v2/internal/bufpool"
)

// TestProtectedSinkKeepsDstUntouched feeds only part of the frame through a
// protected sink with a large enough dst: the dst bytes and headers must
// stay exactly as they were, and releasing the scratch must not panic. A
// full feed followed by FinalizeOutput must then produce the same pixels as
// an unprotected sink.
func TestProtectedSinkKeepsDstUntouched(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	for iter := 0; iter < 100; iter++ {
		w, h := 2+r.Intn(30), 2+r.Intn(30)
		src := randomImage(r, w, h)
		p := Params{SrcW: w, SrcH: h, Flip: r.Intn(2) == 0, Premultiply: r.Intn(2) == 0, Protected: true}
		crop := src.Rect
		if r.Intn(2) == 0 {
			x, y := r.Intn(w/2+1), r.Intn(h/2+1)
			crop = image.Rect(x, y, x+1+r.Intn(w-x), y+1+r.Intn(h-y))
			p.Crop = crop
		}
		if r.Intn(2) == 0 {
			p.ScaleW, p.ScaleH = 1+r.Intn(40), 1+r.Intn(40)
		}
		// Compute the output size with an unprotected sink.
		ref, result, err := NewSink(Params{SrcW: p.SrcW, SrcH: p.SrcH, Crop: p.Crop, ScaleW: p.ScaleW, ScaleH: p.ScaleH, Flip: p.Flip, Premultiply: p.Premultiply})
		if err != nil {
			t.Fatalf("ref NewSink: %v", err)
		}
		feed(t, ref, src, 0, r, true)
		want := result()
		n := len(want.Pix)

		// A large, dirty dst.
		dst := dirtyImage(min(n, 7), n+1+r.Intn(50))
		dstBefore := *dst
		dstPix := bytes.Clone(dst.Pix)
		dstCap := cap(dst.Pix)

		var reused bool
		p.Dst = dst
		p.Reused = &reused
		sink, _, err := NewSink(p)
		if err != nil {
			t.Fatalf("protected NewSink: %v", err)
		}
		// Feed only some rows, then abort like a cancelled decode would.
		partial := 1 + r.Intn(max(h-1, 1))
		feedRows(t, sink, src, partial)
		if !reflect.DeepEqual(dstBefore, *dst) {
			t.Errorf("dst headers changed during a partial protected decode")
		}
		if !bytes.Equal(dstPix, dst.Pix) {
			t.Errorf("dst pixel bytes changed during a partial protected decode")
		}
		ReleaseScratch(sink)

		// A second sink for the complete decode: finalize must copy into
		// dst and report the same pixels as the reference.
		reused = false
		sink2, img2, err := NewSink(p)
		if err != nil {
			t.Fatalf("protected NewSink(2): %v", err)
		}
		feed(t, sink2, src, 0, r, true)
		scratch := img2()
		release := sink2.(ScratchReleaser).ScratchRelease()
		if release == nil {
			t.Fatalf("a large enough protected dst must produce a pooled scratch")
		}
		// ScratchRelease hands the release func over; call it via finalize.
		final := FinalizeOutput(scratch, dst, release)
		if final != dst {
			t.Errorf("FinalizeOutput returned %p, want dst %p", final, dst)
		}
		if !reused {
			t.Errorf("Reused not set for a large enough protected dst")
		}
		if final.Rect != want.Rect || final.Stride != want.Stride || !bytes.Equal(want.Pix, final.Pix) {
			t.Errorf("finalized protected output differs from the reference sink")
		}
		if cap(final.Pix) != dstCap {
			t.Errorf("finalized dst lost its capacity: cap %d, want %d", cap(final.Pix), dstCap)
		}
	}
}

// TestProtectedSmallDstAllocates checks that a too-small dst takes the
// ordinary allocation path: no pooled scratch (nil release), Reused stays
// false and FinalizeOutput returns the fresh image without touching dst.
func TestProtectedSmallDstAllocates(t *testing.T) {
	r := rand.New(rand.NewSource(23))
	w, h := 12, 9
	src := randomImage(r, w, h)
	for _, p := range []Params{
		{SrcW: w, SrcH: h, Protected: true},
		{SrcW: w, SrcH: h, Protected: true, Flip: true},
		{SrcW: w, SrcH: h, Protected: true, ScaleW: 5, ScaleH: 7},
	} {
		dst := dirtyImage(4, 16) // far too small
		before := *dst
		pixBefore := bytes.Clone(dst.Pix)
		var reused bool
		p.Dst = dst
		p.Reused = &reused
		sink, result, err := NewSink(p)
		if err != nil {
			t.Fatalf("NewSink: %v", err)
		}
		feed(t, sink, src, 0, r, true)
		img := result()
		release := sink.(ScratchReleaser).ScratchRelease()
		if release != nil {
			t.Errorf("%+v: a too-small dst must not use a pooled scratch", p)
		}
		out := FinalizeOutput(img, dst, nil)
		if out == dst {
			t.Errorf("%+v: FinalizeOutput returned the undersized dst itself", p)
		}
		if reused {
			t.Errorf("%+v: Reused = true for a too-small dst", p)
		}
		if !reflect.DeepEqual(before, *dst) || !bytes.Equal(pixBefore, dst.Pix) {
			t.Errorf("%+v: undersized dst was modified", p)
		}
	}
}

// TestProtectedOutputPoolRecycles checks that aborted and finalized
// protected decodes give their scratch buffers back: repeated decodes of the
// same size keep reusing pooled memory instead of growing the retained
// budget without bound.
func TestProtectedOutputPoolRecycles(t *testing.T) {
	const w, h = 20, 16
	n := 4 * w * h
	r := rand.New(rand.NewSource(5))
	src := randomImage(r, w, h)
	retainedBefore := bufpool.Retained()
	for i := 0; i < 20; i++ {
		dst := &image.NRGBA{Pix: make([]byte, n+32)}
		p := Params{SrcW: w, SrcH: h, Dst: dst, Protected: true}
		// Abort path.
		sink, _, err := NewSink(p)
		if err != nil {
			t.Fatal(err)
		}
		feedRows(t, sink, src, h/2)
		ReleaseScratch(sink)
		// Success path.
		var reused bool
		p.Reused = &reused
		sink2, result, err := NewSink(p)
		if err != nil {
			t.Fatal(err)
		}
		feed(t, sink2, src, 0, r, true)
		img := result()
		release := sink2.(ScratchReleaser).ScratchRelease()
		if release == nil {
			t.Fatal("expected a pooled scratch for a large enough dst")
		}
		if got := FinalizeOutput(img, dst, release); !reused || got != dst {
			t.Fatalf("iteration %d: finalize did not hand the image over to dst (reused=%v)", i, reused)
		}
	}
	// The retained pool memory must stay bounded by roughly one size class
	// worth of buffers, not twenty frames.
	limit := int64(n) * 4
	if grown := bufpool.Retained() - retainedBefore; grown > limit {
		t.Errorf("protected decodes retained %d bytes, want below %d (scratch buffers not recycled)", grown, limit)
	}
}

// feedRows pushes only the first n rows of src through s.
func feedRows(t testing.TB, s Sink, src *image.NRGBA, n int) {
	t.Helper()
	w4 := src.Rect.Dx() * 4
	stride := s.Stride()
	for y := 0; y < n; {
		batch := min(n-y, 3)
		buf := s.Buffer(y, batch)
		for i := 0; i < batch; i++ {
			copy(buf[i*stride:i*stride+w4], src.Pix[(y+i)*src.Stride:])
		}
		if err := s.Commit(y, batch); err != nil {
			t.Fatalf("Commit(%d, %d): %v", y, batch, err)
		}
		y += batch
	}
}
