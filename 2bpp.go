package main

import (
	"image"
)

// pixelAt returns the 8-bit R,G,B components of a pixel regardless of the
// concrete raster type backing the image.
func pixelAt(img image.Image, x, y int) (r, g, b uint8) {
	cr, cg, cb, _ := img.At(x, y).RGBA()
	// color.Color.RGBA() returns 16-bit values; take the high byte.
	return uint8(cr >> 8), uint8(cg >> 8), uint8(cb >> 8)
}

// quantizeDMG maps an arbitrary pixel to the closest of the four DMG/BGB
// palette entries and returns the Game Boy 2-bit colour id:
//
//	0 = lightest, 1 = light, 2 = dark, 3 = darkest.
func quantizeDMG(r, g, b uint8) uint8 {
	best := byte(0)
	bestDist := -1

	for i := range Palettes[PaletteBGB] {
		pr, pg, pb := Palettes[PaletteBGB][i][0], Palettes[PaletteBGB][i][1], Palettes[PaletteBGB][i][2]
		dr := int(r) - int(pr)
		dg := int(g) - int(pg)
		db := int(b) - int(pb)
		dist := dr*dr + dg*dg + db*db

		if bestDist < 0 || dist < bestDist {
			bestDist = dist
			best = byte(i)
		}
	}

	return best
}

// encodeTile converts an 8x8 pixel region starting at (originX, originY) into
// the 16-byte 2BPP sequence the Game Boy hardware uses: for every row, a low
// bit-plane byte followed by a high bit-plane byte, MSB holding the leftmost
// pixel.
func encodeTile(img image.Image, originX, originY int) []byte {
	tile := make([]byte, rangeLength)

	for y := 0; y < height; y++ {
		var lowPlane, highPlane uint8

		for x := 0; x < width; x++ {
			r, g, b := pixelAt(img, originX+x, originY+y)
			colorID := quantizeDMG(r, g, b)

			bit := uint(7 - x)
			lowPlane |= (colorID & 0x01) << bit
			highPlane |= ((colorID >> 1) & 0x01) << bit
		}

		tile[2*y] = lowPlane
		tile[2*y+1] = highPlane
	}

	return tile
}

// flipTileHorizontal returns the horizontally mirrored 2BPP tile. Mirrored
// rows are produced by reversing the bit order of both plane bytes.
func flipTileHorizontal(tile []byte) []byte {
	out := make([]byte, len(tile))
	for y := 0; y < height; y++ {
		out[2*y] = reverseBits(tile[2*y])
		out[2*y+1] = reverseBits(tile[2*y+1])
	}

	return out
}

// flipTileVertical returns the vertically mirrored 2BPP tile by swapping the
// order of the row pairs.
func flipTileVertical(tile []byte) []byte {
	out := make([]byte, len(tile))
	for y := 0; y < height; y++ {
		src := 2 * (height - 1 - y)
		dst := 2 * y
		out[dst] = tile[src]
		out[dst+1] = tile[src+1]
	}

	return out
}

// canonicalTile returns the lexicographically smallest encoding among the
// four orientations reachable through horizontal/vertical flips. Two tiles that
// are pixel-equivalent under flips therefore share the same canonical bytes,
// which gives deterministic, order-independent deduplication.
func canonicalTile(tile []byte) []byte {
	orientations := make([][]byte, 0, 4)

	cur := append([]byte(nil), tile...)
	orientations = append(orientations, cur)
	orientations = append(orientations, flipTileHorizontal(cur))
	vertical := flipTileVertical(cur)
	orientations = append(orientations, vertical)
	orientations = append(orientations, flipTileHorizontal(vertical))

	best := orientations[0]
	for _, candidate := range orientations[1:] {
		if compareBytes(candidate, best) < 0 {
			best = candidate
		}
	}

	return best
}

// reverseBits reverses the order of the eight bits in b.
func reverseBits(b uint8) uint8 {
	b = (b&0xF0)>>4 | (b&0x0F)<<4
	b = (b&0xCC)>>2 | (b&0x33)<<2
	b = (b&0xAA)>>1 | (b&0x55)<<1

	return b
}

// compareBytes is bytes.Compare without the extra import in callers: it
// returns -1, 0 or 1 for a < b, a == b and a > b respectively.
func compareBytes(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}

	for i := 0; i < n; i++ {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}

	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}
