package main

import (
	"bytes"
	"fmt"
	"image"
)

// shiftResult holds everything a single horizontal-shift scan contributes.
type shiftResult struct {
	shift   int
	offsets []int // ROM byte offsets, sorted ascending and deduplicated
	missing int   // screenshot tiles not present anywhere in the ROM
	err     error // populated only when a parallel worker failed
}

// scanShift slices the screenshot on the 8x8 tile grid after discarding the
// first shiftX columns. Tiles are deduplicated by pixel equivalence under
// horizontal/vertical flips before being encoded and located in the ROM.
func scanShift(img image.Image, rom []byte, shiftX int) (shiftResult, error) {
	if shiftX < 0 || shiftX > maxShiftX {
		return shiftResult{}, fmt.Errorf("internal error: shift %d outside 0..%d", shiftX, maxShiftX)
	}

	bounds := img.Bounds()
	usableWidth := bounds.Dx() - shiftX
	cols := usableWidth / width // last, incomplete column group is dropped
	rows := bounds.Dy() / height

	// Key: canonical 2BPP bytes; value: any concrete encoding of the tile
	// (all four orientations map to the same ROM region anyway).
	unique := make(map[string][]byte)

	for row := 0; row < rows; row++ {
		for col := 0; col < cols; col++ {
			originX := bounds.Min.X + shiftX + col*width
			originY := bounds.Min.Y + row*height
			tile := encodeTile(img, originX, originY)
			unique[string(canonicalTile(tile))] = tile
		}
	}

	offsetSet := make(map[int]struct{})
	missing := 0

	// Map iteration order is randomised in Go; sort the keys so that scan
	// results do not depend on map layout.
	canonicalKeys := make([][]byte, 0, len(unique))
	for key := range unique {
		canonicalKeys = append(canonicalKeys, []byte(key))
	}

	sortByteSlices(canonicalKeys)

	for _, key := range canonicalKeys {
		offset, found := findEquivalentInROM(rom, key)
		if !found {
			missing++
			continue
		}

		offsetSet[offset] = struct{}{}
	}

	offsets := make([]int, 0, len(offsetSet))
	for offset := range offsetSet {
		offsets = append(offsets, offset)
	}
	sortInts(offsets)

	return shiftResult{shift: shiftX, offsets: offsets, missing: missing}, nil
}

// findEquivalentInROM locates a tile allowing for horizontal/vertical flips:
// every orientation reachable from tile is searched for, in a fixed order, and
// the smallest ROM offset among the matches is returned. This mirrors the
// pixel-equivalence rule used for deduplication.
func findEquivalentInROM(rom, tile []byte) (offset int, found bool) {
	horizontal := flipTileHorizontal(tile)
	vertical := flipTileVertical(tile)
	orientations := [][]byte{tile, horizontal, vertical, flipTileHorizontal(vertical)}

	best := 0

	for _, orientation := range orientations {
		candidate, ok := findInROM(rom, orientation)
		if !ok {
			continue
		}

		if !found || candidate < best {
			best = candidate
			found = true
		}
	}

	return best, found
}

// findInROM returns the byte offset of the first exact occurrence of tile in
// the ROM, or found == false. The scan never reads past the end of the ROM:
// a ROM shorter than one tile simply contains no match.
func findInROM(rom, tile []byte) (offset int, found bool) {
	if len(rom) < len(tile) {
		return 0, false
	}

	last := len(rom) - len(tile)
	for i := 0; i <= last; i++ {
		if bytes.Equal(rom[i:i+len(tile)], tile) {
			return i, true
		}
	}

	return 0, false
}

// mergeOffsets collapses the per-shift results into the global set of ROM
// byte offsets. One ROM offset maps to exactly one output file regardless of
// how many shifts or screenshot tiles pointed at it.
func mergeOffsets(results []shiftResult) []int {
	set := make(map[int]struct{})
	for _, result := range results {
		for _, offset := range result.offsets {
			set[offset] = struct{}{}
		}
	}

	merged := make([]int, 0, len(set))
	for offset := range set {
		merged = append(merged, offset)
	}
	sortInts(merged)

	return merged
}

// sortByteSlices sorts a slice of byte slices lexicographically in place.
func sortByteSlices(s [][]byte) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && compareBytes(s[j], s[j-1]) < 0; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// sortInts sorts a slice of ints in place in ascending order.
func sortInts(s []int) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
