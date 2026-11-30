package main

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"
)

// renderTile decodes a 16-byte 2BPP Game Boy tile into an 8x8 RGBA image.
// Colour id 0 (lightest) renders white and id 3 (darkest) black, matching the
// grayscale DMG convention.
func renderTile(tile []byte) (*image.RGBA, error) {
	if len(tile) != rangeLength {
		return nil, fmt.Errorf("cannot render tile: expected %d bytes, got %d", rangeLength, len(tile))
	}

	img := image.NewRGBA(image.Rect(0, 0, width, height))

	for y := 0; y < height; y++ {
		lowPlane := tile[2*y]
		highPlane := tile[2*y+1]

		for x := 0; x < width; x++ {
			bit := uint(7 - x)
			low := (lowPlane >> bit) & 0x01
			high := (highPlane >> bit) & 0x01
			colorID := int((high << 1) | low)
			shade := uint8(255 * (3 - colorID) / 3)
			img.SetRGBA(x, y, color.RGBA{R: shade, G: shade, B: shade, A: 255})
		}
	}

	return img, nil
}

// outputPathFor builds the unique, deterministic output path for a ROM offset.
// The user-supplied --output value is a prefix: its trailing .png extension is
// replaced by a fixed-width hexadecimal offset suffix, so distinct ROM offsets
// can never share a file name and runs with different output directories
// produce identical file sets and per-file content.
func outputPathFor(outputPrefix string, offset int) string {
	base := strings.TrimSuffix(outputPrefix, ".png")

	return fmt.Sprintf("%s_%08X.png", base, offset)
}

// processTile renders the tile located at offset in the ROM and publishes it
// atomically. The slice expression is guarded so a match near the end of the
// ROM can never read out of bounds.
func processTile(outputPrefix string, offset int, rom []byte) error {
	if offset < 0 || offset+rangeLength > len(rom) {
		return fmt.Errorf("ROM offset 0x%X is out of range for a %d-byte tile (ROM size %d bytes)",
			offset, rangeLength, len(rom))
	}

	tile := rom[offset : offset+rangeLength]

	img, err := renderTile(tile)
	if err != nil {
		return err
	}

	finalPath := outputPathFor(outputPrefix, offset)
	if err := writePNGAtomic(finalPath, img); err != nil {
		return err
	}

	fmt.Printf("tile at ROM offset 0x%08X written to %s\n", offset, filepath.Base(finalPath))

	return nil
}
