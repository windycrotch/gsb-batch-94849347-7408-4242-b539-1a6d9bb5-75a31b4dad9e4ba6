package stream

// Focused lifecycle tests for rapid re-tuning and full teardown. They
// complement manager_test.go by asserting, under repeated stop/subscribe
// churn, that an old controller's cleanup can never overlap or corrupt a new
// session's startup and that no runner goroutine or viewer slot leaks.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestRapidRetuneSerializesOldCleanupAndNewStartup hammers one channel with
// back-to-back unsubscribe/subscribe cycles while each runner blocks until it
// is actually cancelled. The previous-done barrier in Subscribe must guarantee
// a new controller never starts until the previous one has fully torn down.
func TestRapidRetuneSerializesOldCleanupAndNewStartup(t *testing.T) {
	var starts, stops atomic.Int32
	var overlap atomic.Int32
	var active atomic.Int32

	m := New(4, time.Millisecond, func(ctx context.Context, id string, emit func([]byte)) error {
		starts.Add(1)
		// Track concurrent live runners for the same channel; overlap must
		// never exceed one because cleanup completes before the next starts.
		if n := active.Add(1); n > 1 {
			overlap.Add(1)
		}
		defer active.Add(-1)
		// Emit continuously so a subscriber that joins after the first packet
		// still receives media promptly, mirroring a live stream.
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				stops.Add(1)
				return ctx.Err()
			case <-tick.C:
				emit([]byte{0x47})
			}
		}
	})
	defer m.Close()

	const cycles = 25
	for i := 0; i < cycles; i++ {
		sub, release, err := m.Subscribe("churn", "churn")
		if err != nil {
			t.Fatalf("cycle %d tune failed: %v", i, err)
		}
		select {
		case <-sub:
		case <-time.After(time.Second):
			t.Fatalf("cycle %d received no media", i)
		}
		release()
		// Immediately re-tune. A short idle grace may keep the runner alive,
		// which is fine; the assertion is that any replacement still observes
		// the previous-done barrier and never runs concurrently.
		sub2, release2, err := m.Subscribe("churn", "churn")
		if err != nil {
			t.Fatalf("cycle %d retune failed: %v", i, err)
		}
		select {
		case <-sub2:
		case <-time.After(time.Second):
			t.Fatalf("cycle %d retune received no media", i)
		}
		release2()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if m.Status().Channels == 0 && m.Status().Viewers == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := m.Status(); st.Viewers != 0 || st.Channels != 0 {
		t.Fatalf("slots or channels leaked after churn: %+v", st)
	}
	if overlap.Load() != 0 {
		t.Fatalf("old and new controllers overlapped %d times", overlap.Load())
	}
	if starts.Load() != stops.Load() {
		t.Fatalf("runner lifecycle unbalanced: starts=%d stops=%d", starts.Load(), stops.Load())
	}
}

// TestStopDuringStartupReleasesSlot proves that stopping a channel while its
// controller is still starting (and a viewer is waiting on first media) frees
// the viewer slot immediately so a subsequent tune is admitted, rather than
// leaking the occupancy against the tuner limit.
func TestStopDuringStartupReleasesSlot(t *testing.T) {
	releaseStartup := make(chan struct{})
	var started atomic.Int32
	m := New(1, time.Hour, func(ctx context.Context, id string, emit func([]byte)) error {
		started.Add(1)
		emit([]byte{0x47})
		select {
		case <-releaseStartup:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ctx.Err()
	})
	defer m.Close()

	sub, _, err := m.Subscribe("slow", "slow")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub:
	case <-time.After(time.Second):
		t.Fatal("no first media")
	}
	// Limit of one: while the channel runs, a second tune is rejected.
	if _, _, err := m.Subscribe("other", "other"); err != ErrBusy {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
	// Stopping the first channel must free the slot even though its runner is
	// parked in startup and only unblocks on cancellation.
	if !m.Stop("slow") {
		t.Fatal("stop returned false for an active channel")
	}
	select {
	case _, ok := <-sub:
		if ok {
			t.Fatal("viewer channel was not closed on stop")
		}
	case <-time.After(time.Second):
		t.Fatal("viewer not released on stop")
	}
	// The freed slot admits a new channel immediately.
	sub2, release2, err := m.Subscribe("other", "other")
	if err != nil {
		t.Fatalf("retune after stop not admitted: %v", err)
	}
	select {
	case <-sub2:
	case <-time.After(time.Second):
		t.Fatal("new tune received no media")
	}
	release2()
	if st := m.Status(); st.Viewers != 0 {
		t.Fatalf("viewer slot leaked: %+v", st)
	}
}
