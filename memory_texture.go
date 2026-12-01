// Copyright 2026 The gogpu Authors
// SPDX-License-Identifier: MIT

package gpucontext

import (
	"errors"
	"fmt"
	"image"
	"sync"
)

// rgbaBytesPerPixel is the number of bytes per pixel in RGBA textures.
const rgbaBytesPerPixel = 4

// ErrTextureDestroyed is returned by MemoryTexture.UpdateData and
// MemoryTexture.UpdateRegion after MemoryTexture.Destroy has been called.
var ErrTextureDestroyed = errors.New("gpucontext: texture has been destroyed")

// MemoryTexture is a CPU-backed reference implementation of Texture,
// TextureUpdater and TextureRegionUpdater.
//
// It stores pixels in a tightly packed RGBA buffer (width * height * 4 bytes)
// and mirrors the upload and validation semantics expected from GPU-backed
// implementations, which makes it useful for tests, headless rendering and
// as executable documentation of the texture interfaces.
//
// All methods are safe for concurrent use. Once Destroy has been called,
// UpdateData and UpdateRegion return ErrTextureDestroyed and no pixel write
// takes effect; Destroy itself is idempotent.
type MemoryTexture struct {
	mu        sync.Mutex
	width     int
	height    int
	pixels    []byte // width * height * rgbaBytesPerPixel, nil after Destroy
	destroyed bool
}

// Compile-time interface checks.
var (
	_ Texture              = (*MemoryTexture)(nil)
	_ TextureUpdater       = (*MemoryTexture)(nil)
	_ TextureRegionUpdater = (*MemoryTexture)(nil)
	_ TextureCreator       = MemoryTextureCreator{}
)

// NewMemoryTexture creates a MemoryTexture from RGBA pixel data.
// The data must be exactly width * height * 4 bytes and is copied, so the
// caller may reuse or mutate the source buffer afterwards.
//
// Returns an error if width or height is not positive, or if the data size
// does not match width * height * 4.
func NewMemoryTexture(width, height int, data []byte) (*MemoryTexture, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("gpucontext: invalid texture size %dx%d", width, height)
	}
	if want := width * height * rgbaBytesPerPixel; len(data) != want {
		return nil, fmt.Errorf("gpucontext: RGBA data size %d does not match %d * %d * %d = %d",
			len(data), width, height, rgbaBytesPerPixel, want)
	}
	pixels := make([]byte, len(data))
	copy(pixels, data)
	return &MemoryTexture{width: width, height: height, pixels: pixels}, nil
}

// Width returns the texture width in pixels.
func (t *MemoryTexture) Width() int { return t.width }

// Height returns the texture height in pixels.
func (t *MemoryTexture) Height() int { return t.height }

// Destroy releases the texture's pixel storage. It is idempotent and safe to
// call from any goroutine. After Destroy returns, no concurrent or later
// UpdateData/UpdateRegion call can write pixels: any upload that lost the
// race observes ErrTextureDestroyed instead.
func (t *MemoryTexture) Destroy() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.destroyed = true
	t.pixels = nil
}

// UpdateData replaces the entire texture contents.
// Data must be exactly width * height * 4 bytes (RGBA).
//
// Returns ErrTextureDestroyed if the texture has been destroyed, or an error
// if the data size is invalid. On error the texture is left unchanged.
func (t *MemoryTexture) UpdateData(data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.destroyed {
		return ErrTextureDestroyed
	}
	if want := t.width * t.height * rgbaBytesPerPixel; len(data) != want {
		return fmt.Errorf("gpucontext: UpdateData: data size %d does not match %d * %d * %d = %d",
			len(data), t.width, t.height, rgbaBytesPerPixel, want)
	}
	copy(t.pixels, data)
	return nil
}

// UpdateRegion uploads pixel data to a sub-rectangle of the texture.
//
// The layout is validated in full before any byte is read or written:
//
//   - region must be non-empty and lie entirely within the texture bounds;
//   - layout.Offset, layout.BytesPerRow and layout.RowsPerImage must not be
//     negative;
//   - a zero BytesPerRow means tightly packed rows (region width * 4);
//     a non-zero BytesPerRow must be at least region width * 4;
//   - a zero RowsPerImage defaults to the region height; a non-zero
//     RowsPerImage must be at least the region height;
//   - the last byte derived from Offset, BytesPerRow and RowsPerImage must
//     lie within data.
//
// If any condition fails, an error is returned and the texture is left
// unchanged. Returns ErrTextureDestroyed if the texture has been destroyed.
func (t *MemoryTexture) UpdateRegion(region image.Rectangle, data []byte, layout ImageDataLayout) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.destroyed {
		return ErrTextureDestroyed
	}
	bytesPerRow, err := t.validateRegionLayout(region, data, layout)
	if err != nil {
		return err
	}

	w, h := region.Dx(), region.Dy()
	rowBytes := w * rgbaBytesPerPixel
	for row := 0; row < h; row++ {
		src := layout.Offset + row*bytesPerRow
		dst := ((region.Min.Y+row)*t.width + region.Min.X) * rgbaBytesPerPixel
		copy(t.pixels[dst:dst+rowBytes], data[src:src+rowBytes])
	}
	return nil
}

// validateRegionLayout checks the region, layout and data size for
// consistency and returns the resolved (non-zero) bytes-per-row stride.
// It performs no reads from data and no writes to the texture.
func (t *MemoryTexture) validateRegionLayout(region image.Rectangle, data []byte, layout ImageDataLayout) (int, error) {
	w, h := region.Dx(), region.Dy()
	if w <= 0 || h <= 0 {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: region %v is empty", region)
	}
	if region.Min.X < 0 || region.Min.Y < 0 || region.Max.X > t.width || region.Max.Y > t.height {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: region %v exceeds texture bounds %dx%d",
			region, t.width, t.height)
	}
	if layout.Offset < 0 {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: negative Offset %d", layout.Offset)
	}
	if layout.BytesPerRow < 0 {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: negative BytesPerRow %d", layout.BytesPerRow)
	}
	if layout.RowsPerImage < 0 {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: negative RowsPerImage %d", layout.RowsPerImage)
	}

	rowBytes := w * rgbaBytesPerPixel
	bytesPerRow := layout.BytesPerRow
	if bytesPerRow == 0 {
		bytesPerRow = rowBytes
	} else if bytesPerRow < rowBytes {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: BytesPerRow %d is smaller than region row width %d",
			bytesPerRow, rowBytes)
	}

	rowsPerImage := layout.RowsPerImage
	if rowsPerImage == 0 {
		rowsPerImage = h
	} else if rowsPerImage < h {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: RowsPerImage %d is smaller than region height %d",
			rowsPerImage, h)
	}

	// Exclusive end of the last byte the layout describes, computed in
	// int64 so hostile strides cannot overflow the check.
	end := int64(layout.Offset) + int64(rowsPerImage-1)*int64(bytesPerRow) + int64(rowBytes)
	if end > int64(len(data)) {
		return 0, fmt.Errorf("gpucontext: UpdateRegion: layout requires %d bytes, data has %d",
			end, len(data))
	}
	return bytesPerRow, nil
}

// MemoryTextureCreator creates CPU-backed MemoryTexture values.
// It implements TextureCreator with no GPU dependency.
type MemoryTextureCreator struct{}

// NewTextureFromRGBA creates a MemoryTexture from RGBA pixel data.
// The data must be exactly width * height * 4 bytes (RGBA, 8 bits per
// channel); otherwise an error is returned.
func (MemoryTextureCreator) NewTextureFromRGBA(width, height int, data []byte) (Texture, error) {
	return NewMemoryTexture(width, height, data)
}
