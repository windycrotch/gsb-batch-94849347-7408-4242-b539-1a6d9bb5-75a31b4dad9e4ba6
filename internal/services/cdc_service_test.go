package services

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/burnside-project/pg-warehouse/internal/adapters/duckdb"
	"github.com/burnside-project/pg-warehouse/internal/adapters/sqlitestate"
	"github.com/burnside-project/pg-warehouse/internal/domain/warehouse"
	"github.com/burnside-project/pg-warehouse/internal/logging"
	"github.com/burnside-project/pg-warehouse/internal/models"
	"github.com/burnside-project/pg-warehouse/internal/ports"
)

// cdcTestHarness bundles the real adapters (DuckDB + SQLite) with the fake
// PostgreSQL source. Using the real adapters means the tests exercise the
// actual merge transactions and epoch state transitions.
type cdcTestHarness struct {
	t      *testing.T
	ctx    context.Context
	wh     *duckdb.Warehouse
	state  *sqlitestate.Store
	source *fakeCDCSource
	svc    *CDCService
	whPath string
	dbPath string
	cfg    models.CDCCfg
	tables []models.TableConfig
}

func newCDCTestHarness(t *testing.T) *cdcTestHarness {
	t.Helper()
	dir := t.TempDir()
	whPath := filepath.Join(dir, "warehouse.duckdb")
	dbPath := filepath.Join(dir, "state.db")

	ctx := context.Background()
	wh := duckdb.NewWarehouse(whPath)
	if err := wh.Open(ctx); err != nil {
		t.Fatalf("open warehouse: %v", err)
	}
	t.Cleanup(func() { _ = wh.Close() })
	if err := wh.Bootstrap(ctx); err != nil {
		t.Fatalf("bootstrap warehouse: %v", err)
	}

	state, err := sqlitestate.NewStore(dbPath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = state.Close() })

	source := &fakeCDCSource{}
	logger := logging.NewLogger("error", "text")
	svc := NewCDCService(source, wh, state, nil, logger)

	cfg := models.CDCCfg{
		Enabled:          true,
		PublicationName:  "pub",
		SlotName:         "slot",
		Tables:           []string{"public.orders"},
		EpochIntervalSec: 3600, // time-based closing disabled for deterministic tests
		EpochMaxRows:     2,    // small threshold so epochs land quickly
		HealthCheckSec:   3600,
	}
	tables := []models.TableConfig{{Name: "public.orders", PrimaryKey: []string{"id"}}}

	// Pre-create the raw and stage tables as project init would.
	if _, err := wh.DB().ExecContext(ctx,
		`CREATE TABLE raw.orders (id INTEGER, name VARCHAR)`); err != nil {
		t.Fatalf("create raw: %v", err)
	}
	if _, err := wh.DB().ExecContext(ctx,
		`CREATE TABLE stage.orders (id INTEGER, name VARCHAR, "_epoch" BIGINT, "_deleted" BOOLEAN)`); err != nil {
		t.Fatalf("create stage: %v", err)
	}

	return &cdcTestHarness{
		t: t, ctx: ctx, wh: wh, state: state, source: source, svc: svc,
		whPath: whPath, dbPath: dbPath, cfg: cfg, tables: tables,
	}
}

func (h *cdcTestHarness) rawRows() map[int]string {
	h.t.Helper()
	rows, err := h.wh.QueryRows(h.ctx, "SELECT id, name FROM raw.orders ORDER BY id", 1000)
	if err != nil {
		h.t.Fatalf("query raw: %v", err)
	}
	out := make(map[int]string, len(rows))
	for _, r := range rows {
		id, _ := r["id"].(int32)
		name, _ := r["name"].(string)
		out[int(id)] = name
	}
	return out
}

func (h *cdcTestHarness) rawCount() int64 {
	h.t.Helper()
	n, err := h.wh.CountRows(h.ctx, "raw.orders")
	if err != nil {
		h.t.Fatalf("count raw: %v", err)
	}
	return n
}

func (h *cdcTestHarness) stageCount() int64 {
	h.t.Helper()
	n, err := h.wh.CountRows(h.ctx, "stage.orders")
	if err != nil {
		h.t.Fatalf("count stage: %v", err)
	}
	return n
}

