package engine

// End-to-end behaviour tests for source switching and teardown using only
// hand-built in-process MPEG-TS. They cover the guarantees from the failover
// design:
//
//  1. The output encoding stays fixed across alternating source audio
//     codecs; only a video codec change may restart the output process.
//  2. A source whose audio is damaged while PTS keeps advancing is detected
//     within a bounded window and replaced, with no output restart loop.
//  3. An unpublishable source trips a circuit breaker instead of restarting
//     the output forever, and every failed/stopped session fully releases its
//     source goroutines, budget reservations, playback claims and outputs.
//
// A companion test in internal/stream proves rapid re-tuning cannot overlap
// an old controller's cleanup with the new session's startup.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// waitForStatus polls engine status until pred returns true.
func waitForStatus(t *testing.T, eng *Engine, channel string, timeout time.Duration, pred func(Status) bool) Status {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last Status
	for time.Now().Before(deadline) {
		for _, st := range eng.Status() {
			if st.Channel == channel {
				last = st
				if pred(st) {
					return st
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("status condition not met within %s; last=%+v", timeout, last)
	return last
}

func statusOf(eng *Engine, channel string) Status {
	for _, st := range eng.Status() {
		if st.Channel == channel {
			return st
		}
	}
	return Status{Channel: channel}
}

// failSource stops a running source through its registered Copy cancel.
func (h *syntheticHarness) failSource(t *testing.T, id int64) {
	t.Helper()
	h.sourceCancelMu.Lock()
	cancel, ok := h.sourceCancels[id]
	h.sourceCancelMu.Unlock()
	if !ok {
		t.Fatalf("source %d was never started", id)
	}
	cancel()
}

// assertReleased verifies a stopped session left nothing behind.
func (h *syntheticHarness) assertReleased(t *testing.T, wantOutputs int) {
	t.Helper()
	if h.active.Load() != h.closed.Load() {
		t.Fatalf("source goroutines leaked: active=%d closed=%d", h.active.Load(), h.closed.Load())
	}
	if h.budget.Snapshot().Total != 0 {
		t.Fatalf("budget reservations leaked: %+v", h.budget.Snapshot())
	}
	if h.cat.activeClaims() != 0 {
		t.Fatalf("playback claims leaked: %d", h.cat.activeClaims())
	}
	created, closed, _ := h.outputs.snapshot()
	if created != wantOutputs || closed != wantOutputs {
		t.Fatalf("output lifecycle mismatch: created=%d closed=%d want=%d", created, closed, wantOutputs)
	}
}

// TestAudioCodecAlternationNeverRestartsOutput proves the central invariant:
// primary/backup sources may alternate AAC/AC-3/E-AC-3 freely, but the output
// process is created once and never restarted, and the advertised output
// audio codec remains the fixed session encoding throughout.
func TestAudioCodecAlternationNeverRestartsOutput(t *testing.T) {
	streams := []syntheticStream{
		{ID: 1, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
		{ID: 2, VideoCodec: "h264", AudioCodec: "ac3", Height: 720},
		{ID: 3, VideoCodec: "h264", AudioCodec: "eac3", Height: 720},
		{ID: 4, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
	}
	h := newSyntheticHarness("audio-alt", streams)
	eng := h.engine()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	done := make(chan error, 1)
	var delivered atomic.Int64
	go func() {
		done <- eng.Run(ctx, "audio-alt", func([]byte) { delivered.Add(1) })
	}()

	// A primary and a standby become ready; the exact winner depends on the
	// startup race, so the assertions below are order-independent.
	waitForStatus(t, eng, "audio-alt", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Ghost != 0 })
	if created, _, _ := h.outputs.snapshot(); created != 1 {
		t.Fatalf("expected exactly one output at startup, got %d", created)
	}

	// Fail three primaries in turn. Each promotion changes the source audio
	// codec at least once across the sequence, but must never restart output.
	seen := map[int64]bool{}
	for i := 0; i < 3; i++ {
		current := statusOf(eng, "audio-alt").Primary
		if current == 0 || seen[current] {
			t.Fatalf("unexpected primary at step %d: %d seen=%v", i, current, seen)
		}
		seen[current] = true
		h.failSource(t, current)
		waitForStatus(t, eng, "audio-alt", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Primary != current })
	}

	final := statusOf(eng, "audio-alt")
	if final.OutputRestarts != 0 {
		t.Fatalf("audio codec alternation restarted the output: %+v", final)
	}
	if final.Failovers != 3 {
		t.Fatalf("expected three failovers, got %d", final.Failovers)
	}
	if final.AudioCodec != "aac" {
		t.Fatalf("output audio codec not pinned to AAC: %q", final.AudioCodec)
	}
	if final.SourceAudioCodec == "" {
		t.Fatal("source audio codec missing from status")
	}
	created, closed, _ := h.outputs.snapshot()
	if created != 1 || closed != 0 {
		t.Fatalf("output process churned during audio-only failovers: created=%d closed=%d", created, closed)
	}
	if delivered.Load() == 0 {
		t.Fatal("viewer received no media across failovers")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not stop")
	}
	h.assertReleased(t, 1)
}

// TestVideoCodecChangeRestartsOutputOnce guards the other half of the
// contract: an incompatible video codec legitimately needs a fresh output,
// and that restart happens exactly once per codec change, never in a loop.
func TestVideoCodecChangeRestartsOutputOnce(t *testing.T) {
	streams := []syntheticStream{
		{ID: 1, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
		{ID: 2, VideoCodec: "mpeg2video", AudioCodec: "ac3", Height: 576},
		{ID: 3, VideoCodec: "h264", AudioCodec: "eac3", Height: 720},
	}
	h := newSyntheticHarness("video-swap", streams)
	eng := h.engine()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx, "video-swap", func([]byte) {}) }()

	waitForStatus(t, eng, "video-swap", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Ghost != 0 })
	first := statusOf(eng, "video-swap").Primary
	// Fail the first primary; whatever standby is promoted carries a different
	// video codec (two of the three are h264, one mpeg2, so exercise both
	// directions explicitly by failing again until the mpeg2 source has run).
	h.failSource(t, first)
	second := waitForStatus(t, eng, "video-swap", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Primary != first }).Primary

	created, _, _ := h.outputs.snapshot()
	info1, _ := h.stream(first)
	info2, _ := h.stream(second)
	if info1.VideoCodec == info2.VideoCodec {
		// Same video codec: the output must not have restarted.
		if created != 1 {
			t.Fatalf("same video codec restarted output: created=%d", created)
		}
	} else {
		if created != 2 {
			t.Fatalf("video codec change should create exactly one new output, got %d", created)
		}
	}
	if st := statusOf(eng, "video-swap"); st.OutputRestarts != 0 {
		t.Fatalf("a deliberate codec change is not a failure restart: %+v", st)
	}

	// Fail again to cover the remaining video codec, then confirm stability.
	h.failSource(t, second)
	third := waitForStatus(t, eng, "video-swap", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Primary != second }).Primary
	info3, _ := h.stream(third)
	time.Sleep(500 * time.Millisecond)
	created, _, _ = h.outputs.snapshot()
	wantCreated := 1
	if info1.VideoCodec != info2.VideoCodec {
		wantCreated++
	}
	if info2.VideoCodec != info3.VideoCodec {
		wantCreated++
	}
	if created != wantCreated {
		t.Fatalf("output creation count=%d, want %d (one per video codec change)", created, wantCreated)
	}
	if st := statusOf(eng, "video-swap"); st.OutputRestarts != 0 {
		t.Fatalf("stable output entered a restart loop: %+v", st)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not stop")
	}
	h.assertReleased(t, created)
}

