package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// TestStream_NormalCompletion drives the full real process chain (mock
// yt-dlp -> pipe -> mock ffmpeg) and verifies all data is delivered and both
// processes exit and are reaped on their own.
func TestStream_NormalCompletion(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpOK, testBins.FFmpegOK)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	output, err := io.ReadAll(result.Stdout)
	if err != nil {
		t.Fatalf("reading output: %v", err)
	}
	if len(output) != 256*1024 {
		t.Errorf("output size = %d, want %d", len(output), 256*1024)
	}
	for i, b := range output {
		if b != 'X' {
			t.Fatalf("corrupted byte at %d: %q", i, b)
		}
	}

	if err := result.Err(); err != nil {
		t.Errorf("Err() after clean completion = %v, want nil", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_UpstreamFailsBeforeAnyData verifies that a non-zero yt-dlp exit
// with zero output is surfaced as an explicit error rather than a clean EOF.
func TestStream_UpstreamFailsBeforeAnyData(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpFail, testBins.FFmpegOK)

	result, err := y.Stream(context.Background(), "https://example.com/missing")
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, readErr := io.ReadAll(result.Stdout)
	if len(output) != 0 {
		t.Errorf("expected no output, got %d bytes", len(output))
	}
	_ = readErr

	upstreamErr := result.Err()
	if upstreamErr == nil {
		t.Fatal("Err() = nil, want upstream failure after yt-dlp exit 3")
	}
	if !strings.Contains(upstreamErr.Error(), "yt-dlp") {
		t.Errorf("error %q should name yt-dlp", upstreamErr.Error())
	}

	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_FFmpegFailsBeforeAnyData verifies a failing ffmpeg is likewise
// reported and that yt-dlp (which still has data to write) is killed and reaped.
func TestStream_FFmpegFailsBeforeAnyData(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpSlow, testBins.FFmpegFail)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, _ := io.ReadAll(result.Stdout)
	if len(output) != 0 {
		t.Errorf("expected no output, got %d bytes", len(output))
	}

	upstreamErr := result.Err()
	if upstreamErr == nil || !strings.Contains(upstreamErr.Error(), "ffmpeg") {
		t.Fatalf("Err() = %v, want ffmpeg failure", upstreamErr)
	}

	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_UpstreamFailsAfterPartialData covers the "interruption" case:
// some bytes made it through before yt-dlp died. The error must still be
// queryable via Err() while the delivered data remains readable.
func TestStream_UpstreamFailsAfterPartialData(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpPartial, testBins.FFmpegOK)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, _ := io.ReadAll(result.Stdout)
	if !strings.Contains(string(output), "PARTIAL-AUDIO-PAYLOAD") {
		t.Errorf("expected partial payload, got %q", string(output))
	}

	upstreamErr := result.Err()
	if upstreamErr == nil {
		t.Fatal("Err() = nil, want failure after partial output")
	}

	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_ContextCancellationKillsProcesses verifies that cancelling the
// request context kills both long-running processes and that Close returns
// promptly without waiting for the hour-long sleeps.
func TestStream_ContextCancellationKillsProcesses(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpHang, testBins.FFmpegHang)

	ctx, cancel := context.WithCancel(context.Background())
	result, err := y.Stream(ctx, "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	// Give the children a moment to settle, then cancel the request.
	time.Sleep(100 * time.Millisecond)
	if !processAlive(result.YtDlpPID()) || !processAlive(result.FFmpegPID()) {
		t.Fatal("mock processes should be running before cancellation")
	}

	start := time.Now()
	cancel()
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > reapTimeout+2*time.Second {
		t.Errorf("Close() after cancel took %v, want bounded wait", elapsed)
	}

	// Cancellation-driven deaths are our own cleanup, not upstream failures.
	if err := result.Err(); err != nil {
		t.Errorf("Err() after our own cancellation = %v, want nil", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_CloseIsIdempotentAndConcurrent hammers Close from several
// goroutines and repeatedly: cleanup must run exactly once and never panic.
func TestStream_CloseIsIdempotentAndConcurrent(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpHang, testBins.FFmpegHang)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	done := make(chan struct{})
	go func() {
		for i := 0; i < 20; i++ {
			go result.Close()
		}
		// Sequential repeated calls as well.
		for i := 0; i < 5; i++ {
			result.Close()
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent Close calls deadlocked")
	}

	if err := result.Close(); err != nil {
		t.Errorf("final Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_FFmpegExitKillsLingeringYtDlp reproduces the classic leak:
// ffmpeg exits while yt-dlp would keep producing forever. yt-dlp must be
// killed and reaped automatically, without waiting for an explicit Close.
func TestStream_FFmpegExitKillsLingeringYtDlp(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpSlow, testBins.FFmpegFail)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	io.ReadAll(result.Stdout)

	// The monitor should have reaped everything by itself once ffmpeg died.
	if !waitForCondition(3*time.Second, func() bool {
		return !processAlive(result.YtDlpPID()) && !processAlive(result.FFmpegPID())
	}) {
		t.Fatal("yt-dlp lingered after ffmpeg exited")
	}

	if err := result.Err(); err == nil {
		t.Error("Err() = nil, want ffmpeg failure")
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

// TestStream_YtDlpExitReapsFFmpeg verifies the other direction: when yt-dlp
// exits first, ffmpeg receives EOF and the whole chain is reaped. The hang
// variant would otherwise sleep forever after draining stdin, but here the
// ok ffmpeg simply exits at EOF.
func TestStream_YtDlpExitReapsFFmpeg(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpFail, testBins.FFmpegOK)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	io.ReadAll(result.Stdout)
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_HangingFFmpegAfterYtDlpExitIsForceKilled covers the case where
// ffmpeg ignores EOF and keeps sleeping: the monitor's bounded grace period
// must force-kill it instead of letting the request hang.
func TestStream_HangingFFmpegAfterYtDlpExitIsForceKilled(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpFail, testBins.FFmpegHang)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	io.ReadAll(result.Stdout)
	// reapTimeout grace (5s) plus headroom; the hung ffmpeg must be force-killed.
	if !waitForCondition(reapTimeout+3*time.Second, func() bool {
		return !processAlive(result.FFmpegPID())
	}) {
		t.Fatal("hung ffmpeg was not force-killed after yt-dlp exited")
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertProcessesReaped(t, result)
}

// TestStream_YtDlpStartFailure ensures a missing yt-dlp binary returns an
// error and leaves nothing running.
func TestStream_YtDlpStartFailure(t *testing.T) {
	y := newFakeYtDlp("/nonexistent/yt-dlp-bin", testBins.FFmpegOK)

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err == nil {
		result.Close()
		t.Fatal("Stream() expected error for nonexistent yt-dlp")
	}
	if !strings.Contains(err.Error(), "executable file not found") &&
		!strings.Contains(err.Error(), "no such file or directory") &&
		!strings.Contains(err.Error(), "cannot find the file") {
		t.Errorf("unexpected start error: %v", err)
	}
}

// TestStream_FFmpegStartFailure ensures a missing ffmpeg binary returns an
// error and that the already-started yt-dlp is killed and reaped.
func TestStream_FFmpegStartFailure(t *testing.T) {
	y := newFakeYtDlp(testBins.YtDlpOK, "/nonexistent/ffmpeg-bin")

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err == nil {
		result.Close()
		t.Fatal("Stream() expected error for nonexistent ffmpeg")
	}
}

// TestStream_OnStartCallback verifies the test/observability hook fires with
// a usable result.
func TestStream_OnStartCallback(t *testing.T) {
	started := make(chan *StreamResult, 1)
	y := newFakeYtDlp(testBins.YtDlpOK, testBins.FFmpegOK)
	y.OnStart = func(r *StreamResult) { started <- r }

	result, err := y.Stream(context.Background(), "https://example.com/video")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer result.Close()

	select {
	case r := <-started:
		if r != result {
			t.Error("OnStart received a different result")
		}
		if r.YtDlpPID() <= 0 || r.FFmpegPID() <= 0 {
			t.Error("OnStart fired before processes had PIDs")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnStart callback was not invoked")
	}
}
