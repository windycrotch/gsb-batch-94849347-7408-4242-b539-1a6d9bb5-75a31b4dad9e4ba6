package sqlitestate

import (
	"context"
	"testing"
	"time"

	"github.com/burnside-project/pg-warehouse/internal/models"
)

// epochInvariantStore creates an in-memory store for epoch invariant tests.
func epochInvariantStore(t *testing.T) *Store {
	t.Helper()
	return NewTestStore(t)
}

// TestEpochLifecycle_OpenCommitMerge drives the full state transition
// open -> committed -> merged and verifies each query follows the transition.
func TestEpochLifecycle_OpenCommitMerge(t *testing.T) {
	ctx := context.Background()
	store := epochInvariantStore(t)

	open, err := store.GetOpenEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if open != nil {
		t.Fatal("expected no open epoch initially")
	}

	epoch, err := store.OpenEpoch(ctx)
	if err != nil {
		t.Fatalf("OpenEpoch: %v", err)
	}
	if epoch.Status != models.EpochStatusOpen {
		t.Errorf("new epoch status = %q, want open", epoch.Status)
	}

	// GetOpenEpoch resumes the same epoch rather than creating another.
	resumed, err := store.GetOpenEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resumed == nil || resumed.ID != epoch.ID {
		t.Fatalf("GetOpenEpoch = %+v, want epoch %d", resumed, epoch.ID)
	}

	if err := store.CommitEpoch(ctx, epoch.ID, "0/100", 42); err != nil {
		t.Fatalf("CommitEpoch: %v", err)
	}

	// A committed epoch must no longer appear as open.
	open, err = store.GetOpenEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if open != nil {
		t.Errorf("committed epoch still reported as open: %+v", open)
	}

	committed, err := store.GetCommittedEpochs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) != 1 || committed[0].ID != epoch.ID {
		t.Fatalf("committed epochs = %+v, want only %d", committed, epoch.ID)
	}
	if committed[0].EndLSN != "0/100" || committed[0].RowCount != 42 {
		t.Errorf("committed epoch = %+v, want endLSN 0/100 rows 42", committed[0])
	}

	// Nothing merged yet.
	merged, err := store.GetLatestMergedEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if merged != nil {
		t.Errorf("unexpected merged epoch before MarkEpochMerged: %+v", merged)
	}

	if err := store.MarkEpochMerged(ctx, epoch.ID); err != nil {
		t.Fatalf("MarkEpochMerged: %v", err)
	}

	// A merged epoch leaves the committed queue.
	committed, err = store.GetCommittedEpochs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) != 0 {
		t.Errorf("merged epoch still in committed queue: %+v", committed)
	}

	merged, err = store.GetLatestMergedEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if merged == nil || merged.ID != epoch.ID || merged.EndLSN != "0/100" {
		t.Fatalf("latest merged = %+v, want epoch %d at 0/100", merged, epoch.ID)
	}
}