func (h *cdcTestHarness) watermark(name string) string {
	h.t.Helper()
	w, err := h.state.GetWatermark(h.ctx, name)
	if err != nil {
		h.t.Fatalf("get watermark %s: %v", name, err)
	}
	if w == nil {
		return ""
	}
	return w.Value
}

// portsEvent is a small builder used to keep event lists readable.
type portsEvent struct {
	lsn  string
	id   int
	name string
}

func (h *cdcTestHarness) eventsFrom(specs []portsEvent) []ports.CDCEvent {
	out := make([]ports.CDCEvent, 0, len(specs))
	for _, sp := range specs {
		out = append(out, ports.CDCEvent{
			Table:     "public.orders",
			Operation: "INSERT",
			LSN:       sp.lsn,
			NewTuple:  map[string]any{"id": sp.id, "name": sp.name},
		})
	}
	return out
}

// runStart executes svc.Start on a cancellable context and cancels it once the
// predicate returns true (or the timeout elapses), then waits for Start to
// return. The returned error is whatever Start returned.
func (h *cdcTestHarness) runStart(events []ports.CDCEvent, timeout time.Duration, until func() bool) error {
	h.source.events = events
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- h.svc.Start(ctx, h.cfg, h.tables, "0/1") }()

	deadline := time.After(timeout)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-deadline:
			cancel()
			select {
			case err := <-done:
				return err
			case <-time.After(5 * time.Second):
				h.t.Fatal("Start did not return after cancellation")
			}
		case <-ticker.C:
			if until != nil && until() {
				cancel()
				return <-done
			}
		}
	}
}

// TestCDC_ConfirmationNeverExceedsLandedEpoch is the core safety invariant:
// while the stream is running, the LSN confirmed back to PostgreSQL must never
// be greater than the end LSN of the latest fully merged epoch. An unmerged
// change can never be acknowledged before it has landed.
func TestCDC_ConfirmationNeverExceedsLandedEpoch(t *testing.T) {
	h := newCDCTestHarness(t)
	h.cfg.EpochMaxRows = 2 // each epoch lands after two rows

	// Gate the second merge call (the epoch covering 0/30 and 0/40) so the
	// test can freeze the pipeline with one epoch landed and the next stuck.
	fw := newFailingWarehouse(h.wh)
	fw.blockMergeCall(2)
	gatedSvc := NewCDCService(h.source, fw, h.state, nil, logging.NewLogger("error", "text"))

	events := h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
		{lsn: "0/20", id: 2, name: "b"}, // first epoch lands at 0/20 and confirms
		{lsn: "0/30", id: 3, name: "c"},
		{lsn: "0/40", id: 4, name: "d"}, // second epoch — merge blocked, unmerged
		{lsn: "0/50", id: 5, name: "e"}, // third, still-open epoch
	})
	h.source.events = events

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startErr := make(chan error, 1)
	go func() { startErr <- gatedSvc.Start(ctx, h.cfg, h.tables, "0/1") }()

	// Wait for the blocked state: two merge calls recorded (the second is held
	// in the gate), exactly one epoch merged, and at least one confirmation.
	deadline := time.After(10 * time.Second)
	tk := time.NewTicker(2 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case err := <-startErr:
			t.Fatalf("Start exited while the second merge was blocked: %v", err)
		case <-deadline:
			t.Fatal("timed out waiting for blocked second merge")
		case <-tk.C:
			if len(fw.calls()) >= 2 {
				merged, _ := h.state.GetLatestMergedEpoch(h.ctx)
				if merged != nil && len(h.source.confirmations()) > 0 {
					goto assertStreaming
				}
			}
		}
	}
