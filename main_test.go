package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- test fixtures -------------------------------------------------------

// dmgColors are the BGB DMG palette colours in colour-id order (0=lightest).
var dmgColors = [4]color.RGBA{
	{R: 0xE0, G: 0xF8, B: 0xD0, A: 0xFF},
	{R: 0x88, G: 0xC0, B: 0x70, A: 0xFF},
	{R: 0x34, G: 0x68, B: 0x56, A: 0xFF},
	{R: 0x08, G: 0x18, B: 0x20, A: 0xFF},
}

// newScreen builds a 160x144 RGBA screenshot filled with colour id 0.
func newScreen() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, gbScreenXRes, gbScreenYRes))
	fill(img, 0, 0, gbScreenXRes, gbScreenYRes, 0)

	return img
}

// fill paints an 8-aligned rectangle with a single DMG colour id.
func fill(img *image.RGBA, x, y, w, h int, colorID byte) {
	c := dmgColors[colorID]
	for py := y; py < y+h; py++ {
		for px := x; px < x+w; px++ {
			img.SetRGBA(px, py, c)
		}
	}
}

// placeTile stamps a 2BPP tile (rendered through renderTile) onto the screen
// at tile-grid coordinates.
func placeTile(img *image.RGBA, tile []byte, col, row int) {
	rendered, err := renderTile(tile)
	if err != nil {
		panic(err)
	}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(col*width+x, row*height+y, rendered.RGBAAt(x, y))
		}
	}
}

// syntheticTile builds a distinctive 2BPP tile whose pixels encode the given
// colour id pattern (row-major, 64 entries).
func syntheticTile(ids [64]byte) []byte {
	tile := make([]byte, rangeLength)
	for y := 0; y < height; y++ {
		var low, high uint8
		for x := 0; x < width; x++ {
			id := ids[y*width+x]
			bit := uint(7 - x)
			low |= (id & 1) << bit
			high |= ((id >> 1) & 1) << bit
		}
		tile[2*y] = low
		tile[2*y+1] = high
	}

	return tile
}

// flatTile returns a tile filled with a single colour id.
func flatTile(colorID byte) []byte {
	var ids [64]byte
	for i := range ids {
		ids[i] = colorID
	}

	return syntheticTile(ids)
}

func writePNG(t *testing.T, path string, img image.Image) {
	t.Helper()
	if err := writePNGAtomic(path, img); err != nil {
		t.Fatalf("writePNGAtomic(%q): %v", path, err)
	}
}

// buildROM concatenates the given tiles with padding between them and returns
// the ROM together with the offset at which each tile starts. The padding is
// 0xAA so an all-zero tile can never match it.
func buildROM(tiles ...[]byte) ([]byte, []int) {
	var rom []byte
	offsets := make([]int, len(tiles))

	for i, tile := range tiles {
		offsets[i] = len(rom)
		rom = append(rom, tile...)
		padding := make([]byte, 32)
		for j := range padding {
			padding[j] = 0xAA
		}
		rom = append(rom, padding...)
	}

	return rom, offsets
}

func containsInt(haystack []int, needle int) bool {
	for _, v := range haystack {
		if v == needle {
			return true
		}
	}

	return false
}

// listOutputs returns the names of regular .png files in dir, sorted.
func listOutputs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".png") {
			names = append(names, entry.Name())
		}
	}

	return names
}

// --- encoding / palette tests --------------------------------------------

func TestEncodeTileRoundTripsDMGColors(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, dmgColors[(x+y)%4])
		}
	}

	encoded := encodeTile(img, 0, 0)
	if len(encoded) != rangeLength {
		t.Fatalf("encoded tile length = %d, want %d", len(encoded), rangeLength)
	}

	rendered, err := renderTile(encoded)
	if err != nil {
		t.Fatalf("renderTile: %v", err)
	}

	// renderTile maps color id -> grayscale; verify structure via a second
	// encode so the color ids survive the round trip.
	reEncoded := encodeTile(rendered, 0, 0)
	if !bytes.Equal(encoded, reEncoded) {
		t.Fatalf("round trip mismatch:\n got % X\nwant % X", reEncoded, encoded)
	}
}

