package main

import (
	"fmt"
	"image"
)

const (
	PaletteBGB = 2
)

const (
	lightest = byte(iota)
	light
	dark
	darkest
)

// Palettes is a mapping from colour palettes to their colour values
// to be used by the emulator.
var Palettes = [][][]byte{
	// PaletteGreyscale
	{
		{0xFF, 0xFF, 0xFF},
		{0xCC, 0xCC, 0xCC},
		{0x77, 0x77, 0x77},
		{0x00, 0x00, 0x00},
	},
	// PaletteOriginal
	{
		{0x9B, 0xBC, 0x0F},
		{0x8B, 0xAC, 0x0F},
		{0x30, 0x62, 0x30},
		{0x0F, 0x38, 0x0F},
	},
	// PaletteBGB
	{
		{0xE0, 0xF8, 0xD0}, // lightest (#E0F8D0)
		{0x88, 0xC0, 0x70}, // light (#88C070)
		{0x34, 0x68, 0x56}, // dark (#346856)
		{0x08, 0x18, 0x20}, // darkest (#081820)
	},
}

// validateImageModel makes sure the decoded screenshot is one of the 8-bit
// raster models produced by a PNG of a DMG screenshot. Decoded images never
// carry a color.Model that is safe to compare with "==" (modelFunc values are
// incomparable func values on some Go releases), so the concrete image type is
// checked instead.
func validateImageModel(img image.Image) error {
	switch img.(type) {
	case *image.RGBA, *image.NRGBA, *image.Gray, *image.Paletted:
		return nil
	default:
		return fmt.Errorf("unsupported image color model %T; provide a 160x144 PNG screenshot using the DMG palette", img)
	}
}

// validateScreenshotGeometry enforces the native Game Boy resolution.
func validateScreenshotGeometry(img image.Image) error {
	b := img.Bounds()
	if b.Dx() != gbScreenXRes || b.Dy() != gbScreenYRes {
		return fmt.Errorf("screenshot must be %dx%d pixels, got %dx%d",
			gbScreenXRes, gbScreenYRes, b.Dx(), b.Dy())
	}

	return validateImageModel(img)
}