assertStreaming:

	// Invariant while streaming: every confirmation is bounded by the first
	// merged epoch's end LSN (0/20); 0/30/0/40 cannot be confirmed because the
	// epoch that covers them is still blocked in its merge.
	for _, lsn := range h.source.confirmations() {
		if warehouse.CompareLSN(lsn, "0/20") > 0 {
			t.Errorf("streaming confirmation %s exceeds latest landed epoch end 0/20", lsn)
		}
	}
	if c := h.watermark("cdc_confirmed_lsn"); warehouse.CompareLSN(c, "0/20") > 0 {
		t.Errorf("persisted confirmed LSN %s exceeds 0/20 while the next epoch is unmerged", c)
	}
	// The second epoch must remain committed (not merged) while blocked.
	committed, _ := h.state.GetCommittedEpochs(h.ctx)
	if len(committed) == 0 {
		t.Error("the blocked epoch should remain in the committed queue")
	}

	// Release the block and shut down gracefully: the blocked epoch then lands
	// and its LSN becomes confirmable, but only once its rows are in raw.
	fw.releaseBlock()
	cancel()
	if err := <-startErr; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown: %v", err)
	}

	landed := h.watermark("cdc_landed_lsn")
	confirmed := h.watermark("cdc_confirmed_lsn")
	if warehouse.CompareLSN(confirmed, landed) > 0 {
		t.Errorf("final confirmed LSN %s > landed %s", confirmed, landed)
	}
	for _, lsn := range h.source.confirmations() {
		if warehouse.CompareLSN(lsn, landed) > 0 {
			t.Errorf("confirmation %s exceeds final landed LSN %s", lsn, landed)
		}
	}

	// All five rows are present with no duplicates once shutdown has landed.
	if h.rawCount() != 5 {
		t.Errorf("raw count = %d, want 5 after graceful shutdown landing", h.rawCount())
	}
	if h.stageCount() != 0 {
		t.Errorf("stage count = %d, want 0 (no residual staged rows)", h.stageCount())
	}
}

// TestCDC_MergeFailureKeepsEpochRetryableAndBlocksLaterEpochs: when a merge
// fails, the epoch must stay committed (not merged), later epochs must not
// overtake it, the process must stop (not skip ahead), and a restart retries
// the same epoch to completion idempotently.
func TestCDC_MergeFailureKeepsEpochRetryableAndBlocksLaterEpochs(t *testing.T) {
	h := newCDCTestHarness(t)

	// Wrap the real warehouse so the first epoch's merge fails permanently for
	// this process; staging inserts still succeed, so the epoch commits.
	fw := newFailingWarehouse(h.wh)
	fw.failMergesForStage("stage.orders", -1)
	failingSvc := NewCDCService(h.source, fw, h.state, nil, logging.NewLogger("error", "text"))

	events := h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
		{lsn: "0/20", id: 2, name: "b"}, // first epoch — its merge is forced to fail
		{lsn: "0/30", id: 3, name: "c"},
		{lsn: "0/40", id: 4, name: "d"}, // would be a later epoch, must never overtake
	})
	h.source.events = events

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startErr := make(chan error, 1)
	go func() { startErr <- failingSvc.Start(ctx, h.cfg, h.tables, "0/1") }()

	select {
	case err := <-startErr:
		if err == nil {
			t.Fatal("expected Start to fail when the epoch merge fails")
		}
		if !errors.Is(err, errEpochLandingFailed) {
			t.Errorf("error = %v, want errEpochLandingFailed sentinel", err)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("Start did not stop after merge failure")
	}

	// Epoch 1 must remain committed (retryable), never marked merged.
	committed, err := h.state.GetCommittedEpochs(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) == 0 || committed[0].ID != 1 {
		t.Fatalf("committed queue = %+v, want epoch 1 retained at head for retry", committed)
	}
	merged, _ := h.state.GetLatestMergedEpoch(h.ctx)
	if merged != nil {
		t.Errorf("no epoch should be merged after failure, got %+v", merged)
	}
	// A later epoch must never have been merged ahead of the failed one.
	failedEpoch := committed[0].ID
	for _, call := range fw.calls() {
		if call.epoch > failedEpoch {
			t.Errorf("epoch %d merge attempted while epoch %d was unmerged (ordering violated)", call.epoch, failedEpoch)
		}
	}
	// Nothing may have been confirmed past the initial fast-seed position.
	for _, lsn := range h.source.confirmations() {
		if lsn != "" && lsn != "0/1" {
			t.Errorf("unexpected confirmation %s after merge failure", lsn)
		}
	}
	// The failed merge is transactional: the epoch's stage rows are retained.
	if h.stageCount() == 0 {
		t.Error("stage rows were lost after failed merge; they must remain for retry")
	}
	// Lock must be released on the fatal exit.
	if held, _ := h.state.GetLockState(h.ctx); held != nil {
		t.Fatalf("lock still held after merge-failure exit: %+v", held)
	}

	// Restart with a healthy warehouse over the same state DB and warehouse.
	// The committed epoch is merged first, before any new streaming begins.
	source2 := &fakeCDCSource{events: nil}
	svc2 := NewCDCService(source2, h.wh, h.state, nil, logging.NewLogger("error", "text"))

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	restartErr := make(chan error, 1)
	go func() { restartErr <- svc2.Start(ctx2, h.cfg, h.tables, "0/1") }()

	deadline := time.After(10 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-restartErr:
			t.Fatalf("restart exited early: %v", err)
		case <-deadline:
			t.Fatal("restart did not merge pending epoch")
		case <-ticker.C:
			eps, _ := h.state.GetCommittedEpochs(h.ctx)
			m, _ := h.state.GetLatestMergedEpoch(h.ctx)
			if len(eps) == 0 && m != nil && m.ID >= 1 {
				cancel2()
				if err := <-restartErr; err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("restart returned unexpected error: %v", err)
				}
				goto done
			}
		}
	}