func TestQuantizeNearestPaletteColor(t *testing.T) {
	cases := []struct {
		r, g, b uint8
		want    byte
	}{
		{0xE0, 0xF8, 0xD0, lightest},
		{0x88, 0xC0, 0x70, light},
		{0x34, 0x68, 0x56, dark},
		{0x08, 0x18, 0x20, darkest},
		// classic grayscale DMG values map onto the same four color ids.
		{255, 255, 255, lightest},
		{170, 170, 170, light},
		{85, 85, 85, dark},
		{0, 0, 0, darkest},
	}

	for _, tc := range cases {
		if got := quantizeDMG(tc.r, tc.g, tc.b); got != tc.want {
			t.Errorf("quantizeDMG(%d,%d,%d) = %d, want %d", tc.r, tc.g, tc.b, got, tc.want)
		}
	}
}

// --- flip equivalence / canonicalization ---------------------------------

func TestCanonicalTileCollapsesFlipEquivalence(t *testing.T) {
	base := syntheticTile([64]byte{
		0, 0, 1, 1, 2, 2, 3, 3,
		0, 1, 1, 2, 2, 3, 3, 0,
		1, 1, 2, 2, 3, 3, 0, 0,
		1, 2, 2, 3, 3, 0, 0, 1,
		2, 2, 3, 3, 0, 0, 1, 1,
		2, 3, 3, 0, 0, 1, 1, 2,
		3, 3, 0, 0, 1, 1, 2, 2,
		3, 0, 0, 1, 1, 2, 2, 3,
	})

	variants := [][]byte{
		base,
		flipTileHorizontal(base),
		flipTileVertical(base),
		flipTileHorizontal(flipTileVertical(base)),
	}

	canonical := canonicalTile(base)
	for i, variant := range variants {
		if got := canonicalTile(variant); !bytes.Equal(got, canonical) {
			t.Fatalf("orientation %d canonicalized to % X, want % X", i, got, canonical)
		}
	}

	// An actually different tile must canonicalize differently.
	other := flatTile(3)
	if bytes.Equal(canonicalTile(other), canonical) {
		t.Fatal("distinct tiles share canonical encoding")
	}
}

func TestReverseBits(t *testing.T) {
	cases := map[uint8]uint8{0x00: 0x00, 0xFF: 0xFF, 0x01: 0x80, 0x80: 0x01, 0x0F: 0xF0, 0x5A: 0x5A}
	for in, want := range cases {
		if got := reverseBits(in); got != want {
			t.Errorf("reverseBits(%08b) = %08b, want %08b", in, got, want)
		}
	}
}

// --- shift scanning -------------------------------------------------------

