package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
)

// loadScreenshot reads and validates the reference screenshot. Only PNG files
// at the native Game Boy resolution with an 8-bit raster color model are
// accepted.
func loadScreenshot(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open screenshot %q: %w", path, err)
	}
	defer f.Close()

	img, format, err := image.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("cannot decode screenshot %q: %w", path, err)
	}

	if format != "png" {
		return nil, fmt.Errorf("screenshot %q is %s, only PNG images are supported", path, format)
	}

	if err := validateScreenshotGeometry(img); err != nil {
		return nil, fmt.Errorf("invalid screenshot %q: %w", path, err)
	}

	return img, nil
}

// loadROM reads the ROM and rejects files that cannot hold a single tile.
func loadROM(path string) ([]byte, error) {
	rom, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read ROM %q: %w", path, err)
	}

	if len(rom) == 0 {
		return nil, fmt.Errorf("ROM file %q is empty", path)
	}

	if len(rom) < rangeLength {
		return nil, fmt.Errorf("ROM file %q is too short: %d byte(s), a 2BPP tile requires %d bytes",
			path, len(rom), rangeLength)
	}

	return rom, nil
}

// outputDirectory returns the directory the output files will be written into.
func outputDirectory(output string) string {
	dir := filepath.Dir(output)
	if dir == "" {
		return "."
	}

	return dir
}

// tempArtifactPattern returns the glob pattern used both to create atomic
// temporary files and to clean up leftovers from earlier failed runs.
func tempArtifactPattern(output string) string {
	return "." + filepath.Base(output) + ".tmp-*"
}

// prepareOutputDirectory makes sure the output directory exists and is
// writable, and removes temporary files a previous crashed run may have left
// behind. It runs before any tile is written so a failure cannot produce a
// partially populated output set.
func prepareOutputDirectory(output string) (string, error) {
	dir := outputDirectory(output)

	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("output directory %q is not accessible: %w", dir, err)
	}

	if !info.IsDir() {
		return "", fmt.Errorf("output path %q is not a directory", dir)
	}

	stale, err := filepath.Glob(filepath.Join(dir, tempArtifactPattern(output)))
	if err != nil {
		return "", fmt.Errorf("cannot inspect output directory %q: %w", dir, err)
	}

	for _, leftover := range stale {
		if err := os.Remove(leftover); err != nil {
			return "", fmt.Errorf("cannot remove stale temporary file %q: %w", leftover, err)
		}
	}

	probe, err := os.CreateTemp(dir, tempArtifactPattern(output))
	if err != nil {
		return "", fmt.Errorf("output directory %q is not writable: %w", dir, err)
	}

	probeName := probe.Name()
	if _, err := probe.Write([]byte{0}); err != nil {
		probe.Close()
		os.Remove(probeName)

		return "", fmt.Errorf("output directory %q is not writable: %w", dir, err)
	}

	if err := probe.Close(); err != nil {
		os.Remove(probeName)

		return "", fmt.Errorf("output directory %q is not writable: %w", dir, err)
	}

	if err := os.Remove(probeName); err != nil {
		return "", fmt.Errorf("output directory %q is not writable: %w", dir, err)
	}

	return dir, nil
}

// writePNGAtomic encodes the image to a temporary file in the destination
// directory and renames it into place only once the full PNG has been flushed.
// A crash or encode error therefore never leaves an empty or half-written PNG
// at the final path.
func writePNGAtomic(finalPath string, img image.Image) (err error) {
	dir := filepath.Dir(finalPath)

	tmp, err := os.CreateTemp(dir, tempArtifactPattern(finalPath))
	if err != nil {
		return fmt.Errorf("cannot create temporary file for %q: %w", finalPath, err)
	}

	tmpPath := tmp.Name()
	committed := false

	defer func() {
		if !committed {
			tmp.Close()
			os.Remove(tmpPath)
		}
	}()

	if err := png.Encode(tmp, img); err != nil {
		return fmt.Errorf("cannot encode PNG %q: %w", finalPath, err)
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("cannot flush PNG %q: %w", finalPath, err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot finish PNG %q: %w", finalPath, err)
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("cannot publish PNG %q: %w", finalPath, err)
	}

	committed = true

	return nil
}