done:
	// The retried epoch's rows are now in raw, with no duplicates. Rows that
	// were only in the open (uncommitted) epoch are replayed by the stream.
	got := h.rawRows()
	if got[1] != "a" || got[2] != "b" {
		t.Errorf("raw after restart retry = %v, want at least ids 1=a, 2=b from the retried epoch", got)
	}
	if h.stageCount() != 0 {
		t.Errorf("stage rows after retry = %d, want 0", h.stageCount())
	}
	// The failed epoch's end LSN is now landed.
	landedAfter := h.watermark("cdc_landed_lsn")
	if warehouse.CompareLSN(landedAfter, "0/20") < 0 {
		t.Errorf("landed LSN after retry = %q, want at least 0/20", landedAfter)
	}
}

// TestCDC_RestartResumesFromLandedState: after a clean shutdown, a new process
// must stream from the persisted landed LSN — not from an in-memory position —
// and must not re-apply already merged changes.
func TestCDC_RestartResumesFromLandedState(t *testing.T) {
	h := newCDCTestHarness(t)

	firstEvents := h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
		{lsn: "0/20", id: 2, name: "b"}, // epoch lands at 0/20
	})
	err := h.runStart(firstEvents, 10*time.Second, func() bool {
		m, _ := h.state.GetLatestMergedEpoch(h.ctx)
		return m != nil && m.ID >= 1
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("first run: %v", err)
	}

	landed := h.watermark("cdc_landed_lsn")
	if landed != "0/20" {
		t.Fatalf("landed after first run = %q, want 0/20", landed)
	}
	firstRawCount := h.rawCount()
	if firstRawCount != 2 {
		t.Fatalf("raw count after first run = %d, want 2", firstRawCount)
	}

	// Restart with a second fake whose stream includes old events (0/10, 0/20)
	// plus new ones. The start LSN passed to Stream must be the landed 0/20,
	// and the fake's own filtering drops older events anyway.
	source2 := &fakeCDCSource{}
	svc2 := NewCDCService(source2, h.wh, h.state, nil, logging.NewLogger("error", "text"))
	source2.events = h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "STALE"},
		{lsn: "0/20", id: 2, name: "STALE"},
		{lsn: "0/30", id: 3, name: "c"},
		{lsn: "0/40", id: 4, name: "d"}, // new epoch lands at 0/40
	})

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	startErr := make(chan error, 1)
	go func() { startErr <- svc2.Start(ctx2, h.cfg, h.tables, "0/1") }()

	deadline := time.After(10 * time.Second)
	tk := time.NewTicker(5 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case err := <-startErr:
			t.Fatalf("second run exited early: %v", err)
		case <-deadline:
			t.Fatal("second run did not land new epoch")
		case <-tk.C:
			m, _ := h.state.GetLatestMergedEpoch(h.ctx)
			if m != nil && warehouse.CompareLSN(m.EndLSN, "0/40") >= 0 {
				cancel2()
				if err := <-startErr; err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("second run: %v", err)
				}
				goto restartDone
			}
		}
	}
restartDone:

	got := h.rawRows()
	// Stale events must not have overwritten the existing rows.
	if got[1] != "a" || got[2] != "b" {
		t.Errorf("existing rows overwritten on restart: %v", got)
	}
	if got[3] != "c" || got[4] != "d" {
		t.Errorf("new rows missing after restart: %v", got)
	}
	if len(got) != 4 {
		t.Errorf("raw row count = %d, want 4 (no duplicates)", len(got))
	}
	if h.watermark("cdc_landed_lsn") != "0/40" {
		t.Errorf("landed LSN after restart = %q, want 0/40", h.watermark("cdc_landed_lsn"))
	}
}

