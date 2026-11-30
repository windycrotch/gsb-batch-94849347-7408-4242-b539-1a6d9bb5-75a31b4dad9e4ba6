package transcoder

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xfrr/goffmpeg"
	"github.com/xfrr/goffmpeg/media"
)

const (
	// testFixture is the 3gp asset shipped with the repository (~40s long).
	testFixture = "../e2e/fixtures/input.3gp"

	// lifecycleTimeout bounds every channel wait so a hang fails the test
	// instead of stalling the whole suite.
	lifecycleTimeout = 30 * time.Second

	// stopGraceInTests is how long a stopped run is allowed to take before we
	// consider the end-signal guarantees broken. It must be larger than
	// stopGracePeriod so the kill fallback itself is covered.
	stopGraceInTests = stopGracePeriod + 10*time.Second
)

// ffmpegAvailable reports whether the acceptance baseline (local
// ffmpeg/ffprobe) is runnable in this environment.
func ffmpegAvailable() bool {
	if _, err := os.Stat(testFixture); err != nil {
		return false
	}
	tr := new(Transcoder)
	return tr.Initialize(testFixture, filepath.Join(os.TempDir(), "goffmpeg-probe.mp4")) == nil
}

// newTestTranscoder builds an initialized transcoder writing into a fresh
// temporary directory. Tests requiring ffmpeg are skipped when it is missing.
func newTestTranscoder(t *testing.T, name string) (*Transcoder, string) {
	t.Helper()
	if !ffmpegAvailable() {
		t.Skip("ffmpeg/ffprobe not available; skipping lifecycle test")
	}

	outputPath := filepath.Join(t.TempDir(), name)
	tr := new(Transcoder)
	require.NoError(t, tr.Initialize(testFixture, outputPath))
	return tr, outputPath
}

// waitProgress drains the progress channel and returns every received value.
// It fails the test if the channel is not closed within lifecycleTimeout.
func drainProgress(t *testing.T, out <-chan Progress) []Progress {
	t.Helper()
	received := make([]Progress, 0)
	done := make(chan struct{})
	go func() {
		for p := range out {
			received = append(received, p)
		}
		close(done)
	}()
	select {
	case <-done:
		return received
	case <-time.After(lifecycleTimeout):
		t.Fatal("progress channel was not closed in time")
		return nil
	}
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err, ok := <-ch:
		if !ok {
			return nil
		}
		return err
	case <-time.After(lifecycleTimeout):
		t.Fatal("error channel was not closed in time")
		return nil
	}
}

// waitChannelClosed fails if ch does not close within the given deadline. It
// works with any receive-only channel.
func waitChannelClosed[T any](t *testing.T, ch <-chan T, timeout time.Duration) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if ok {
			// One value was buffered; keep draining to reach the close.
			for {
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				case <-time.After(timeout):
					t.Fatal("channel not closed in time")
					return
				}
			}
		}
	case <-time.After(timeout):
		t.Fatal("channel not closed in time")
	}
}

func TestTranscoder(t *testing.T) {
	t.Run("#SetWhiteListProtocols", func(t *testing.T) {
		t.Run("Should not set -protocol_whitelist option if it isn't present", func(t *testing.T) {
			ts := Transcoder{}

			ts.SetMediaFile(&media.File{})
			require.NotEqual(t, ts.GetCommand()[0:2], []string{"-protocol_whitelist", "file,http,https,tcp,tls"})
			require.NotContains(t, ts.GetCommand(), "protocol_whitelist")
		})

		t.Run("Should set -protocol_whitelist option if it's present", func(t *testing.T) {
			ts := Transcoder{}

			ts.SetMediaFile(&media.File{})
			ts.SetWhiteListProtocols([]string{"file", "http", "https", "tcp", "tls"})

			require.Equal(t, ts.GetCommand()[0:2], []string{"-protocol_whitelist", "file,http,https,tcp,tls"})
		})
	})
}

