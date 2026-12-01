// SPDX-FileCopyrightText: 2026 The rivulet-engine Authors
//
// SPDX-License-Identifier: MIT

package media

// Acceptance tests for the cacheability / retry / concurrency / shutdown
// contract of on-demand HLS segment transcoding. They are driven entirely by
// synthetic MPEG-TS files (the builders in segcheck_test.go) and an in-process
// fake ffmpeg: a re-exec of this test binary acting as the ffmpeg process
// (see fakeFFmpegMain / installFakeFFmpeg). Unlike the older PATH-shim tests,
// no shell script is involved, so the suite runs unchanged on Windows, Linux
// and macOS and never touches the network or a real ffmpeg binary.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFFmpegEnv names the environment variable that marks the re-exec'd test
// binary as a fake ffmpeg process. Its value is the directory the fake reads
// its behaviour from and writes its call log into.
const fakeFFmpegEnv = "RIVULET_TEST_FAKE_FFMPEG_DIR"

// fixture kinds stored below <state>/fixtures.
const (
	fixtureClean     = "clean"     // video spanning the whole segment + audio: cacheable
	fixtureNoVideo   = "novideo"   // PAT/PMT + audio only: "no video frames", videoMissing
	fixtureLateVideo = "latevideo" // first video frame > half a segment late: videoMissing
	fixtureEarlyEnd  = "earlyend"  // video starts on time but stops well before the end
	fixtureAudioOnly = "audioonly" // PAT/PMT + audio only, used for an audio rendition
)

// TestFakeFFmpegProcess is the entry point of the re-exec'd fake ffmpeg. It
// runs only when the harness sets fakeFFmpegEnv; a normal `go test` run skips
// it immediately. The fake mirrors the slice of the real ffmpeg contract the
// transcode pipeline relies on: a trailing output path, a stderr marker
// channel, exit code 0 with an (un)usable file, and a non-zero failure.
func TestFakeFFmpegProcess(t *testing.T) {
	stateDir := os.Getenv(fakeFFmpegEnv)
	if stateDir == "" {
		t.Skip("fake ffmpeg helper process")
	}
	if err := fakeFFmpegMain(stateDir, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fake ffmpeg:", err)
		os.Exit(1)
	}
}

// fakeFFmpegMain is the body of the fake process, split out so its control
// flow is plain (os.Exit inside a *testing.T is awkward).
func fakeFFmpegMain(stateDir string, args []string) error {
	if len(args) == 0 {
		return errors.New("fake ffmpeg: no arguments")
	}
	out := args[len(args)-1] // buildSegmentArgs always puts the output path last

	// Record the invocation before doing any work so a parent synchronising
	// on "ffmpeg started" cannot miss a process that exits immediately. One
	// line per process, NUL-joined argv.
	logFile, err := os.OpenFile(filepath.Join(stateDir, "calls.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := logFile.WriteString(strings.Join(args, "\x00") + "\n"); err != nil {
		_ = logFile.Close()
		return err
	}
	_ = logFile.Close()

	// Truncated-input runs print an input error marker on stderr but still
	// exit 0, exactly like real ffmpeg after a premature EOF.
	if data, err := os.ReadFile(filepath.Join(stateDir, "stderr-marker")); err == nil && len(data) > 0 {
		fmt.Fprint(os.Stderr, string(data))
	}
	// A hard failure writes nothing and exits non-zero (a killed/broken run).
	// "fail" fails every attempt; "fail-attempts" holds the 1-based attempts
	// that must fail (one integer per line), so a test can fail just a retry.
	if _, err := os.Stat(filepath.Join(stateDir, "fail")); err == nil {
		return errors.New("forced ffmpeg failure")
	}
	if data, err := os.ReadFile(filepath.Join(stateDir, "fail-attempts")); err == nil {
		attempt := countFFmpegCalls(stateDir) // this process's 1-based number
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if n, perr := strconv.Atoi(strings.TrimSpace(line)); perr == nil && n == attempt {
				return errors.New("forced ffmpeg failure")
			}
		}
	}

	// Choose the output for this attempt: the first attempt at a segment gets
	// fixtures/first, every later attempt (the longer-pre-roll retry) gets
	// fixtures/retry. Either may be absent, in which case the clean fixture is
	// used.
	attemptDir := filepath.Join(stateDir, "fixtures", "first")
	if countFFmpegCalls(stateDir) >= 2 {
		attemptDir = filepath.Join(stateDir, "fixtures", "retry")
	}
	data, err := os.ReadFile(filepath.Join(attemptDir, "segment.ts"))
	if err != nil {
		data, err = os.ReadFile(filepath.Join(stateDir, "fixtures", fixtureClean, "segment.ts"))
		if err != nil {
			return err
		}
	}
	// An optional hold keeps the process alive (and the output already on
	// disk) so a parent can begin shutdown mid-attempt deterministically.
	// "hold" applies to every attempt; "hold-attempts" holds only the listed
	// 1-based attempt numbers (one per line).
	holdFor := time.Duration(0)
	if data, err := os.ReadFile(filepath.Join(stateDir, "hold")); err == nil {
		if d, perr := time.ParseDuration(strings.TrimSpace(string(data))); perr == nil {
			holdFor = d
		}
	}
	if data, err := os.ReadFile(filepath.Join(stateDir, "hold-attempts")); err == nil {
		attempt := countFFmpegCalls(stateDir)
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			if n, perr := strconv.Atoi(fields[0]); perr == nil && n == attempt {
				if d, perr := time.ParseDuration(fields[1]); perr == nil {
					holdFor = d
				}
			}
		}
	}
	if holdFor > 0 {
		// Flush the output before sleeping so the parent observes it.
		if werr := os.WriteFile(out, data, 0o600); werr != nil {
			return werr
		}
		time.Sleep(holdFor)
		return nil
	}
	return os.WriteFile(out, data, 0o600)
}