// TestCDC_LockReleasedOnCancelAndFailure: the execution lock must be free for
// a subsequent acquire after a cancelled run and after a merge-failure exit,
// and a held lock must produce a readable message naming PID and host.
func TestCDC_LockReleasedOnCancelAndFailure(t *testing.T) {
	h := newCDCTestHarness(t)

	events := h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
		{lsn: "0/20", id: 2, name: "b"},
	})
	if err := h.runStart(events, 10*time.Second, func() bool {
		m, _ := h.state.GetLatestMergedEpoch(h.ctx)
		return m != nil
	}); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}

	// Cancelled run must have released the lock.
	held, err := h.state.GetLockState(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if held != nil {
		t.Fatalf("lock still held after cancellation: %+v", held)
	}

	// A second Start while the lock is held must fail with a readable message.
	ok, err := h.state.TryAcquireLock(h.ctx, 4321, "rival-host", time.Hour)
	if err != nil || !ok {
		t.Fatalf("rival acquire: %v %v", ok, err)
	}
	source2 := &fakeCDCSource{}
	svc2 := NewCDCService(source2, h.wh, h.state, nil, logging.NewLogger("error", "text"))
	err = svc2.Start(context.Background(), h.cfg, h.tables, "0/1")
	if err == nil {
		t.Fatal("expected Start to fail while lock is held")
	}
	msg := err.Error()
	for _, want := range []string{"4321", "rival-host"} {
		if !contains(msg, want) {
			t.Errorf("lock error %q does not mention %s", msg, want)
		}
	}
	// The blocked start must not have swallowed the lock or continued silently.
	if err := h.state.ReleaseLock(h.ctx); err != nil {
		t.Fatal(err)
	}

	// Merge-failure exit must also release the lock. Use a warehouse wrapper
	// that deterministically fails the first epoch merge.
	h2 := newCDCTestHarness(t)
	fw2 := newFailingWarehouse(h2.wh)
	fw2.failMergesForStage("stage.orders", -1)
	failingSvc2 := NewCDCService(h2.source, fw2, h2.state, nil, logging.NewLogger("error", "text"))
	h2.source.events = h2.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
		{lsn: "0/20", id: 2, name: "b"},
	})
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	errCh := make(chan error, 1)
	go func() { errCh <- failingSvc2.Start(ctx3, h2.cfg, h2.tables, "0/1") }()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected merge failure")
		}
		if !errors.Is(err, errEpochLandingFailed) {
			t.Errorf("error = %v, want errEpochLandingFailed", err)
		}
	case <-time.After(10 * time.Second):
		cancel3()
		t.Fatal("merge-failure run did not exit")
	}
	held2, err := h2.state.GetLockState(h2.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if held2 != nil {
		t.Fatalf("lock still held after merge-failure exit: %+v", held2)
	}
}