func TestScanShiftAppliesHorizontalOffset(t *testing.T) {
	// Symmetric marker: a dark frame with an id-2 inner ring and id-1 core.
	// Symmetric under both flips, and distinct from the flat id-0 background.
	var markerIDs [64]byte
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			switch {
			case x == 0 || x == 7 || y == 0 || y == 7:
				markerIDs[y*width+x] = 3
			case x == 1 || x == 6 || y == 1 || y == 6:
				markerIDs[y*width+x] = 2
			default:
				markerIDs[y*width+x] = 1
			}
		}
	}
	marker := syntheticTile(markerIDs)
	rom, offsets := buildROM(marker)

	// Marker at screen grid column 4 (pixels 32..39).
	screen := newScreen()
	placeTile(screen, marker, 4, 10)

	result0, err := scanShift(screen, rom, 0)
	if err != nil {
		t.Fatalf("scanShift(0): %v", err)
	}
	if len(result0.offsets) != 1 || result0.offsets[0] != offsets[0] {
		t.Fatalf("shift 0 offsets = %v, want [%d]", result0.offsets, offsets[0])
	}

	// Shift 5 realigns the grid; the marker at 32..39 is split between the
	// shifted cells 29..36 and 37..44, so no intact cell may match it. This
	// proves the shift actually changes which pixels form each tile.
	result5Clipped, err := scanShift(screen, rom, 5)
	if err != nil {
		t.Fatalf("scanShift(5) clipped: %v", err)
	}
	if containsInt(result5Clipped.offsets, offsets[0]) {
		t.Fatalf("clipped marker must not match at shift 5, offsets = %v", result5Clipped.offsets)
	}

	// Place the marker at pixels 29..36: exactly one intact shifted-grid cell
	// (shifted column 3) under shift 5, so it must be located there.
	aligned := newScreen()
	rendered, err := renderTile(marker)
	if err != nil {
		t.Fatal(err)
	}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			aligned.SetRGBA(29+x, 80+y, rendered.RGBAAt(x, y))
		}
	}
	result5, err := scanShift(aligned, rom, 5)
	if err != nil {
		t.Fatalf("scanShift(5) aligned: %v", err)
	}
	if len(result5.offsets) != 1 || result5.offsets[0] != offsets[0] {
		t.Fatalf("shift 5 offsets = %v, want [%d]", result5.offsets, offsets[0])
	}

	// A tile sitting in the partially covered final column at shift 7 must be
	// dropped rather than read out of bounds.
	screenEdge := newScreen()
	placeTile(screenEdge, marker, 19, 0) // pixels 152..159
	result7, err := scanShift(screenEdge, rom, 7)
	if err != nil {
		t.Fatalf("scanShift(7): %v", err)
	}
	if containsInt(result7.offsets, offsets[0]) {
		t.Fatal("edge tile should be excluded at shift 7 but was reported")
	}
}
func TestScanShiftDedupesFlipsAndRepeats(t *testing.T) {
	base := syntheticTile([64]byte{
		3, 3, 0, 0, 0, 0, 0, 0,
		3, 3, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
	})
	flipped := flipTileHorizontal(base)
	rom, offsets := buildROM(base) // one ROM region serves all orientations

	screen := newScreen()
	placeTile(screen, base, 0, 0)
	placeTile(screen, base, 1, 0)    // exact repeat
	placeTile(screen, flipped, 2, 0) // flip-equivalent

	result, err := scanShift(screen, rom, 0)
	if err != nil {
		t.Fatalf("scanShift: %v", err)
	}
	if len(result.offsets) != 1 || result.offsets[0] != offsets[0] {
		t.Fatalf("offsets = %v, want single offset %d", result.offsets, offsets[0])
	}
}

func TestScanShiftReportsMissingTiles(t *testing.T) {
	tile := flatTile(3)

	// Fill the screen with a distinctive checker background so no other 8x8
	// region accidentally matches the flat white tile stored in the ROM.
	screen := newScreen()
	var checker [64]byte
	for i := range checker {
		if (i/8+i%8)%2 == 0 {
			checker[i] = 2
		} else {
			checker[i] = 1
		}
	}
	background := syntheticTile(checker)
	for row := 0; row < tilesPerCol; row++ {
		for col := 0; col < tilesPerRow; col++ {
			placeTile(screen, background, col, row)
		}
	}
	placeTile(screen, tile, 0, 0)

	// ROM contains only a flat white tile; neither the black tile nor the
	// checker background can match it (0xAA padding cannot match either).
	rom, _ := buildROM(flatTile(0))
	result, err := scanShift(screen, rom, 0)
	if err != nil {
		t.Fatalf("scanShift: %v", err)
	}
	if len(result.offsets) != 0 {
		t.Fatalf("offsets = %v, want none", result.offsets)
	}
	if result.missing == 0 {
		t.Fatal("expected missing count > 0 for tile absent from ROM")
	}
}

// --- ROM boundary safety --------------------------------------------------