func TestParseProgress(t *testing.T) {
	tr := new(Transcoder)
	require.NoError(t, tr.InitializeEmptyTranscoder())
	tr.MediaFile().SetMetadata(media.Metadata{
		Format: media.Format{Duration: "10.000000"},
	})

	t.Run("parses a complete ffmpeg stats line", func(t *testing.T) {
		line := "frame=  150 fps= 15 q=28.0 size=     256kB time=00:00:05.00 bitrate= 419.4kbits/s speed=1x"
		p, ok := parseProgress(line, tr.MediaFile())
		require.True(t, ok)
		assert.Equal(t, "150", p.FramesProcessed)
		assert.Equal(t, "00:00:05.00", p.CurrentTime)
		assert.Equal(t, "419.4kbits/s", p.CurrentBitrate)
		assert.Equal(t, "1x", p.Speed)
		assert.InDelta(t, 50.0, p.Progress, 0.01)
	})

	t.Run("ignores non-progress lines", func(t *testing.T) {
		for _, line := range []string{
			"ffmpeg version 4.4.1",
			"Press [q] to stop, [?] for help",
			"Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'input.3gp':",
			"",
		} {
			_, ok := parseProgress(line, tr.MediaFile())
			assert.False(t, ok, "line should not be parsed as progress: %q", line)
		}
	})

	t.Run("ignores incomplete progress lines", func(t *testing.T) {
		// Missing bitrate= and time=.
		_, ok := parseProgress("frame=   10 fps=0.0 q=0.0", tr.MediaFile())
		assert.False(t, ok)
	})

	t.Run("handles unknown fields without crashing", func(t *testing.T) {
		line := "frame=1 time=00:00:01.00 bitrate=N/A weird= token"
		p, ok := parseProgress(line, tr.MediaFile())
		require.True(t, ok)
		assert.Equal(t, "1", p.FramesProcessed)
	})

	t.Run("zero duration leaves progress at zero (live stream)", func(t *testing.T) {
		live := new(Transcoder)
		require.NoError(t, live.InitializeEmptyTranscoder())
		line := "frame=1 time=00:00:01.00 bitrate=N/A speed=1x"
		p, ok := parseProgress(line, live.MediaFile())
		require.True(t, ok)
		assert.Equal(t, 0.0, p.Progress)
	})
}

// TestOutputBeforeRun ensures Output is a closed channel when nothing ever ran.
func TestOutputBeforeRun(t *testing.T) {
	tr := new(Transcoder)
	out := tr.Output()
	waitChannelClosed(t, out, time.Second)

	// Stop with no running task must be a safe, non-blocking no-op.
	require.NoError(t, tr.Stop())
	require.NoError(t, tr.Stop())
}

// TestRunProducesFileAndProgress covers the happy path: the output file is
// produced and at least one progress event is received.
func TestRunProducesFileAndProgress(t *testing.T) {
	tr, outputPath := newTestTranscoder(t, "progress.mp4")

	errCh := tr.Run(true)
	progress := drainProgress(t, tr.Output())
	require.NoError(t, waitErr(t, errCh))

	assert.GreaterOrEqual(t, len(progress), 1)
	info, err := os.Stat(outputPath)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))
}

// TestStopDuringTranscode is the core lifecycle guarantee: stopping a running
// task closes both the progress channel and the error channel within bounded
// time, and does not leave the process behind.
func TestStopDuringTranscode(t *testing.T) {
	tr, _ := newTestTranscoder(t, "stopped.mp4")
	// Real-time pacing keeps ffmpeg busy long enough to stop it mid-run.
	tr.MediaFile().SetNativeFramerateInput(true)

	errCh := tr.Run(true)
	out := tr.Output()

	var progressCount int32
	readerDone := make(chan struct{})
	go func() {
		for range out {
			atomic.AddInt32(&progressCount, 1)
		}
		close(readerDone)
	}()

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&progressCount) > 0
	}, lifecycleTimeout, 50*time.Millisecond, "expected at least one progress event before stopping")

	stoppedAt := time.Now()
	require.NoError(t, tr.Stop())

	// Both channels must end deterministically and in finite time.
	waitChannelClosed(t, readerDone, stopGraceInTests)
	err := waitErr(t, errCh)
	elapsed := time.Since(stoppedAt)
	assert.Less(t, elapsed, stopGraceInTests, "Stop did not release the run in finite time")

	// A graceful "q" lets ffmpeg finish cleanly (exit code 0); what matters
	// for the lifecycle contract is that both channels ended and no process or
	// blocked goroutine remains.
	_ = err
	assert.Greater(t, atomic.LoadInt32(&progressCount), int32(0))
	require.NotNil(t, tr.Process())
	require.NotNil(t, tr.Process().ProcessState, "process was not reaped after Stop")
	assert.True(t, tr.Process().ProcessState.Exited(), "process still running after Stop")
}

