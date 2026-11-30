package main

// Game Boy DMG screen geometry and 2BPP tile geometry.
const (
	width        = 8
	height       = 8
	rangeLength  = 16 // one 8x8 2BPP tile is exactly 16 bytes
	gbScreenXRes = 160
	gbScreenYRes = 144
	tilesPerRow  = gbScreenXRes / width
	tilesPerCol  = gbScreenYRes / height
	maxShiftX    = 7
)