// countFFmpegCalls returns how many times the fake ffmpeg has run, derived
// from the newline-delimited call log (one line per process).
func countFFmpegCalls(stateDir string) int {
	b, err := os.ReadFile(filepath.Join(stateDir, "calls.log"))
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if line != "" {
			n++
		}
	}
	return n
}

// fakeFFmpeg is the handle to a configured fake ffmpeg.
type fakeFFmpeg struct {
	stateDir string
}

// installFakeFFmpeg redirects the package's ffmpegCommand seam at a re-exec of
// the current test binary and returns the fake's state directory. Every
// fixture and control file lives under one t.TempDir, so tests are isolated.
func installFakeFFmpeg(t *testing.T) *fakeFFmpeg {
	t.Helper()
	stateDir := t.TempDir()
	for _, kind := range []string{fixtureClean, fixtureNoVideo, fixtureLateVideo, fixtureEarlyEnd, fixtureAudioOnly} {
		if err := os.MkdirAll(filepath.Join(stateDir, "fixtures", kind), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// All fixtures describe seg3 (start 12s, dur 4s): a start strictly beyond
	// the 10s first pre-roll so the MPEG-TS retry seek can actually move.
	if err := os.WriteFile(filepath.Join(stateDir, "fixtures", fixtureClean, "segment.ts"),
		cleanSegTS(3), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "fixtures", fixtureNoVideo, "segment.ts"),
		segTS(0, 0, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	// First frame at 15.04s: 3.04s into a segment that starts at 12s, past the
	// late-video threshold of max(1, 4/2)=2s.
	if err := os.WriteFile(filepath.Join(stateDir, "fixtures", fixtureLateVideo, "segment.ts"),
		segTS(20, 15.04, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	// Video begins on time (12.04s) but stops at ~13s: its last PTS is ~3s
	// before the segment end (16s), past the same 2s late threshold, while
	// videoMissing stays false (this is an early *end*, not missing video).
	if err := os.WriteFile(filepath.Join(stateDir, "fixtures", fixtureEarlyEnd, "segment.ts"),
		segTS(24, 12.04, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "fixtures", fixtureAudioOnly, "segment.ts"),
		segTS(0, 0, 8), 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	prev := ffmpegCommand
	ffmpegCommand = func(ctx context.Context, args ...string) ffmpegRunner {
		return newCmdStub(ctx, exe, stateDir, args)
	}
	t.Cleanup(func() { ffmpegCommand = prev })
	return &fakeFFmpeg{stateDir: stateDir}
}

// calls returns the total number of fake ffmpeg invocations so far.
func (f *fakeFFmpeg) calls() int { return countFFmpegCalls(f.stateDir) }

// setFirst makes the first attempt of every transcode emit the named fixture.
func (f *fakeFFmpeg) setFirst(t *testing.T, kind string) {
	t.Helper()
	f.setAttempt(t, "first", kind)
}

// setRetry makes the second attempt (the longer-pre-roll retry) emit kind.
func (f *fakeFFmpeg) setRetry(t *testing.T, kind string) {
	t.Helper()
	f.setAttempt(t, "retry", kind)
}

func (f *fakeFFmpeg) setAttempt(t *testing.T, attempt, kind string) {
	t.Helper()
	dir := filepath.Join(f.stateDir, "fixtures", attempt)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(f.stateDir, "fixtures", kind, "segment.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segment.ts"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// setStderrMarker makes every subsequent fake run print marker on stderr.
func (f *fakeFFmpeg) setStderrMarker(t *testing.T, marker string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.stateDir, "stderr-marker"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fail makes every subsequent fake run exit non-zero without writing output.
func (f *fakeFFmpeg) fail(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.stateDir, "fail"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// failAttempt makes the nth (1-based) fake ffmpeg process exit non-zero,
// leaving earlier and later attempts unaffected — used to fail just a retry.
func (f *fakeFFmpeg) failAttempt(t *testing.T, n int) {
	t.Helper()
	p := filepath.Join(f.stateDir, "fail-attempts")
	data := []byte(strconv.Itoa(n) + "\n")
	if existing, err := os.ReadFile(p); err == nil {
		data = append(existing, data...)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// hold keeps each fake process alive for d after its output is on disk.
func (f *fakeFFmpeg) hold(t *testing.T, d time.Duration) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.stateDir, "hold"), []byte(d.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// holdAttempt keeps only the nth (1-based) fake process alive for d after its
// output is on disk, leaving other attempts immediate.
func (f *fakeFFmpeg) holdAttempt(t *testing.T, n int, d time.Duration) {
	t.Helper()
	p := filepath.Join(f.stateDir, "hold-attempts")
	line := strconv.Itoa(n) + " " + d.String() + "\n"
	if existing, err := os.ReadFile(p); err == nil {
		line = string(existing) + line
	}
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cleanSegTS builds a cacheable segment for segment index n: video begins a
// frame inside the segment (start n*4 + 0.04s) and spans essentially all of
// it, with audio present.
func cleanSegTS(n int) []byte {
	start := float64(n) * segDur
	return segTS(96, start+0.04, 10)
}

// newAcceptanceSession builds a manager plus an MPEG-TS source session whose
// segments carry video and audio, wired so transcodeSegment can run end to
// end through the fake ffmpeg.
func newAcceptanceSession(t *testing.T) (*hlsManager, *hlsSession) {
	t.Helper()
	m := newTestHLSManager(t)
	m.selfBase = "http://127.0.0.1:11470"
	s := injectSession(t, m, "accept")
	s.mediaURL = m.selfBase + testSelfPath
	s.isTS = true // enables the longer-pre-roll retry plan
	s.hasVideo = true
	s.audioStreams = []audioStream{{Index: 1}}
	s.tc = m.effectiveSessionConfig(sessionOverrides{})
	return m, s
}

// assertNoLeftoverTemp fails if any work/provisional file remains in the
// session directory once a request has fully returned: the only *.ts files
// allowed are finished cache entries.
func assertNoLeftoverTemp(t *testing.T, s *hlsSession) {
	t.Helper()
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			left = append(left, e.Name())
		}
	}
	if left != nil {
		t.Errorf("temporary/provisional files left behind: %v", left)
	}
}

// cachedPath is the on-disk cache entry path for segment n.
func cachedPath(s *hlsSession, n int) string {
	return filepath.Join(s.dir, fmt.Sprintf("seg%d.ts", n))
}

// ── acceptance scenarios ──────────────────────────────────────────────────────

// TestAcceptanceAudioOnlySegmentCached: an audio rendition (segAudioOnly, the
// a<k>seg<n>.ts naming of a multi-audio session) expects no video, so a
// PAT/PMT + audio output passes inspection and is cached under its audio
// segment name without ever being mistaken for a video-less segment.
func TestAcceptanceAudioOnlySegmentCached(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureAudioOnly)
	m, s := newAcceptanceSession(t)
	s.multiAudio = true // audio-only renditions exist only in multi-audio sessions

	p, err := m.transcodeSegment(context.Background(), s, 3, segAudioOnly, 1, segLive)
	if err != nil {
		t.Fatalf("audio-only transcode: %v", err)
	}
	want := filepath.Join(s.dir, "a1seg3.ts")
	if p != want || !dirExists(want) {
		t.Fatalf("served %q, want cached %q", p, want)
	}
	if fake.calls() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1 (no video is expected here)", fake.calls())
	}
	if reason := s.uncached["a1seg3.ts"]; reason != "" {
		t.Errorf("audio-only segment recorded as uncached: %q", reason)
	}
	assertNoLeftoverTemp(t, s)
}

// TestAcceptanceCleanSegmentCached: a normal segment is installed as the
// reusable seg<n>.ts cache entry, served from that path, and leaves no temp
// files. A second request is a pure cache hit that never starts ffmpeg.
func TestAcceptanceCleanSegmentCached(t *testing.T) {
	fake := installFakeFFmpeg(t)
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	if p != cachedPath(s, 3) {
		t.Fatalf("served %q, want the cached %q", p, cachedPath(s, 3))
	}
	if fake.calls() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1", fake.calls())
	}
	assertNoLeftoverTemp(t, s)

	// Second request: cache fast path, no new process.
	p2, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil || p2 != cachedPath(s, 3) {
		t.Fatalf("cache hit = %q, %v; want %q, nil", p2, err, cachedPath(s, 3))
	}
	if fake.calls() != 1 {
		t.Errorf("cache hit started ffmpeg (calls=%d)", fake.calls())
	}
}

// TestAcceptanceNoVideoServedButNotCached: an exit-0 segment without video is
// still returned for this request from a provisional path, never installed as
// the cache entry, and leaves no temp file behind after the request.
func TestAcceptanceNoVideoServedButNotCached(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureNoVideo)
	fake.setRetry(t, fixtureNoVideo) // retry stays suspicious: first output is served
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("a suspicious segment must be served, got error: %v", err)
	}
	if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
		t.Fatalf("video-less segment was cached (served %q)", p)
	}
	if !strings.HasPrefix(filepath.Base(p), "seg3.ts.prov-") || !dirExists(p) {
		t.Fatalf("served %q, want an existing provisional seg3.ts.prov-*.tmp.ts", p)
	}
	if reason := s.uncached["seg3.ts"]; !strings.Contains(reason, "no video") {
		t.Errorf("uncached reason = %q, want a no-video reason", reason)
	}
	// The provisional copy is this request's readable result but no work tmp
	// files (tmp.ts / retry.tmp.ts) may remain.
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("first/retry work tmp file left behind")
	}
}

// TestAcceptanceLateVideoRetrySucceeds: a first attempt whose video starts
// late is retried once with the longer pre-roll; the clean retry output is
// cached and the first attempt's temp file is removed.
func TestAcceptanceLateVideoRetrySucceeds(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureLateVideo)
	fake.setRetry(t, fixtureClean)
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	if fake.calls() != 2 {
		t.Fatalf("ffmpeg ran %d times, want 2 (first attempt + longer pre-roll retry)", fake.calls())
	}
	if p != cachedPath(s, 3) || !dirExists(cachedPath(s, 3)) {
		t.Fatalf("repaired segment not cached (served %q)", p)
	}
	assertNoLeftoverTemp(t, s)
	if _, ok := s.uncached["seg3.ts"]; ok {
		t.Errorf("repaired segment still recorded as uncached: %v", s.uncached)
	}
}

// TestAcceptanceEarlyVideoEndServedButNotCached: video that starts on time but
// stops well before the segment end is a different verdict (videoMissing is
// false) so no longer-pre-roll retry is started, but the segment is still not
// cached: it is served once from a provisional path.
func TestAcceptanceEarlyVideoEndServedButNotCached(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureEarlyEnd)
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("an early-ending segment must be served, got error: %v", err)
	}
	if fake.calls() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1 (an early end is not a missing-video retry)", fake.calls())
	}
	if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
		t.Fatalf("early-ending segment was cached (served %q)", p)
	}
	if reason := s.uncached["seg3.ts"]; !strings.Contains(reason, "video ends") {
		t.Errorf("uncached reason = %q, want a video-ends-early reason", reason)
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("work tmp file left behind")
	}
}

