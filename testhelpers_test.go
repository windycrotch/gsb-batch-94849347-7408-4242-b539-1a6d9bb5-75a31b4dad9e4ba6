package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// fakeBinaries holds the paths of the compiled mock yt-dlp/ffmpeg executables.
type fakeBinaries struct {
	dir string

	YtDlpOK      string
	YtDlpFail    string
	YtDlpPartial string
	YtDlpSlow    string
	YtDlpHang    string

	FFmpegOK   string
	FFmpegFail string
	FFmpegHang string
}

var testBins *fakeBinaries

// fakeVariants lists every mock executable name that needs to exist in the
// temporary test directory.
var fakeVariants = []struct {
	name string
	src  string
}{
	{"fake-ytdlp-ok", "testdata/fakeytdlp"},
	{"fake-ytdlp-fail", "testdata/fakeytdlp"},
	{"fake-ytdlp-partial", "testdata/fakeytdlp"},
	{"fake-ytdlp-slow", "testdata/fakeytdlp"},
	{"fake-ytdlp-hang", "testdata/fakeytdlp"},
	{"fake-ffmpeg-ok", "testdata/fakeffmpeg"},
	{"fake-ffmpeg-fail", "testdata/fakeffmpeg"},
	{"fake-ffmpeg-hang", "testdata/fakeffmpeg"},
}

// TestMain compiles the mock yt-dlp/ffmpeg programs into real executables
// once per test run. Building real processes (instead of shell scripts) keeps
// the suite cross-platform (Windows and Linux) and free of external networks.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "restream-fakebins-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create temp dir: %v\n", err)
		os.Exit(1)
	}

	bins := &fakeBinaries{dir: dir}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	path := func(name string) string { return filepath.Join(dir, name+exe) }

	// Build each distinct source once, then copy to every behavioural name.
	built := map[string]string{}
	for _, v := range fakeVariants {
		base, ok := built[v.src]
		if !ok {
			base = filepath.Join(dir, filepath.Base(v.src)+exe)
			buildCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			cmd := exec.CommandContext(buildCtx, "go", "build", "-o", base, "./"+v.src)
			if out, err := cmd.CombinedOutput(); err != nil {
				cancel()
				fmt.Fprintf(os.Stderr, "failed to build %s: %v\n%s\n", v.src, err, out)
				os.RemoveAll(dir)
				os.Exit(1)
			}
			cancel()
			built[v.src] = base
		}
		if err := copyFile(base, path(v.name)); err != nil {
			fmt.Fprintf(os.Stderr, "failed to copy mock binary: %v\n", err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}

	bins.YtDlpOK = path("fake-ytdlp-ok")
	bins.YtDlpFail = path("fake-ytdlp-fail")
	bins.YtDlpPartial = path("fake-ytdlp-partial")
	bins.YtDlpSlow = path("fake-ytdlp-slow")
	bins.YtDlpHang = path("fake-ytdlp-hang")
	bins.FFmpegOK = path("fake-ffmpeg-ok")
	bins.FFmpegFail = path("fake-ffmpeg-fail")
	bins.FFmpegHang = path("fake-ffmpeg-hang")

	testBins = bins
	code := m.Run()

	os.RemoveAll(dir)
	os.Exit(code)
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}

// newFakeYtDlp builds a YtDlp configured to use the given mock executables.
func newFakeYtDlp(ytdlpPath, ffmpegPath string) *YtDlp {
	return &YtDlp{Path: ytdlpPath, FFmpeg: ffmpegPath}
}

// processAlive reports whether the process with the given PID still exists.
// It is cross-platform: tasklist on Windows, kill -0 on Unix. A reaped
// zombie still "exists" on Unix, but our pipeline always Waits, so a live
// PID here means a genuine leak.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").Output()
		if err != nil {
			return false
		}
		return containsNumber(string(out), pid)
	}
	return exec.Command("kill", "-0", fmt.Sprintf("%d", pid)).Run() == nil
}

func containsNumber(output string, pid int) bool {
	want := fmt.Sprintf("%d", pid)
	// tasklist /NH prints rows like: fake-ytdlp-hang.exe 1234 Console 1 ...
	for i := 0; i+len(want) <= len(output); i++ {
		if output[i:i+len(want)] != want {
			continue
		}
		beforeOK := i == 0 || output[i-1] == ' ' || output[i-1] == '\t'
		after := i + len(want)
		afterOK := after == len(output) ||
			output[after] == ' ' || output[after] == '\t' ||
			output[after] == '\r' || output[after] == '\n'
		if beforeOK && afterOK {
			return true
		}
	}
	return false
}

// assertProcessesReaped fails the test if either child PID is still alive
// after the grace period.
func assertProcessesReaped(t *testing.T, r *StreamResult) {
	t.Helper()
	if !waitForCondition(3*time.Second, func() bool {
		return !processAlive(r.YtDlpPID()) && !processAlive(r.FFmpegPID())
	}) {
		t.Errorf("process leak: yt-dlp pid=%d alive=%v, ffmpeg pid=%d alive=%v",
			r.YtDlpPID(), processAlive(r.YtDlpPID()),
			r.FFmpegPID(), processAlive(r.FFmpegPID()))
	}
}

// waitForCondition polls until cond is true or the timeout elapses.
func waitForCondition(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}