// TestStopIdempotent verifies that calling Stop repeatedly, and after the run
// has already ended, never blocks, errors or double-closes anything.
func TestStopIdempotent(t *testing.T) {
	t.Run("multiple stops while running", func(t *testing.T) {
		tr, _ := newTestTranscoder(t, "idempotent-running.mp4")
		tr.MediaFile().SetNativeFramerateInput(true)

		errCh := tr.Run(true)
		out := tr.Output()

		require.Eventually(t, func() bool {
			select {
			case _, ok := <-out:
				return ok
			default:
				return false
			}
		}, lifecycleTimeout, 50*time.Millisecond)

		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = tr.Stop() }()
		}
		wg.Wait()

		require.NoError(t, waitErr(t, errCh))
		// Stop after completion must remain a safe no-op.
		require.NoError(t, tr.Stop())
		require.NoError(t, tr.Stop())
	})

	t.Run("stop after natural completion", func(t *testing.T) {
		tr, _ := newTestTranscoder(t, "idempotent-done.mp4")
		errCh := tr.Run(false)
		require.NoError(t, waitErr(t, errCh))

		done := make(chan error, 1)
		go func() { done <- tr.Stop() }()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Stop blocked on an already finished task")
		}
	})

	t.Run("stop before start", func(t *testing.T) {
		tr := new(Transcoder)
		require.NoError(t, tr.Stop())
	})
}

// TestReuseAfterStop proves two consecutive Runs on the same instance are fully
// isolated: the second run's progress only reflects the second task and the
// first run's channels stay closed.
func TestReuseAfterStop(t *testing.T) {
	tr, _ := newTestTranscoder(t, "reuse-first.mp4")
	tr.MediaFile().SetNativeFramerateInput(true)

	// First run: stop it in the middle.
	firstErr := tr.Run(true)
	firstOut := tr.Output()

	var firstProgress int32
	firstReaderDone := make(chan struct{})
	go func() {
		for range firstOut {
			atomic.AddInt32(&firstProgress, 1)
		}
		close(firstReaderDone)
	}()

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&firstProgress) > 0
	}, lifecycleTimeout, 50*time.Millisecond)
	require.NoError(t, tr.Stop())
	waitChannelClosed(t, firstReaderDone, stopGraceInTests)
	// The first run ended (graceful quit exits 0); only its completion matters
	// here, not whether ffmpeg considered the partial output an error.
	_ = waitErr(t, firstErr)

	// Immediately reuse the instance for a second, successful transcoding.
	secondOutput := filepath.Join(t.TempDir(), "reuse-second.mp4")
	require.NoError(t, tr.Initialize(testFixture, secondOutput))

	secondErr := tr.Run(true)
	secondOut := tr.Output()

	// The first run's channel must not have been reopened or written to.
	waitChannelClosed(t, firstReaderDone, time.Second)

	secondProgress := drainProgress(t, secondOut)
	require.NoError(t, waitErr(t, secondErr))

	assert.GreaterOrEqual(t, len(secondProgress), 1)
	info, err := os.Stat(secondOutput)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))

	// Every progress value of the second run belongs to the second task:
	// timestamps must be non-empty and monotonically non-decreasing.
	var lastTime string
	for _, p := range secondProgress {
		assert.NotEmpty(t, p.CurrentTime)
		assert.GreaterOrEqual(t, p.CurrentTime, lastTime)
		lastTime = p.CurrentTime
	}
}

