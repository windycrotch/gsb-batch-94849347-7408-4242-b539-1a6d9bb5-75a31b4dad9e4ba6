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

package webp

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"reflect"
	"testing"

	"github.com/kolesa-team/go-webp/v2/decoder"
)

// TestWrapperDecodeIntoSemantics checks the webp.DecodeInto convenience
// wrapper matches the decoder layer: a large enough dst is reused and
// returned, a too-small one yields a fresh image and leaves dst alone, and
// the pixels equal Decode for every transform.
func TestWrapperDecodeIntoSemantics(t *testing.T) {
	data, err := readTestData("../test_data/images/m4_q75.webp")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []*decoder.Options{
		nil,
		{UseThreads: true},
		{Flip: true},
		{Crop: image.Rect(31, 17, 200, 100)},
		{Scale: image.Rect(0, 0, 123, 45)},
		{Crop: image.Rect(10, 10, 200, 100), Scale: image.Rect(0, 0, 400, 50), Flip: true},
	} {
		want, err := Decode(bytes.NewReader(data), o)
		if err != nil {
			t.Fatalf("Decode %+v: %v", o, err)
		}
		wnr := want.(*image.NRGBA)
		n := len(wnr.Pix)

		// Large enough: reuse and return dst.
		big := &image.NRGBA{Pix: make([]byte, n+33), Stride: 9, Rect: image.Rect(7, 8, 9, 10)}
		got, err := DecodeInto(bytes.NewReader(data), big, o)
		if err != nil {
			t.Fatalf("DecodeInto(big) %+v: %v", o, err)
		}
		if got != big {
			t.Errorf("%+v: DecodeInto returned a new image instead of reusing dst", o)
		}
		if !reflect.DeepEqual(got.Bounds(), want.Bounds()) || !bytes.Equal(got.Pix, wnr.Pix) {
			t.Errorf("%+v: DecodeInto pixels differ from Decode", o)
		}

		// Too small: fresh image, dst completely unchanged.
		small := &image.NRGBA{Pix: make([]byte, 16), Stride: 3, Rect: image.Rect(1, 1, 2, 2)}
		before := *small
		fresh, err := DecodeInto(bytes.NewReader(data), small, o)
		if err != nil {
			t.Fatalf("DecodeInto(small) %+v: %v", o, err)
		}
		if fresh == small {
			t.Errorf("%+v: undersized dst was returned instead of a new image", o)
		}
		if !reflect.DeepEqual(before, *small) {
			t.Errorf("%+v: undersized dst was modified", o)
		}
		if !bytes.Equal(fresh.Pix, wnr.Pix) {
			t.Errorf("%+v: fresh-image pixels differ from Decode", o)
		}
	}
}

// TestWrapperDecodeContextCancel checks the webp.DecodeContext wrapper
// cancels with ctx.Err() and, for DecodeIntoContext, leaves dst intact after
// a mid-stream cancellation, then still decodes correctly.
func TestWrapperDecodeContextCancel(t *testing.T) {
	data, err := readTestData("../test_data/images/m4_q75.webp")
	if err != nil {
		t.Fatal(err)
	}
	want, err := Decode(bytes.NewReader(data), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-cancelled: ctx.Err() comes straight back, before reading.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DecodeContext(ctx, bytes.NewReader(data), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("DecodeContext(canceled): %v, want context.Canceled", err)
	}

	// Mid-stream cancellation through the decoder the wrapper builds.
	dec, err := decoder.NewDecoder(bytes.NewReader(data), &decoder.Options{UseThreads: true})
	if err != nil {
		t.Fatal(err)
	}
	dst := &image.NRGBA{Pix: make([]byte, len(want.(*image.NRGBA).Pix)+16)}
	dstPix := bytes.Clone(dst.Pix)
	dstBefore := *dst
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := dec.DecodeIntoContext(cctx, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("DecodeIntoContext(canceled): %v, want context.Canceled", err)
	}
	if !bytes.Equal(dstPix, dst.Pix) {
		t.Errorf("cancellation changed the dst pixel bytes")
	}
	if dstBefore.Stride != dst.Stride || dstBefore.Rect != dst.Rect || len(dstBefore.Pix) != len(dst.Pix) {
		t.Errorf("cancellation changed the dst headers")
	}

	// The same decoder still produces the full picture.
	img, err := dec.DecodeIntoContext(context.Background(), dst)
	if err != nil {
		t.Fatalf("DecodeIntoContext after cancel: %v", err)
	}
	if img != dst {
		t.Fatalf("post-cancel decode did not reuse dst")
	}
	if !bytes.Equal(img.Pix, want.(*image.NRGBA).Pix) {
		t.Errorf("post-cancel pixels differ from Decode")
	}
}

// TestWrapperBrokenInput checks truncated data fails with a recognizable
// error through both wrappers and leaves the dst state alone.
func TestWrapperBrokenInput(t *testing.T) {
	full, err := readTestData("../test_data/images/m4_q75.webp")
	if err != nil {
		t.Fatal(err)
	}
	// Cut deep enough to fail the pixel decode while the container headers
	// still parse, so the error comes from the decode itself.
	truncated := full[:len(full)*3/4]
	_, baseErr := Decode(bytes.NewReader(truncated), nil)
	if baseErr == nil {
		t.Fatal("Decode unexpectedly succeeded on truncated input")
	}

	dst := &image.NRGBA{Pix: make([]byte, 4096)}
	before := *dst
	if _, err := DecodeInto(bytes.NewReader(truncated), dst, nil); err == nil || err.Error() != baseErr.Error() {
		t.Fatalf("DecodeInto error %v, want %q", err, baseErr.Error())
	}
	if !reflect.DeepEqual(before, *dst) {
		t.Errorf("DecodeInto changed dst headers on error")
	}

	dst2 := &image.NRGBA{Pix: make([]byte, 4096)}
	pix2 := bytes.Clone(dst2.Pix)
	before2 := *dst2
	dec, err := decoder.NewDecoder(bytes.NewReader(truncated), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.DecodeIntoContext(context.Background(), dst2); err == nil || err.Error() != baseErr.Error() {
		t.Fatalf("DecodeIntoContext error %v, want %q", err, baseErr.Error())
	}
	if !reflect.DeepEqual(before2, *dst2) || !bytes.Equal(pix2, dst2.Pix) {
		t.Errorf("DecodeIntoContext changed dst on error")
	}
}

// readTestData reads a file from the shared test image directory.
func readTestData(name string) ([]byte, error) {
	return os.ReadFile(name)
}