// TestAcceptanceRetryFailureServesFirstResult: when the longer-pre-roll retry
// itself fails (a killed ffmpeg), the first attempt's servable output is still
// returned (not an error), uncached, and both work files are cleaned up.
func TestAcceptanceRetryFailureServesFirstResult(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureNoVideo) // first attempt: servable but triggers a retry
	fake.failAttempt(t, 2)           // the retry process dies, writing nothing
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("a failed retry must not turn into an error; got %v", err)
	}
	if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
		t.Fatalf("segment was cached although the retry failed (served %q)", p)
	}
	if !dirExists(p) {
		t.Fatalf("served provisional %q does not exist", p)
	}
	if fake.calls() != 2 {
		t.Errorf("ffmpeg ran %d times, want 2", fake.calls())
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("work tmp file left behind after the failed retry")
	}
}

// TestAcceptanceRetryTimeoutServesFirstResult: when the longer-pre-roll retry
// overruns the segment's overall deadline it is killed, but the request still
// returns the first attempt's servable output rather than an error, and no
// retry work file is left behind.
func TestAcceptanceRetryTimeoutServesFirstResult(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureNoVideo) // servable first output that triggers a retry
	fake.setRetry(t, fixtureClean)   // would repair, but never finishes in time
	m, s := newAcceptanceSession(t)
	// Per-attempt timeout of 2s; the overall two-attempt deadline is 4s (the
	// non-hardware path). The first attempt returns immediately; only the
	// retry is held far past its 2s budget, so it is killed while the first
	// output survives. Timings are deliberately wide so the outcome does not
	// depend on machine speed or the race detector's overhead.
	m.cfg.SegmentTimeout = 2 * time.Second
	fake.holdAttempt(t, 2, 30*time.Second)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("a timed-out retry must not turn into an error; got %v", err)
	}
	if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
		t.Fatalf("segment was cached although the retry timed out (served %q)", p)
	}
	if !dirExists(p) {
		t.Fatalf("served provisional %q does not exist", p)
	}
	if fake.calls() != 2 {
		t.Errorf("ffmpeg ran %d times, want 2 (first attempt + timed-out retry)", fake.calls())
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("work tmp file left behind after the timed-out retry")
	}
}

