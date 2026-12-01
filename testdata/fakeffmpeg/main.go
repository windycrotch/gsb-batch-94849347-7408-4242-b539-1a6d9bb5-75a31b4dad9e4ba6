// Fake ffmpeg used by the test suite. Compiled into a real executable by
// TestMain (see main_test.go); exercises the same exec.Cmd pipeline as the
// real ffmpeg, with no network or shell dependency.
//
// Behaviour is selected by the executable's base name:
//
//	fake-ffmpeg-ok       passes stdin through to stdout, exits 0 at EOF
//	fake-ffmpeg-fail     exits 5 immediately without reading or writing
//	fake-ffmpeg-hang     drains stdin then sleeps forever (until killed)
package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	name := filepath.Base(os.Args[0])
	name = strings.TrimSuffix(name, ".exe")

	switch name {
	case "fake-ffmpeg-fail":
		os.Stderr.WriteString("fake ffmpeg: simulated conversion error\n")
		os.Exit(5)

	case "fake-ffmpeg-hang":
		io.Copy(io.Discard, os.Stdin) // Drain so yt-dlp is not blocked writing.
		time.Sleep(1 * time.Hour)

	default: // fake-ffmpeg-ok
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			os.Exit(0)
		}
		os.Stdout.Sync()
	}
}