// TestOutputPipeReceivesEOFOnStop verifies that a reader of an output pipe is
// unblocked with an end-of-stream when the run is stopped, instead of hanging.
func TestOutputPipeReceivesEOFOnStop(t *testing.T) {
	if !ffmpegAvailable() {
		t.Skip("ffmpeg/ffprobe not available; skipping output pipe test")
	}
	tr := new(Transcoder)
	require.NoError(t, tr.InitializeEmptyTranscoder())
	require.NoError(t, tr.SetInputPath(testFixture))

	pipeReader, err := tr.CreateOutputPipe("mpegts")
	require.NoError(t, err)
	tr.MediaFile().SetNativeFramerateInput(true)

	errCh := tr.Run(true)
	out := tr.Output()

	var gotData int32
	readerDone := make(chan struct{})
	var readErr error
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := pipeReader.Read(buf)
			if n > 0 {
				atomic.AddInt32(&gotData, int32(n))
			}
			if rerr != nil {
				readErr = rerr
				close(readerDone)
				return
			}
		}
	}()

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&gotData) > 0
	}, lifecycleTimeout, 50*time.Millisecond, "expected muxed data on the output pipe")

	// Drain progress concurrently so the run cannot stall on a full channel.
	go func() {
		for range out {
		}
	}()

	require.NoError(t, tr.Stop())

	select {
	case <-readerDone:
		// The pipe reader must have observed an end (io.EOF or closed pipe).
		assert.Error(t, readErr)
	case <-time.After(stopGraceInTests):
		t.Fatal("output pipe reader hung after Stop")
	}
	// Graceful stop may exit cleanly; only the end signal is asserted here.
	_ = waitErr(t, errCh)

	// A stopped pipe is a closed pipe: further reads must return immediately.
	_, err = pipeReader.Read(make([]byte, 1))
	assert.Error(t, err)
}

// TestOutputPipeWithoutReaderStillReleases reproduces the worst-case hang: the
// output pipe consumer never reads, so ffmpeg blocks on stdout. Stop must still
// kill the process and release every channel and pipe.
func TestOutputPipeWithoutReaderStillReleases(t *testing.T) {
	if !ffmpegAvailable() {
		t.Skip("ffmpeg/ffprobe not available; skipping output pipe test")
	}
	tr := new(Transcoder)
	require.NoError(t, tr.InitializeEmptyTranscoder())
	require.NoError(t, tr.SetInputPath(testFixture))

	pipeReader, err := tr.CreateOutputPipe("mpegts")
	require.NoError(t, err)

	errCh := tr.Run(true)
	// Intentionally do NOT read pipeReader and do NOT drain Output.

	// Give ffmpeg time to start and fill the pipe.
	time.Sleep(2 * time.Second)

	stoppedAt := time.Now()
	require.NoError(t, tr.Stop())
	assert.Less(t, time.Since(stoppedAt), stopGraceInTests)
	assert.Error(t, waitErr(t, errCh))

	readDone := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(pipeReader)
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(stopGraceInTests):
		t.Fatal("output pipe never reached end after Stop")
	}
}

// TestRunWithoutProgress keeps the no-progress behavior: no progress values are
// ever sent, the channel closes when the run ends and the error channel still
// reports the result.
func TestRunWithoutProgress(t *testing.T) {
	tr, outputPath := newTestTranscoder(t, "no-progress.mp4")

	errCh := tr.Run(false)
	out := tr.Output()
	select {
	case p, ok := <-out:
		if ok {
			t.Fatalf("unexpected progress value with progress disabled: %+v", p)
		}
	case <-time.After(lifecycleTimeout):
		t.Fatal("progress channel not closed after no-progress run")
	}
	require.NoError(t, waitErr(t, errCh))

	info, err := os.Stat(outputPath)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))
}