// TestAcceptanceTruncatedInputNoRetry: when the first transcode logged an
// input-truncation marker, no retry is started even though the segment has no
// video: it is served once, uncached, with the input error as the reason.
func TestAcceptanceTruncatedInputNoRetry(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureNoVideo)
	fake.setRetry(t, fixtureClean) // would repair it — proving the retry never runs
	fake.setStderrMarker(t, "Stream ends prematurely at 300000")
	m, s := newAcceptanceSession(t)

	p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
	if err != nil {
		t.Fatalf("a truncated-input segment is still served, got error: %v", err)
	}
	if fake.calls() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1 (a truncation marker forbids the retry)", fake.calls())
	}
	if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
		t.Fatalf("truncated segment was cached (served %q)", p)
	}
	if reason := s.uncached["seg3.ts"]; !strings.Contains(reason, "input error") {
		t.Errorf("uncached reason = %q, want an ffmpeg input error", reason)
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("work tmp file left behind")
	}
}

// TestAcceptanceShutdownNotCachedAndNoRetry: after BeginShutdown a freshly
// produced, scan-clean segment is served but not cached, and a segment that
// would otherwise need a longer-pre-roll retry is served from the first
// attempt with no second ffmpeg process. Segments cached before shutdown stay
// readable.
func TestAcceptanceShutdownNotCachedAndNoRetry(t *testing.T) {
	t.Run("clean output during shutdown is served uncached", func(t *testing.T) {
		fake := installFakeFFmpeg(t)
		m, s := newAcceptanceSession(t)
		m.BeginShutdown()

		p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		if err != nil {
			t.Fatalf("transcode during shutdown: %v", err)
		}
		if p == cachedPath(s, 3) || dirExists(cachedPath(s, 3)) {
			t.Fatalf("segment was cached after shutdown began (served %q)", p)
		}
		if !dirExists(p) {
			t.Fatalf("served path %q does not exist", p)
		}
		if fake.calls() != 1 {
			t.Errorf("ffmpeg ran %d times, want 1", fake.calls())
		}
		if reason := s.uncached["seg3.ts"]; !strings.Contains(reason, "shutdown") {
			t.Errorf("uncached reason = %q, want a shutdown reason", reason)
		}
	})

	t.Run("no retry after shutdown, first result still served", func(t *testing.T) {
		fake := installFakeFFmpeg(t)
		fake.setFirst(t, fixtureNoVideo)
		fake.setRetry(t, fixtureClean)
		m, s := newAcceptanceSession(t)
		m.BeginShutdown()

		p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		if err != nil {
			t.Fatalf("first attempt must still be served: %v", err)
		}
		if fake.calls() != 1 {
			t.Errorf("ffmpeg ran %d times, want 1 (retry forbidden during shutdown)", fake.calls())
		}
		if dirExists(cachedPath(s, 3)) {
			t.Error("segment cached during shutdown")
		}
		if !dirExists(p) {
			t.Errorf("served path %q does not exist", p)
		}
	})

	t.Run("segment cached before shutdown stays readable", func(t *testing.T) {
		fake := installFakeFFmpeg(t)
		m, s := newAcceptanceSession(t)

		before, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		if err != nil || before != cachedPath(s, 3) {
			t.Fatalf("pre-shutdown transcode = %q, %v", before, err)
		}
		m.BeginShutdown()
		after, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		if err != nil {
			t.Fatalf("cached segment must stay readable after shutdown: %v", err)
		}
		if after != cachedPath(s, 3) || !dirExists(after) {
			t.Errorf("post-shutdown read = %q, want the unchanged cache entry", after)
		}
		if fake.calls() != 1 {
			t.Errorf("reading a cached segment started ffmpeg (calls=%d)", fake.calls())
		}
	})
}

