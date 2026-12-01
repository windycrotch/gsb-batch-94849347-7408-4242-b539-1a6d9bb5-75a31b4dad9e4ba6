// Fake yt-dlp used by the test suite. It is compiled into a real executable
// by TestMain (see main_test.go) and driven through the exact same exec.Cmd
// code path as the real yt-dlp, so no network or shell is required.
//
// Behaviour is selected by the executable's base name:
//
//	fake-ytdlp-ok        emits N bytes on stdout, exits 0
//	fake-ytdlp-fail      emits nothing, exits 3
//	fake-ytdlp-partial   emits some bytes, then exits 4
//	fake-ytdlp-slow      emits bytes slowly forever (until killed)
//	fake-ytdlp-hang      emits nothing and sleeps forever (until killed)
package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	name := filepath.Base(os.Args[0])
	name = strings.TrimSuffix(name, ".exe")

	switch name {
	case "fake-ytdlp-fail":
		os.Stderr.WriteString("fake yt-dlp: simulated site error\n")
		os.Exit(3)

	case "fake-ytdlp-partial":
		os.Stdout.Write([]byte("PARTIAL-AUDIO-PAYLOAD\n"))
		os.Stdout.Sync()
		os.Stderr.WriteString("fake yt-dlp: dying after partial output\n")
		os.Exit(4)

	case "fake-ytdlp-slow":
		chunk := make([]byte, 4096)
		for i := range chunk {
			chunk[i] = 'A'
		}
		for {
			if _, err := os.Stdout.Write(chunk); err != nil {
				// Downstream closed (killed / broken pipe): go away quietly.
				os.Exit(0)
			}
			os.Stdout.Sync()
			time.Sleep(20 * time.Millisecond)
		}

	case "fake-ytdlp-hang":
		time.Sleep(1 * time.Hour)

	default: // fake-ytdlp-ok
		chunk := make([]byte, 4096)
		for i := range chunk {
			chunk[i] = 'X'
		}
		for i := 0; i < 64; i++ { // 256 KiB total
			os.Stdout.Write(chunk)
		}
		os.Stdout.Sync()
	}
}