func TestFindInROMNeverReadsOutOfBounds(t *testing.T) {
	tile := flatTile(2)

	// ROM exactly one tile long: match at offset 0.
	if offset, found := findInROM(append([]byte(nil), tile...), tile); !found || offset != 0 {
		t.Fatalf("exact-size ROM: found=%v offset=%d", found, offset)
	}

	// ROM one byte shorter: no match, no panic.
	if _, found := findInROM(tile[:rangeLength-1], tile); found {
		t.Fatal("short ROM must not match a full tile")
	}

	// Match placed in the final tile-sized window must be returned without an
	// out-of-bounds read.
	rom := append(make([]byte, 48), tile...)
	want := len(rom) - rangeLength
	offset, found := findInROM(rom, tile)
	if !found || offset != want {
		t.Fatalf("tail match: found=%v offset=%d, want %d", found, offset, want)
	}

	// Empty ROM.
	if _, found := findInROM(nil, tile); found {
		t.Fatal("empty ROM must not match")
	}
}

// --- merging --------------------------------------------------------------

func TestMergeOffsetsIsSetBasedAndSorted(t *testing.T) {
	results := []shiftResult{
		{shift: 0, offsets: []int{0x40, 0x10, 0x40}},
		{shift: 3, offsets: []int{0x10, 0x20}},
		{shift: 7, offsets: nil},
	}
	got := mergeOffsets(results)
	want := []int{0x10, 0x20, 0x40}
	if len(got) != len(want) {
		t.Fatalf("merged = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("merged = %v, want %v", got, want)
		}
	}
}

// --- output naming --------------------------------------------------------

func TestOutputPathFor(t *testing.T) {
	cases := map[string]struct {
		prefix string
		offset int
		want   string
	}{
		"default":   {"out.png", 0x12AB, "out_000012AB.png"},
		"nested":    {filepath.Join("dir", "extract.png"), 0, filepath.Join("dir", "extract_00000000.png")},
		"no suffix": {"extract", 15, "extract_0000000F.png"},
	}
	for name, tc := range cases {
		if got := outputPathFor(tc.prefix, tc.offset); got != tc.want {
			t.Errorf("%s: outputPathFor = %q, want %q", name, got, tc.want)
		}
	}

	// Distinct offsets must never collide.
	a := outputPathFor("out.png", 1)
	b := outputPathFor("out.png", 2)
	if a == b {
		t.Fatal("distinct offsets produced identical file names")
	}
}

// --- end-to-end determinism ----------------------------------------------

func buildEndToEndFixture(t *testing.T) (image.Image, []byte, []int) {
	t.Helper()

	t1 := syntheticTile([64]byte{
		3, 0, 0, 0, 0, 0, 0, 3,
		0, 3, 0, 0, 0, 0, 3, 0,
		0, 0, 3, 0, 0, 3, 0, 0,
		0, 0, 0, 3, 3, 0, 0, 0,
		0, 0, 0, 3, 3, 0, 0, 0,
		0, 0, 3, 0, 0, 3, 0, 0,
		0, 3, 0, 0, 0, 0, 3, 0,
		3, 0, 0, 0, 0, 0, 0, 3,
	})
	t2 := syntheticTile([64]byte{
		1, 1, 1, 1, 1, 1, 1, 1,
		1, 2, 2, 2, 2, 2, 2, 1,
		1, 2, 3, 3, 3, 3, 2, 1,
		1, 2, 3, 0, 0, 3, 2, 1,
		1, 2, 3, 0, 0, 3, 2, 1,
		1, 2, 3, 3, 3, 3, 2, 1,
		1, 2, 2, 2, 2, 2, 2, 1,
		1, 1, 1, 1, 1, 1, 1, 1,
	})

	rom, offsets := buildROM(t1, t2)
	screen := newScreen()
	placeTile(screen, t1, 2, 3)
	placeTile(screen, flipTileVertical(t1), 7, 9) // same ROM region as t1
	placeTile(screen, t2, 12, 15)
	placeTile(screen, flipTileHorizontal(t2), 4, 1) // same ROM region as t2

	return screen, rom, offsets
}

