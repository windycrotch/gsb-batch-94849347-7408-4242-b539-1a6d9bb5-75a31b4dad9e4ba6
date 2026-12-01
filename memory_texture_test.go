// Copyright 2026 The gogpu Authors
// SPDX-License-Identifier: MIT

package gpucontext

import (
	"bytes"
	"errors"
	"image"
	"sync"
	"testing"
)

// newTestTexture builds a 4x4 texture whose pixels are all zero.
func newTestTexture(t *testing.T, w, h int) *MemoryTexture {
	t.Helper()
	tex, err := NewMemoryTexture(w, h, make([]byte, w*h*rgbaBytesPerPixel))
	if err != nil {
		t.Fatalf("NewMemoryTexture(%d, %d): %v", w, h, err)
	}
	return tex
}

// snapshot returns a copy of the texture's current pixels.
func (m *MemoryTexture) snapshot() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Clone(m.pixels)
}

func TestMemoryTextureCreatorValidation(t *testing.T) {
	creator := MemoryTextureCreator{}

	tex, err := creator.NewTextureFromRGBA(2, 3, make([]byte, 2*3*4))
	if err != nil {
		t.Fatalf("valid creation failed: %v", err)
	}
	if tex.Width() != 2 || tex.Height() != 3 {
		t.Fatalf("got %dx%d, want 2x3", tex.Width(), tex.Height())
	}

	cases := []struct {
		name       string
		w, h, size int
	}{
		{"data too small", 2, 2, 2*2*4 - 1},
		{"data too large", 2, 2, 2*2*4 + 1},
		{"zero width", 0, 2, 0},
		{"zero height", 2, 0, 0},
		{"negative width", -1, 2, 0},
		{"negative height", 2, -1, 0},
	}
	for _, tc := range cases {
		if _, err := creator.NewTextureFromRGBA(tc.w, tc.h, make([]byte, tc.size)); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestUpdateData(t *testing.T) {
	tex := newTestTexture(t, 2, 2)

	data := bytes.Repeat([]byte{0xAB}, 2*2*4)
	if err := tex.UpdateData(data); err != nil {
		t.Fatalf("UpdateData: %v", err)
	}
	if !bytes.Equal(tex.snapshot(), data) {
		t.Fatal("pixels not updated")
	}

	// Mutating the source afterwards must not alias into the texture.
	data[0] = 0
	if tex.snapshot()[0] != 0xAB {
		t.Fatal("texture aliases caller buffer")
	}

	before := tex.snapshot()
	for _, size := range []int{0, 2*2*4 - 1, 2*2*4 + 1} {
		if err := tex.UpdateData(make([]byte, size)); err == nil {
			t.Fatalf("UpdateData with %d bytes: expected error", size)
		}
	}
	if !bytes.Equal(tex.snapshot(), before) {
		t.Fatal("failed UpdateData modified pixels")
	}
}

func TestUpdateRegionTightLayout(t *testing.T) {
	tex := newTestTexture(t, 4, 4)

	// Upload a 2x2 red square at (1,1) with a zero (tightly packed) layout.
	region := image.Rect(1, 1, 3, 3)
	data := bytes.Repeat([]byte{0xFF, 0, 0, 0xFF}, 4)
	if err := tex.UpdateRegion(region, data, ImageDataLayout{}); err != nil {
		t.Fatalf("UpdateRegion: %v", err)
	}

	p := tex.snapshot()
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			off := (y*4 + x) * 4
			wantRed := x >= 1 && x < 3 && y >= 1 && y < 3
			if gotRed := p[off] == 0xFF && p[off+3] == 0xFF; gotRed != wantRed {
				t.Errorf("pixel (%d,%d): red=%v, want %v", x, y, gotRed, wantRed)
			}
		}
	}
}

func TestUpdateRegionStridedLayout(t *testing.T) {
	tex := newTestTexture(t, 4, 4)

	// Source image: 4 columns x 3 rows of distinct pixels, stride 16 bytes,
	// 8-byte header offset. Upload the 2x2 region at source (0,0) into
	// texture position (2,0).
	const stride = 4 * rgbaBytesPerPixel
	data := make([]byte, 8+3*stride)
	for i := range data {
		data[i] = 0xEE // sentinel padding
	}
	pixel := func(x, y int) [4]byte {
		return [4]byte{byte(x), byte(y), 0, 0xFF}
	}
	for y := 0; y < 3; y++ {
		for x := 0; x < 4; x++ {
			px := pixel(x, y)
			copy(data[8+y*stride+x*4:], px[:])
		}
	}

	layout := ImageDataLayout{BytesPerRow: stride, RowsPerImage: 3, Offset: 8}
	// The region maps to the top-left of the source image.
	region := image.Rect(2, 0, 4, 2)
	if err := tex.UpdateRegion(region, data, layout); err != nil {
		t.Fatalf("UpdateRegion: %v", err)
	}
	p := tex.snapshot()
	for dy := 0; dy < 2; dy++ {
		for dx := 0; dx < 2; dx++ {
			off := ((0+dy)*4 + 2 + dx) * 4
			want := pixel(dx, dy)
			if got := p[off : off+4]; !bytes.Equal(got, want[:]) {
				t.Errorf("pixel (%d,%d): got %v, want %v", 2+dx, dy, got, want)
			}
		}
	}
	// Untouched pixels remain zero.
	if p[0] != 0 || p[(3*4+1)*4] != 0 {
		t.Error("pixels outside region were modified")
	}
}