// TestAcceptanceShutdownDuringTranscode: shutdown that begins while ffmpeg is
// still running is observed before the cache install, so the clean output is
// demoted to a provisional copy rather than cached.
func TestAcceptanceShutdownDuringTranscode(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.hold(t, 400*time.Millisecond)
	m, s := newAcceptanceSession(t)

	done := make(chan struct {
		p   string
		err error
	}, 1)
	go func() {
		p, err := m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		done <- struct {
			p   string
			err error
		}{p, err}
	}()

	// Wait until the first attempt's output file exists, then shut down while
	// the fake process is still in its hold.
	tmp := filepath.Join(s.dir, "seg3.ts.tmp.ts")
	deadline := time.Now().Add(10 * time.Second)
	for !dirExists(tmp) {
		if time.Now().After(deadline) {
			t.Fatal("first attempt never wrote its output")
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.BeginShutdown()

	r := <-done
	if r.err != nil {
		t.Fatalf("transcode: %v", r.err)
	}
	if dirExists(cachedPath(s, 3)) {
		t.Errorf("segment cached although shutdown began mid-transcode (served %q)", r.p)
	}
	if !dirExists(r.p) {
		t.Errorf("served path %q does not exist", r.p)
	}
}

// TestAcceptanceConcurrentSameSegment: several simultaneous requests for one
// segment converge on the per-segment lock: ffmpeg runs exactly once, the
// winner installs exactly one cache entry, and every request returns that same
// path. No two requests may each install/overwrite a cache entry.
func TestAcceptanceConcurrentSameSegment(t *testing.T) {
	fake := installFakeFFmpeg(t)
	// A short hold widens the window in which the other requests queue on the
	// segment lock without making the test slow.
	fake.hold(t, 150*time.Millisecond)
	m, s := newAcceptanceSession(t)

	const nReq = 8
	var wg sync.WaitGroup
	results := make([]string, nReq)
	errs := make([]error, nReq)
	start := make(chan struct{})
	for i := 0; i < nReq; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	want := cachedPath(s, 3)
	for i, p := range results {
		if p != want {
			t.Errorf("request %d served %q, want %q", i, p, want)
		}
	}
	if fake.calls() != 1 {
		t.Errorf("ffmpeg ran %d times for %d concurrent requests, want exactly 1", fake.calls(), nReq)
	}
	// Exactly one finished cache entry and no competing/provisional files.
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var tsFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ts") {
			tsFiles = append(tsFiles, e.Name())
		}
	}
	if len(tsFiles) != 1 || tsFiles[0] != "seg3.ts" {
		t.Errorf("session dir segment files = %v, want exactly [seg3.ts]", tsFiles)
	}
}