// TestCorruptAudioWithAdvancingPTSIsDetectedAndSwitched covers the exact
// failure mode where source timestamps keep progressing but the audio
// elementary stream is damaged. The Analyzer framing check must flag it, the
// unhealthy source must be replaced within a bounded window, and no output
// process restart may occur.
func TestCorruptAudioWithAdvancingPTSIsDetectedAndSwitched(t *testing.T) {
	streams := []syntheticStream{
		{ID: 1, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
		{ID: 2, VideoCodec: "h264", AudioCodec: "ac3", Height: 720},
	}
	h := newSyntheticHarness("corrupt-audio", streams)
	eng := h.engine()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx, "corrupt-audio", func([]byte) {}) }()

	ready := waitForStatus(t, eng, "corrupt-audio", 8*time.Second, func(s Status) bool { return s.Primary != 0 && s.Ghost != 0 })
	badID := ready.Primary
	standbyID := ready.Ghost

	// Damage the primary's audio while its PTS keeps advancing (the generator
	// keeps emitting fresh timestamps; only frame headers are zeroed).
	h.setCorrupt(badID, true)
	started := time.Now()
	switched := waitForStatus(t, eng, "corrupt-audio", 12*time.Second, func(s Status) bool { return s.Primary == standbyID })
	detectedWithin := time.Since(started)

	if switched.OutputRestarts != 0 {
		t.Fatalf("corrupt source audio restarted the output process: %+v", switched)
	}
	if switched.AudioCodec != "aac" {
		t.Fatalf("output codec changed after corrupt-audio failover: %+v", switched)
	}
	// The framing-based detector trips after three invalid frames plus the
	// 100 ms health tick; require a clearly bounded, observable detection time.
	if detectedWithin > 6*time.Second {
		t.Fatalf("corrupt audio took too long to detect: %s", detectedWithin)
	}
	if h.cat.failureCount() == 0 {
		t.Fatal("damaged source was not recorded as a failed health result")
	}
	// After replacement the output stays stable with the healthy source.
	time.Sleep(time.Second)
	if st := statusOf(eng, "corrupt-audio"); st.Primary != standbyID || st.OutputRestarts != 0 {
		t.Fatalf("playback did not stabilise on healthy source: %+v", st)
	}
	created, closed, _ := h.outputs.snapshot()
	if created != 1 || closed != 0 {
		t.Fatalf("output should survive a source-side audio failure: created=%d closed=%d", created, closed)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not stop")
	}
	h.assertReleased(t, 1)
}