func runPipelineToDir(t *testing.T, img image.Image, rom []byte, dir, prefix string, parallel bool) []string {
	t.Helper()

	output := filepath.Join(dir, prefix)
	if _, err := prepareOutputDirectory(output); err != nil {
		t.Fatalf("prepareOutputDirectory: %v", err)
	}

	results, err := runScans(img, rom, pipelineConfig{parallel: parallel})
	if err != nil {
		t.Fatalf("runScans: %v", err)
	}
	offsets := mergeOffsets(results)
	for _, offset := range offsets {
		if err := processTile(output, offset, rom); err != nil {
			t.Fatalf("processTile(%d): %v", offset, err)
		}
	}

	return listOutputs(t, dir)
}

func fileMD5s(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	sums := make(map[string][]byte)
	for _, name := range listOutputs(t, dir) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		sums[name] = data
	}

	return sums
}

func TestSerialAndParallelProduceIdenticalOutput(t *testing.T) {
	img, rom, offsets := buildEndToEndFixture(t)

	dirSerial := t.TempDir()
	dirParallel := t.TempDir()

	namesSerial := runPipelineToDir(t, img, rom, dirSerial, "out.png", false)
	namesParallel := runPipelineToDir(t, img, rom, dirParallel, "out.png", true)

	if len(namesSerial) != len(namesParallel) {
		t.Fatalf("file count differs: serial=%v parallel=%v", namesSerial, namesParallel)
	}
	for i := range namesSerial {
		if namesSerial[i] != namesParallel[i] {
			t.Fatalf("file names differ at %d: %q vs %q", i, namesSerial[i], namesParallel[i])
		}
	}

	serialSums := fileMD5s(t, dirSerial)
	parallelSums := fileMD5s(t, dirParallel)
	for name, data := range serialSums {
		if !bytes.Equal(data, parallelSums[name]) {
			t.Fatalf("content of %s differs between serial and parallel runs", name)
		}
	}

	// Exactly one file per distinct ROM offset and nothing more.
	if len(namesSerial) != len(offsets) {
		t.Fatalf("got %d files, want %d (one per unique ROM offset): %v",
			len(namesSerial), len(offsets), namesSerial)
	}
}

func TestRepeatedRunsAreStableAndLeaveNoTempFiles(t *testing.T) {
	img, rom, _ := buildEndToEndFixture(t)
	dir := t.TempDir()

	first := runPipelineToDir(t, img, rom, dir, "out.png", true)
	firstSums := fileMD5s(t, dir)

	// Re-running after a simulated failure must reproduce the first run and
	// sweep any leftover temporary files.
	leftover := filepath.Join(dir, ".out.png.tmp-stale")
	if err := os.WriteFile(leftover, []byte("partial"), 0o644); err != nil {
		t.Fatalf("seed stale temp: %v", err)
	}

	second := runPipelineToDir(t, img, rom, dir, "out.png", false)
	secondSums := fileMD5s(t, dir)

	if len(first) != len(second) {
		t.Fatalf("rerun changed file count: %v vs %v", first, second)
	}
	for name, data := range firstSums {
		if !bytes.Equal(data, secondSums[name]) {
			t.Fatalf("rerun changed content of %s", name)
		}
	}

	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("stale temp file %s was not removed", leftover)
	}

	all, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range all {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("hidden/temporary artifact left behind: %s", entry.Name())
		}
	}
}

