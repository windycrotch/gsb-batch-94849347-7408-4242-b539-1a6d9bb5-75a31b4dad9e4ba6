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
	"image"

	"github.com/kolesa-team/go-webp/v2/internal/bufpool"
)

// outputPool recycles the temporary output images of decodes that must not
// touch the caller's pixel memory until they have succeeded (cancellable
// DecodeContext / DecodeIntoContext). The size-classed, budget-bounded pool
// keeps the steady-state allocation count at zero, like the row-batch
// scratchPool above.
var outputPool = bufpool.Pool[byte]{}

// newOutput returns the w x h output image of a sink. When reuse is not nil
// and its Pix has the capacity for 4*w*h bytes, the image is backed by that
// memory (reuse.Pix[:4*w*h], keeping its capacity so that a later, larger
// decode can reuse it too) and is not cleared: every sink writes each output
// pixel exactly once before the decode succeeds, so stale bytes never show.
// Otherwise a new image is allocated. reuse itself (its Pix slice header,
// Stride and Rect) is never modified; the decoder copies the result into it
// only once decoding has succeeded. didReuse, when non-nil, reports whether
// the reuse buffer's memory was taken.
func newOutput(w, h int, reuse *image.NRGBA, didReuse *bool) *image.NRGBA {
	n := 4 * w * h
	if reuse != nil && cap(reuse.Pix) >= n {
		if didReuse != nil {
			*didReuse = true
		}
		return &image.NRGBA{Pix: reuse.Pix[:n], Stride: 4 * w, Rect: image.Rect(0, 0, w, h)}
	}
	return image.NewNRGBA(image.Rect(0, 0, w, h))
}

// newProtectedOutput is newOutput for a decode that may fail or be
// cancelled after some rows were written: a large enough reuse buffer is
// never written directly, because that would leave partial (or stale)
// pixels in the caller's image. Instead a pooled scratch image is returned
// together with a release function that gives its memory back; the caller
// copies the finished pixels over only on success. A too-small (or nil)
// reuse buffer cannot be affected anyway, so the ordinary newOutput path is
// used and release is nil. didReuse reports reuse for the fallback path.
func newProtectedOutput(w, h int, reuse *image.NRGBA, didReuse *bool) (img *image.NRGBA, release func()) {
	n := 4 * w * h
	if reuse == nil || cap(reuse.Pix) < n {
		return newOutput(w, h, reuse, didReuse), nil
	}
	// The caller's buffer fits, so a successful finalize will hand the
	// pixels back to it: report the reuse even though this decode writes
	// into a pooled scratch image instead.
	if didReuse != nil {
		*didReuse = true
	}
	pix := outputPool.Get(n)
	return &image.NRGBA{Pix: pix[:n], Stride: 4 * w, Rect: image.Rect(0, 0, w, h)}, func() { outputPool.Put(pix) }
}

// FinalizeOutput finishes a protected decode. When release is non-nil img is
// a pooled scratch image: the finished pixels are copied into the caller's
// dst (which was never touched during the decode), its headers are set and
// the scratch goes back to the pool; dst is returned. A nil release means no
// scratch was used (dst nil or too small), so img is returned unchanged. It
// must be called once, only after a successful decode.
func FinalizeOutput(img, dst *image.NRGBA, release func()) *image.NRGBA {
	if release == nil {
		return img
	}
	n := copy(dst.Pix[:cap(dst.Pix)], img.Pix)
	dst.Pix = dst.Pix[:n]
	dst.Stride = img.Stride
	dst.Rect = img.Rect
	release()
	return dst
}