// TestCDC_LagExceededStopsAndAudits: when slot lag passes max_lag_bytes the
// stream must stop and an audit entry named cdc.lag_exceeded must record the
// actual lag and the threshold.
func TestCDC_LagExceededStopsAndAudits(t *testing.T) {
	h := newCDCTestHarness(t)
	h.cfg.MaxLagBytes = 1000
	h.cfg.HealthCheckSec = 0 // default 60s is too slow; force a short interval below
	// The service treats <=0 as 60s, so set an explicit small value.
	h.cfg.HealthCheckSec = 1

	h.source.status = &ports.CDCStatus{
		SlotName: "slot",
		LagBytes: 5000,
	}
	h.source.events = h.eventsFrom([]portsEvent{
		{lsn: "0/10", id: 1, name: "a"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- h.svc.Start(ctx, h.cfg, h.tables, "0/1") }()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected Start to stop when lag exceeds threshold")
		}
		if !contains(err.Error(), "replication lag exceeded") {
			t.Errorf("error %q does not describe lag threshold", err)
		}
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("CDC did not stop on lag threshold")
	}

	entries, err := h.state.GetRecentAuditEntries(h.ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range entries {
		if e.Event == "cdc.lag_exceeded" {
			found = true
			if !contains(e.Message, "5000") || !contains(e.Message, "1000") {
				t.Errorf("audit message %q missing actual lag/threshold", e.Message)
			}
			if !contains(e.Metadata, "5000") || !contains(e.Metadata, "1000") {
				t.Errorf("audit metadata %q missing lag_bytes/max_lag_bytes", e.Metadata)
			}
		}
	}
	if !found {
		t.Fatal("no cdc.lag_exceeded audit entry found")
	}

	// Lock released on the lag-exceeded exit as well.
	held, _ := h.state.GetLockState(h.ctx)
	if held != nil {
		t.Errorf("lock held after lag shutdown: %+v", held)
	}
}

// TestCDC_FastSeedLandsInitialLSN: in fast-seed mode the provided LSN is
// treated as landed immediately, so confirmations can reach it without any
// epoch having been merged.
func TestCDC_FastSeedLandsInitialLSN(t *testing.T) {
	h := newCDCTestHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startErr := make(chan error, 1)
	go func() { startErr <- h.svc.Start(ctx, h.cfg, h.tables, "0/1234") }()

	deadline := time.After(5 * time.Second)
	tk := time.NewTicker(5 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case err := <-startErr:
			t.Fatalf("fast-seed run exited early: %v", err)
		case <-deadline:
			t.Fatal("fast-seed landed watermark never set")
		case <-tk.C:
			if h.watermark("cdc_landed_lsn") == "0/1234" {
				cancel()
				if err := <-startErr; err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("fast-seed shutdown: %v", err)
				}
				return
			}
		}
	}
}