func TestOutputPrefixIsPathIndependent(t *testing.T) {
	img, rom, _ := buildEndToEndFixture(t)

	dirA := t.TempDir()
	nestedDir := filepath.Join(t.TempDir(), "nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	namesA := runPipelineToDir(t, img, rom, dirA, "out.png", true)
	namesB := runPipelineToDir(t, img, rom, nestedDir, "out.png", false)

	if len(namesA) != len(namesB) {
		t.Fatalf("output set depends on path: %v vs %v", namesA, namesB)
	}
	for i := range namesA {
		if namesA[i] != namesB[i] {
			t.Fatalf("file name depends on output path: %q vs %q", namesA[i], namesB[i])
		}
	}
}

// --- atomic writes / error handling --------------------------------------

func TestWritePNGAtomicRejectsUnwritableDirectory(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	err := writePNGAtomic(filepath.Join(blocked, "x.png"), img)
	if err == nil {
		t.Fatal("expected error writing into a non-directory path")
	}

	// No file should have appeared at the target path.
	if _, err := os.Stat(filepath.Join(blocked, "x.png")); !os.IsNotExist(err) {
		t.Fatalf("target path unexpectedly exists: %v", err)
	}
}

func TestWritePNGAtomicLeavesNoTempArtifactsOnSuccess(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "tile.png")
	img, err := renderTile(flatTile(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := writePNGAtomic(target, img); err != nil {
		t.Fatalf("writePNGAtomic: %v", err)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("final PNG missing: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("final PNG is empty")
	}

	for _, entry := range listOutputs(t, dir) {
		if strings.HasPrefix(entry, ".") {
			t.Fatalf("temporary artifact remains: %s", entry)
		}
	}
}

func TestPrepareOutputDirectoryFailsForMissingOrFilePath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does", "not", "exist", "out.png")
	if _, err := prepareOutputDirectory(missing); err == nil {
		t.Fatal("expected error for missing output directory")
	}

	filePath := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The output prefix sits inside a path component that is a regular file,
	// so its directory cannot be a writable directory.
	if _, err := prepareOutputDirectory(filepath.Join(filePath, "out.png")); err == nil {
		t.Fatal("expected error when an output path component is a file")
	}
}

func TestLoadROMRejectsEmptyAndShortFiles(t *testing.T) {
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.gb")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadROM(empty); err == nil {
		t.Fatal("empty ROM must be rejected")
	}

	short := filepath.Join(dir, "short.gb")
	if err := os.WriteFile(short, make([]byte, rangeLength-1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadROM(short); err == nil {
		t.Fatal("sub-tile ROM must be rejected")
	}

	missing := filepath.Join(dir, "missing.gb")
	if _, err := loadROM(missing); err == nil {
		t.Fatal("missing ROM must be rejected")
	}
}

func TestLoadScreenshotValidation(t *testing.T) {
	dir := t.TempDir()

	// Wrong dimensions.
	badSize := image.NewRGBA(image.Rect(0, 0, 100, 100))
	path := filepath.Join(dir, "small.png")
	writePNG(t, path, badSize)
	if _, err := loadScreenshot(path); err == nil {
		t.Fatal("100x100 screenshot must be rejected")
	}

	// Correct dimensions.
	path = filepath.Join(dir, "ok.png")
	writePNG(t, path, newScreen())
	img, err := loadScreenshot(path)
	if err != nil {
		t.Fatalf("valid screenshot rejected: %v", err)
	}
	if img.Bounds().Dx() != gbScreenXRes || img.Bounds().Dy() != gbScreenYRes {
		t.Fatal("valid screenshot geometry changed after load")
	}

	// Non-PNG file.
	notPNG := filepath.Join(dir, "shot.jpg")
	if err := os.WriteFile(notPNG, []byte("not really png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadScreenshot(notPNG); err == nil {
		t.Fatal("non-PNG screenshot must be rejected")
	}

	// Missing file.
	if _, err := loadScreenshot(filepath.Join(dir, "nope.png")); err == nil {
		t.Fatal("missing screenshot must be rejected")
	}
}

func TestProcessTileRejectsOutOfBoundsOffset(t *testing.T) {
	dir := t.TempDir()
	rom := make([]byte, rangeLength*2)

	if err := processTile(filepath.Join(dir, "out.png"), len(rom)-rangeLength+1, rom); err == nil {
		t.Fatal("offset too close to ROM end must be rejected")
	}
	if err := processTile(filepath.Join(dir, "out.png"), -1, rom); err == nil {
		t.Fatal("negative offset must be rejected")
	}
	if outputs := listOutputs(t, dir); len(outputs) != 0 {
		t.Fatalf("failed processing left files behind: %v", outputs)
	}
}

// --- full run() integration ----------------------------------------------

func TestRunSerialAndParallelAreIdentical(t *testing.T) {
	img, rom, offsets := buildEndToEndFixture(t)

	dir := t.TempDir()
	shotPath := filepath.Join(dir, "screen.png")
	romPath := filepath.Join(dir, "game.gb")
	writePNG(t, shotPath, img)
	if err := os.WriteFile(romPath, rom, 0o644); err != nil {
		t.Fatal(err)
	}

	serialDir := filepath.Join(dir, "serial")
	parallelDir := filepath.Join(dir, "parallel")
	if err := os.MkdirAll(serialDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(parallelDir, 0o755); err != nil {
		t.Fatal(err)
	}

	serialArgs := []string{"--img", shotPath, "--output", filepath.Join(serialDir, "out.png"), romPath}
	parallelArgs := []string{"--img", shotPath, "--output", filepath.Join(parallelDir, "out.png"), "--parallel", romPath}

	if err := run(serialArgs); err != nil {
		t.Fatalf("serial run failed: %v", err)
	}
	if err := run(parallelArgs); err != nil {
		t.Fatalf("parallel run failed: %v", err)
	}

	serialFiles := listOutputs(t, serialDir)
	parallelFiles := listOutputs(t, parallelDir)
	if len(serialFiles) != len(offsets) || len(parallelFiles) != len(offsets) {
		t.Fatalf("file counts = %d/%d, want %d", len(serialFiles), len(parallelFiles), len(offsets))
	}
	for i := range serialFiles {
		if serialFiles[i] != parallelFiles[i] {
			t.Fatalf("file name mismatch: %q vs %q", serialFiles[i], parallelFiles[i])
		}
	}
	if diff := dirsContentDiff(t, serialDir, parallelDir); diff != "" {
		t.Fatalf("serial/parallel content differs:\n%s", diff)
	}
}

func TestRunErrorsAreNonZeroAndLeaveNoArtifacts(t *testing.T) {
	img, rom, _ := buildEndToEndFixture(t)
	dir := t.TempDir()
	shotPath := filepath.Join(dir, "screen.png")
	romPath := filepath.Join(dir, "game.gb")
	writePNG(t, shotPath, img)
	if err := os.WriteFile(romPath, rom, 0o644); err != nil {
		t.Fatal(err)
	}

	// Empty ROM.
	emptyROM := filepath.Join(dir, "empty.gb")
	if err := os.WriteFile(emptyROM, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "out-empty")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--img", shotPath, "--output", filepath.Join(outDir, "out.png"), emptyROM}); err == nil {
		t.Fatal("empty ROM must fail")
	}
	if names := listOutputs(t, outDir); len(names) != 0 {
		t.Fatalf("failed run left PNGs: %v", names)
	}

	// Bad screenshot geometry.
	badShot := filepath.Join(dir, "bad.png")
	writePNG(t, badShot, image.NewRGBA(image.Rect(0, 0, 160, 100)))
	if err := run([]string{"--img", badShot, "--output", filepath.Join(dir, "x.png"), romPath}); err == nil {
		t.Fatal("wrong-size screenshot must fail")
	}
	// No tool-produced output (x_*.png) may exist; the input screenshots do.
	for _, name := range listOutputs(t, dir) {
		if strings.HasPrefix(name, "x_") {
			t.Fatalf("failed run produced output artifact: %s", name)
		}
	}

	// Missing output directory.
	if err := run([]string{"--img", shotPath, "--output", filepath.Join(dir, "no-such-dir", "out.png"), romPath}); err == nil {
		t.Fatal("missing output directory must fail")
	}
}

func dirsContentDiff(t *testing.T, a, b string) string {
	t.Helper()
	aSums := fileMD5s(t, a)
	bSums := fileMD5s(t, b)
	if len(aSums) != len(bSums) {
		return fmt.Sprintf("different file counts: %d vs %d", len(aSums), len(bSums))
	}
	for name, data := range aSums {
		other, ok := bSums[name]
		if !ok {
			return "missing in second dir: " + name
		}
		if !bytes.Equal(data, other) {
			return "content differs: " + name
		}
	}

	return ""
}