// TestProgressReaderSurvivesBadLines makes sure malformed or oversized stderr
// lines neither kill the reading goroutine nor leak it: valid progress after a
// bad line is still delivered and the channel eventually closes.
func TestProgressReaderSurvivesBadLines(t *testing.T) {
	if !ffmpegAvailable() {
		t.Skip("ffmpeg/ffprobe not available; skipping reader test")
	}
	tr := new(Transcoder)
	require.NoError(t, tr.InitializeEmptyTranscoder())
	tr.MediaFile().SetMetadata(media.Metadata{
		Format: media.Format{Duration: "40.666667"},
	})

	goodLine := "frame=  10 fps= 15 q=28.0 size=64kB time=00:00:01.00 bitrate= 500.0kbits/s speed=1x\r"
	oversized := strings.Repeat("x", progressBufferSize+1024) + "\n"
	moreGood := "frame=  20 fps= 15 q=28.0 size=128kB time=00:00:02.00 bitrate= 500.0kbits/s speed=1x\n"

	r, w := io.Pipe()
	out := make(chan Progress, 8)
	done := make(chan struct{})
	go func() {
		tr.readProgress(r, out)
		close(done)
	}()

	_, err := io.WriteString(w, "garbage line without stats\n")
	require.NoError(t, err)
	_, err = io.WriteString(w, goodLine)
	require.NoError(t, err)
	_, err = io.WriteString(w, "partial frame= without the rest\r")
	require.NoError(t, err)
	_, err = io.WriteString(w, oversized)
	require.NoError(t, err)
	_, err = io.WriteString(w, moreGood)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	waitChannelClosed(t, done, lifecycleTimeout)
	close(out)

	received := make([]Progress, 0, len(out))
	for p := range out {
		received = append(received, p)
	}
	require.Len(t, received, 2)
	assert.Equal(t, "10", received[0].FramesProcessed)
	assert.Equal(t, "20", received[1].FramesProcessed)
}

// TestRunStartFailureReportsOnce ensures a command that fails to start still
// closes both channels exactly once and releases the instance for reuse.
func TestRunStartFailureReportsOnce(t *testing.T) {
	if !ffmpegAvailable() {
		t.Skip("ffmpeg/ffprobe not available; skipping start-failure test")
	}
	tr, _ := newTestTranscoder(t, "unstarted.mp4")
	// Point the configuration at a nonexistent binary so Start fails.
	tr.SetConfiguration(brokenConfiguration(t))

	errCh := tr.Run(true)

	err1 := waitErr(t, errCh)
	assert.Error(t, err1)

	// The channel must be closed: a second receive returns immediately.
	select {
	case _, ok := <-errCh:
		assert.False(t, ok, "error channel should be closed after the single result")
	case <-time.After(time.Second):
		t.Fatal("error channel stayed open")
	}
	waitChannelClosed(t, tr.Output(), time.Second)
	require.NoError(t, tr.Stop())
}

// TestConcurrentStopAndDrain exercises the race detector over the full
// stop/drain/reuse sequence.
func TestConcurrentStopAndDrain(t *testing.T) {
	tr, _ := newTestTranscoder(t, "race.mp4")
	tr.MediaFile().SetNativeFramerateInput(true)

	for i := 0; i < 3; i++ {
		errCh := tr.Run(true)
		out := tr.Output()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range out {
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(500 * time.Millisecond)
			_ = tr.Stop()
		}()
		wg.Wait()
		_, _ = <-errCh
	}
}

// brokenConfiguration returns a configuration pointing at a nonexistent ffmpeg
// binary, built through reflection because the path fields are unexported.
func brokenConfiguration(t *testing.T) goffmpeg.Configuration {
	t.Helper()
	cfgValue := reflect.ValueOf(&goffmpeg.Configuration{}).Elem()
	ffmpegField := cfgValue.FieldByName("ffmpegBinPath")
	ffprobeField := cfgValue.FieldByName("ffprobeBinPath")
	reflect.NewAt(ffmpegField.Type(), unsafe.Pointer(ffmpegField.UnsafeAddr())).
		Elem().SetString(filepath.Join(t.TempDir(), "missing-ffmpeg"))
	reflect.NewAt(ffprobeField.Type(), unsafe.Pointer(ffprobeField.UnsafeAddr())).
		Elem().SetString(filepath.Join(t.TempDir(), "missing-ffprobe"))
	return cfgValue.Interface().(goffmpeg.Configuration)
}