// TestCDC_DeleteTombstonesFlowThroughRaw: DELETE events become tombstones and
// remove the key from raw when their epoch lands.
func TestCDC_DeleteTombstonesFlowThroughRaw(t *testing.T) {
	h := newCDCTestHarness(t)

	// Seed raw directly.
	if err := h.wh.ExecuteSQLWithArgs(h.ctx, `INSERT INTO raw.orders VALUES (7, 'doomed')`); err != nil {
		t.Fatal(err)
	}

	h.source.events = []ports.CDCEvent{
		{
			Table: "public.orders", Operation: "DELETE", LSN: "0/10",
			OldTuple: map[string]any{"id": 7, "name": "doomed"},
		},
		{
			Table: "public.orders", Operation: "INSERT", LSN: "0/20",
			NewTuple: map[string]any{"id": 8, "name": "fresh"},
		},
	}

	err := h.runStart(h.source.events, 10*time.Second, func() bool {
		m, _ := h.state.GetLatestMergedEpoch(h.ctx)
		return m != nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}

	got := h.rawRows()
	if _, ok := got[7]; ok {
		t.Errorf("tombstoned key 7 still present: %v", got)
	}
	if got[8] != "fresh" {
		t.Errorf("expected id 8 'fresh', got %v", got)
	}
	if h.stageCount() != 0 {
		t.Errorf("stage should be empty after merge, got %d rows", h.stageCount())
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

// TestCDC_EpochLandsOnlyAfterAllTablesMerge verifies the multi-table
// invariant: an epoch is "landed" only after it has merged for EVERY
// configured table. While one table's merge is blocked, the epoch must not be
// marked merged, the landed/confirmed LSN must not advance past the previous
// epoch, and releasing the block must converge cleanly.
func TestCDC_EpochLandsOnlyAfterAllTablesMerge(t *testing.T) {
	dir := t.TempDir()
	whPath := filepath.Join(dir, "warehouse.duckdb")
	dbPath := filepath.Join(dir, "state.db")

	ctx := context.Background()
	wh := duckdb.NewWarehouse(whPath)
	if err := wh.Open(ctx); err != nil {
		t.Fatalf("open warehouse: %v", err)
	}
	t.Cleanup(func() { _ = wh.Close() })
	if err := wh.Bootstrap(ctx); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	state, err := sqlitestate.NewStore(dbPath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = state.Close() })

	// Two tables, each with a raw and a stage table.
	for _, tbl := range []string{"orders", "items"} {
		if _, err := wh.DB().ExecContext(ctx,
			`CREATE TABLE raw.`+tbl+` (id INTEGER, name VARCHAR)`); err != nil {
			t.Fatal(err)
		}
		if _, err := wh.DB().ExecContext(ctx,
			`CREATE TABLE stage.`+tbl+` (id INTEGER, name VARCHAR, "_epoch" BIGINT, "_deleted" BOOLEAN)`); err != nil {
			t.Fatal(err)
		}
	}

	cfg := models.CDCCfg{
		Enabled: true, PublicationName: "pub", SlotName: "slot",
		Tables: []string{"public.orders", "public.items"},
		// Disable time-based closing; rely on a single size-threshold epoch.
		EpochIntervalSec: 3600,
		EpochMaxRows:     2,
		HealthCheckSec:   3600,
	}
	tables := []models.TableConfig{
		{Name: "public.orders", PrimaryKey: []string{"id"}},
		{Name: "public.items", PrimaryKey: []string{"id"}},
	}

	fw := newFailingWarehouse(wh)
	source := &fakeCDCSource{}
	svc := NewCDCService(source, fw, state, nil, logging.NewLogger("error", "text"))

	// One change per table in a single epoch (2 rows total reaches the threshold).
	source.events = []ports.CDCEvent{
		{Table: "public.orders", Operation: "INSERT", LSN: "0/10",
			NewTuple: map[string]any{"id": 1, "name": "o1"}},
		{Table: "public.items", Operation: "INSERT", LSN: "0/20",
			NewTuple: map[string]any{"id": 1, "name": "i1"}},
	}
	// Block merges for the items table. Tables are merged in sorted-name order
	// ("public.items" < "public.orders"), so items is attempted first and its
	// block freezes the epoch before orders can be reached.
	fw.blockMergesForTable("stage.items")

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startErr := make(chan error, 1)
	go func() { startErr <- svc.Start(runCtx, cfg, tables, "0/1") }()

	// Wait until the blocked items merge has been entered.
	deadline := time.After(10 * time.Second)
	tk := time.NewTicker(2 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case err := <-startErr:
			t.Fatalf("Start exited while items merge blocked: %v", err)
		case <-deadline:
			t.Fatal("timed out waiting for blocked items merge")
		case <-tk.C:
			sawItems := false
			for _, c := range fw.calls() {
				if c.stageTable == "stage.items" {
					sawItems = true
				}
			}
			if sawItems {
				goto blocked
			}
		}
	}
blocked:

	// Because items (the first table in merge order) is blocked, orders must
	// never have been attempted — the loop cannot advance past the first table.
	for _, c := range fw.calls() {
		if c.stageTable == "stage.orders" {
			t.Errorf("orders merge attempted while items merge was still blocked")
		}
	}

	// The epoch must NOT be merged while items is blocked.
	if m, _ := state.GetLatestMergedEpoch(ctx); m != nil {
		t.Fatalf("epoch marked merged before all tables landed: %+v", m)
	}
	// The epoch remains in the committed queue, retryable.
	committed, _ := state.GetCommittedEpochs(ctx)
	if len(committed) == 0 {
		t.Fatal("epoch should remain committed while a table merge is blocked")
	}
	// No confirmation may advance beyond the initial fast-seed position.
	for _, lsn := range source.confirmations() {
		if lsn != "" && lsn != "0/1" {
			t.Errorf("confirmation %s advanced before all tables landed", lsn)
		}
	}

	// Release the block; the epoch now lands for both tables and confirms.
	fw.releaseBlock()
	cancel()
	if err := <-startErr; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown: %v", err)
	}

	m, _ := state.GetLatestMergedEpoch(ctx)
	if m == nil {
		t.Fatal("epoch never marked merged after both tables landed")
	}
	landed, _ := state.GetWatermark(ctx, "cdc_landed_lsn")
	if landed == nil || warehouse.CompareLSN(landed.Value, "0/20") < 0 {
		t.Errorf("landed LSN = %v, want at least 0/20 after both tables merged", landed)
	}
	// Both raw tables have their row; both stage tables are empty.
	if n, _ := wh.CountRows(ctx, "raw.orders"); n != 1 {
		t.Errorf("raw.orders rows = %d, want 1", n)
	}
	if n, _ := wh.CountRows(ctx, "raw.items"); n != 1 {
		t.Errorf("raw.items rows = %d, want 1", n)
	}
	if n, _ := wh.CountRows(ctx, "stage.orders"); n != 0 {
		t.Errorf("stage.orders rows = %d, want 0", n)
	}
	if n, _ := wh.CountRows(ctx, "stage.items"); n != 0 {
		t.Errorf("stage.items rows = %d, want 0", n)
	}
}