func TestUpdateRegionInvalidLayout(t *testing.T) {
	tex := newTestTexture(t, 4, 4)
	region := image.Rect(0, 0, 2, 2) // 2x2 => 8 bytes per row, 2 rows
	before := tex.snapshot()

	cases := []struct {
		name   string
		region image.Rectangle
		data   []byte
		layout ImageDataLayout
	}{
		{"stride too small", region, make([]byte, 64), ImageDataLayout{BytesPerRow: 7}},
		{"stride one byte short", region, make([]byte, 64), ImageDataLayout{BytesPerRow: 2*4 - 1}},
		{"negative stride", region, make([]byte, 64), ImageDataLayout{BytesPerRow: -8}},
		{"negative offset", region, make([]byte, 64), ImageDataLayout{Offset: -1}},
		{"negative rows per image", region, make([]byte, 64), ImageDataLayout{RowsPerImage: -1}},
		{"rows per image below height", region, make([]byte, 64), ImageDataLayout{RowsPerImage: 1}},
		{"data too small", region, make([]byte, 15), ImageDataLayout{}},
		{"offset past end", region, make([]byte, 16), ImageDataLayout{Offset: 16}},
		{"offset plus rows overflow", region, make([]byte, 24), ImageDataLayout{Offset: 9}},
		{"stride pushes last row out", region, make([]byte, 23), ImageDataLayout{BytesPerRow: 16}},
		{"rows per image pushes end out", region, make([]byte, 16), ImageDataLayout{RowsPerImage: 3}},
		{"huge stride overflow safe", region, make([]byte, 64), ImageDataLayout{BytesPerRow: 1 << 40}},
	}
	for _, tc := range cases {
		if err := tex.UpdateRegion(tc.region, tc.data, tc.layout); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
	if !bytes.Equal(tex.snapshot(), before) {
		t.Fatal("invalid layouts modified pixels")
	}
}

func TestUpdateRegionOutOfBounds(t *testing.T) {
	tex := newTestTexture(t, 4, 4)
	before := tex.snapshot()
	data := make([]byte, 4*4*4)

	cases := []struct {
		name   string
		region image.Rectangle
	}{
		{"exceeds right edge", image.Rect(3, 0, 5, 2)},
		{"exceeds bottom edge", image.Rect(0, 3, 2, 5)},
		{"negative x", image.Rect(-1, 0, 1, 2)},
		{"negative y", image.Rect(0, -1, 2, 1)},
		{"empty width", image.Rect(1, 0, 1, 2)},
		{"empty height", image.Rect(0, 1, 2, 1)},
		{"inverted", image.Rectangle{Min: image.Pt(3, 3), Max: image.Pt(1, 1)}},
		{"zero size at origin", image.Rect(0, 0, 0, 0)},
	}
	for _, tc := range cases {
		if err := tex.UpdateRegion(tc.region, data, ImageDataLayout{}); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
	if !bytes.Equal(tex.snapshot(), before) {
		t.Fatal("out-of-bounds regions modified pixels")
	}
}

func TestUpdateAfterDestroy(t *testing.T) {
	tex := newTestTexture(t, 2, 2)
	tex.Destroy()

	if err := tex.UpdateData(make([]byte, 2*2*4)); !errors.Is(err, ErrTextureDestroyed) {
		t.Errorf("UpdateData after Destroy: got %v, want ErrTextureDestroyed", err)
	}
	if err := tex.UpdateRegion(image.Rect(0, 0, 1, 1), make([]byte, 4), ImageDataLayout{}); !errors.Is(err, ErrTextureDestroyed) {
		t.Errorf("UpdateRegion after Destroy: got %v, want ErrTextureDestroyed", err)
	}
	if got := tex.snapshot(); got != nil {
		t.Errorf("pixels after Destroy: got %d bytes, want nil", len(got))
	}

	// Destroy is idempotent.
	tex.Destroy()
	tex.Destroy()
}

func TestConcurrentDestroyAndUpload(t *testing.T) {
	for i := 0; i < 20; i++ {
		tex := newTestTexture(t, 4, 4)
		full := make([]byte, 4*4*4)
		region := image.Rect(0, 0, 2, 2)
		part := make([]byte, 2*2*4)

		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 50; j++ {
					// Errors are fine (destroy may win); panics or data
					// races are not.
					_ = tex.UpdateData(full)
					_ = tex.UpdateRegion(region, part, ImageDataLayout{})
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tex.Destroy()
			tex.Destroy() // idempotent even under concurrency
		}()
		wg.Wait()

		// After everything settles, the texture is destroyed: further
		// uploads must fail and no pixels may exist.
		if err := tex.UpdateData(full); !errors.Is(err, ErrTextureDestroyed) {
			t.Fatalf("iteration %d: UpdateData after Destroy: %v", i, err)
		}
		if err := tex.UpdateRegion(region, part, ImageDataLayout{}); !errors.Is(err, ErrTextureDestroyed) {
			t.Fatalf("iteration %d: UpdateRegion after Destroy: %v", i, err)
		}
		if got := tex.snapshot(); got != nil {
			t.Fatalf("iteration %d: pixels after Destroy: %d bytes", i, len(got))
		}
	}
}