// TestAcceptanceConcurrentSuspiciousSegment: when every transcode of a segment
// comes back suspicious, no request ever creates the reusable cache entry, and
// no two requests can both install one. Each queued request takes the segment
// lock in turn and is served from its own provisional path; installSegment
// removes the previous request's provisional as the next one is installed, so
// the temporaries never accumulate and no work tmp file lingers.
func TestAcceptanceConcurrentSuspiciousSegment(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.setFirst(t, fixtureNoVideo)
	fake.setRetry(t, fixtureNoVideo) // never repaired, never cached
	fake.hold(t, 50*time.Millisecond)
	m, s := newAcceptanceSession(t)

	const nReq = 6
	var wg sync.WaitGroup
	results := make([]string, nReq)
	start := make(chan struct{})
	for i := 0; i < nReq; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var err error
			results[i], err = m.transcodeSegment(context.Background(), s, 3, segMuxed, 0, segLive)
			if err != nil {
				t.Errorf("request %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	// No request may have produced the reusable cache entry.
	if dirExists(cachedPath(s, 3)) {
		t.Fatal("a suspicious segment was cached")
	}
	// Every request was handed a distinct, provisional (non-cache) path, and
	// the bookkeeping tracks only the survivors: a later install removes the
	// provisional of the request that preceded it rather than leaving residue.
	seen := map[string]bool{}
	for i, p := range results {
		if p == cachedPath(s, 3) || !strings.HasPrefix(filepath.Base(p), "seg3.ts.prov-") {
			t.Errorf("request %d served %q, want a provisional path", i, p)
		}
		if seen[p] {
			t.Errorf("request %d reused provisional %q; each request gets its own path", i, p)
		}
		seen[p] = true
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("work tmp file left behind")
	}
	// Every provisional still on disk is exactly one the session bookkeeping
	// knows about (and will sweep on the next transcode / session removal).
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "seg3.ts.prov-") {
			onDisk = append(onDisk, e.Name())
		}
	}
	s.mu.RLock()
	tracked := append([]string(nil), s.provisional["seg3.ts"]...)
	s.mu.RUnlock()
	if len(tracked) != len(onDisk) {
		t.Errorf("tracked provisionals %v differ from files on disk %v", tracked, onDisk)
	}
}