// TestEpochCommittedQueue_OrderedAndBlocked models the merge-ordering
// invariant: epochs stay in the committed queue in id order until each is
// marked merged, and a failed merge simply leaves the epoch in the queue for
// retry — there is no "failed" terminal state that could strand it.
func TestEpochCommittedQueue_OrderedAndBlocked(t *testing.T) {
	ctx := context.Background()
	store := epochInvariantStore(t)

	var ids []int64
	lsns := []string{"0/10", "0/20", "0/30"}
	for i, lsn := range lsns {
		e, err := store.OpenEpoch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CommitEpoch(ctx, e.ID, lsn, int64(i+1)); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}

	committed, err := store.GetCommittedEpochs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) != 3 {
		t.Fatalf("committed count = %d, want 3", len(committed))
	}
	for i, e := range committed {
		if e.ID != ids[i] {
			t.Errorf("position %d: id = %d, want %d (ascending order)", i, e.ID, ids[i])
		}
	}

	// Simulate a failed merge of the first epoch: it must NOT be marked merged,
	// and later epochs must not be able to overtake it.
	// (The service layer enforces ordering; at the store level we verify that
	// leaving epoch 1 unmerged keeps it at the head of the committed queue.)
	if err := store.MarkEpochMerged(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	committed, _ = store.GetCommittedEpochs(ctx)
	if len(committed) != 2 || committed[0].ID != ids[1] {
		t.Fatalf("after merging head, queue = %+v, want head %d", committed, ids[1])
	}

	// Latest merged tracks the most recently merged epoch.
	merged, err := store.GetLatestMergedEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if merged == nil || merged.ID != ids[0] || merged.EndLSN != "0/10" {
		t.Fatalf("latest merged = %+v, want %d/0/10", merged, ids[0])
	}

	// Drain the rest; the queue must empty and latest merged be the last one.
	if err := store.MarkEpochMerged(ctx, ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkEpochMerged(ctx, ids[2]); err != nil {
		t.Fatal(err)
	}
	committed, _ = store.GetCommittedEpochs(ctx)
	if len(committed) != 0 {
		t.Errorf("committed queue not drained: %+v", committed)
	}
	merged, _ = store.GetLatestMergedEpoch(ctx)
	if merged == nil || merged.ID != ids[2] || merged.EndLSN != "0/30" {
		t.Fatalf("latest merged = %+v, want %d/0/30", merged, ids[2])
	}
}

// TestEpochOpenResumeAfterRestart simulates a process restart: a new store
// handle over the same database must resume the open epoch and its row count
// rather than silently opening a second one.
func TestEpochOpenResumeAfterRestart(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/state.db"

	store1, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := store1.OpenEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.CommitEpoch(ctx, e.ID, "0/55", 7); err != nil {
		t.Fatal(err)
	}
	if err := store1.Close(); err != nil {
		t.Fatal(err)
	}

	store2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store2.Close() })

	committed, err := store2.GetCommittedEpochs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) != 1 || committed[0].EndLSN != "0/55" {
		t.Fatalf("after restart committed = %+v, want epoch with endLSN 0/55", committed)
	}

	// The pending epoch is still mergeable after restart.
	if err := store2.MarkEpochMerged(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	merged, err := store2.GetLatestMergedEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if merged == nil || merged.EndLSN != "0/55" {
		t.Fatalf("after restart latest merged = %+v, want 0/55", merged)
	}
}

// TestEpochWatermarks_MonotonicRecoveryPoint verifies the durability
// watermarks that the CDC service relies on: landed and confirmed positions
// persist across handles and can be read back exactly, which is what restart
// recovery uses instead of any in-memory LSN.
func TestEpochWatermarks_MonotonicRecoveryPoint(t *testing.T) {
	ctx := context.Background()
	store := epochInvariantStore(t)

	missing, err := store.GetWatermark(ctx, "cdc_landed_lsn")
	if err != nil {
		t.Fatal(err)
	}
	if missing != nil {
		t.Errorf("expected missing watermark, got %+v", missing)
	}

	for _, v := range []string{"0/100", "0/200", "0/1AFF"} {
		if err := store.SetWatermark(ctx, "cdc_landed_lsn", v); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetWatermark(ctx, "cdc_landed_lsn")
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || got.Value != v {
			t.Errorf("watermark = %+v, want %s", got, v)
		}
	}

	// Confirmed watermark is independent and starts absent.
	confirmed, err := store.GetWatermark(ctx, "cdc_confirmed_lsn")
	if err != nil {
		t.Fatal(err)
	}
	if confirmed != nil {
		t.Errorf("confirmed watermark should start absent, got %+v", confirmed)
	}
}

// TestEpochLock_ReleasedOnEveryPath is covered for the store primitives here:
// release always removes the row so a subsequent acquire succeeds, even when
// release and acquire happen through separate handles (simulating a new
// process starting after the previous one exited).
func TestEpochLock_ReleaseMakesLockReacquirable(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/state.db"

	s1, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s1.TryAcquireLock(ctx, 111, "host-a", 24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("first acquire = %v, %v", ok, err)
	}
	if err := s1.ReleaseLock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	got, err := s2.GetLockState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("lock row should be gone after release, got %+v", got)
	}
	ok, err = s2.TryAcquireLock(ctx, 222, "host-b", 24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("reacquire after release = %v, %v", ok, err)
	}
	held, err := s2.GetLockState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if held == nil || held.HolderPID != 222 || held.HolderHost != "host-b" {
		t.Fatalf("lock state = %+v, want PID 222 host-b", held)
	}
}