// TestUnpublishableSourceTripsBreakerInsteadOfRestartLoop proves that when an
// output process can no longer package the active source's media, the engine
// retries a bounded number of times and then isolates the active source,
// rather than restarting the output forever. A healthy standby takes over and
// playback stabilises with a fresh, working output.
func TestUnpublishableSourceTripsBreakerInsteadOfRestartLoop(t *testing.T) {
	streams := []syntheticStream{
		{ID: 1, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
		{ID: 2, VideoCodec: "h264", AudioCodec: "ac3", Height: 720},
	}
	h := newSyntheticHarness("breaker", streams)
	eng := h.engine()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx, "breaker", func([]byte) {}) }()

	// Establish a stable primary/standby pair with one healthy output.
	ready := waitForStatus(t, eng, "breaker", 10*time.Second, func(s Status) bool { return s.Primary != 0 && s.Ghost != 0 })
	if created, _, _ := h.outputs.snapshot(); created != 1 {
		t.Fatalf("expected one healthy output at startup, got %d", created)
	}
	primaryID := ready.Primary
	standbyID := ready.Ghost

	// Mark the active source unpublishable. Its running output dies and every
	// replacement output built for it fails; the healthy standby's output works.
	h.poisonOutput(primaryID)
	final := waitForStatus(t, eng, "breaker", 35*time.Second, func(s Status) bool { return s.Primary == standbyID })
	if final.Failovers == 0 {
		t.Fatal("healthy standby was not promoted after breaker tripped")
	}
	// The breaker caps consecutive output failures; restarts must never
	// exceed the threshold and the failed source must be recorded.
	if final.OutputRestarts > maxConsecutiveOutputFailures {
		t.Fatalf("output restarted past the breaker threshold: %+v", final)
	}
	if h.cat.failureCount() == 0 {
		t.Fatal("unpublishable source was not recorded as failed")
	}

	// The healthy standby gets a working output; the restart count then freezes.
	time.Sleep(2 * time.Second)
	st := statusOf(eng, "breaker")
	if st.Primary != standbyID {
		t.Fatalf("playback did not move to the healthy standby: %+v", st)
	}
	if st.OutputRestarts > maxConsecutiveOutputFailures {
		t.Fatalf("restart count grew after recovery: %+v", st)
	}
	created, closed, _ := h.outputs.snapshot()
	if created <= 1 || closed != created-1 {
		t.Fatalf("failed outputs were not closed: created=%d closed=%d", created, closed)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not stop")
	}
	h.assertReleased(t, created)
}

// TestSwitchFailureReleasesAllResources covers the case where no healthy
// source exists: the output cannot be sustained, the breaker demotes the only
// source, and stopping the channel still frees every reservation, claim and
// process without leaving anything behind.
func TestSwitchFailureReleasesAllResources(t *testing.T) {
	streams := []syntheticStream{
		{ID: 1, VideoCodec: "h264", AudioCodec: "aac", Height: 720},
	}
	h := newSyntheticHarness("no-recovery", streams)
	eng := h.engine()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx, "no-recovery", func([]byte) {}) }()

	only := waitForStatus(t, eng, "no-recovery", 10*time.Second, func(s Status) bool { return s.Primary != 0 })
	h.poisonOutput(only.Primary)

	// With no standby, the breaker demotes the sole source and the channel
	// waits for a replacement rather than restarting the output forever.
	waitForStatus(t, eng, "no-recovery", 20*time.Second, func(s Status) bool {
		return s.Primary == 0 && h.cat.failureCount() > 0
	})
	if h.budget.Snapshot().Total != 0 {
		t.Fatalf("demoted source kept its budget reservation: %+v", h.budget.Snapshot())
	}
	if h.cat.activeClaims() != 0 {
		t.Fatalf("demoted source kept its playback claim: %d", h.cat.activeClaims())
	}
	if st := statusOf(eng, "no-recovery"); st.OutputRestarts > maxConsecutiveOutputFailures {
		t.Fatalf("single source entered an unbounded restart loop: %+v", st)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not stop after failed switch")
	}
	h.assertReleased(t, h.outputs.created)
}