// TestAcceptanceCancelledRequestLeavesNoTemp: a client that gives up while
// ffmpeg is running surfaces the cancellation and leaves no partial work file
// in the session directory.
func TestAcceptanceCancelledRequestLeavesNoTemp(t *testing.T) {
	fake := installFakeFFmpeg(t)
	fake.hold(t, 5*time.Second) // longer than the context we cancel
	m, s := newAcceptanceSession(t)

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_, err := m.transcodeSegment(ctx, s, 3, segMuxed, 0, segLive)
	if err == nil {
		t.Fatal("want an error after the request context is cancelled")
	}
	if !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		// A wrapped/translated cancellation is acceptable as long as the
		// context really ended; only flag a plainly unrelated error.
		t.Fatalf("err = %v, want a context cancellation", err)
	}
	// Give the killed process a moment to release its output handle, then the
	// deferred cleanup must have removed the partial tmp.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) &&
			!dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if dirExists(filepath.Join(s.dir, "seg3.ts.tmp.ts")) ||
		dirExists(filepath.Join(s.dir, "seg3.ts.retry.tmp.ts")) {
		t.Error("partial tmp file left behind after cancellation")
	}
	if dirExists(cachedPath(s, 3)) {
		t.Error("a cancelled transcode installed a cache entry")
	}
}
