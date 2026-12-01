package duckdb

import (
	"context"
	"testing"
)

// newEpochMergeWarehouse opens a bootstrapped in-memory warehouse and creates
// one raw/stage table pair with the standard CDC metadata columns.
func newEpochMergeWarehouse(t *testing.T, stageTable, rawTable string) (*Warehouse, context.Context) {
	t.Helper()
	ctx := context.Background()
	wh := NewWarehouse("")
	if err := wh.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = wh.Close() })
	if err := wh.Bootstrap(ctx); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := wh.db.ExecContext(ctx,
		`CREATE TABLE `+rawTable+` (id INTEGER, name VARCHAR)`); err != nil {
		t.Fatalf("create raw: %v", err)
	}
	if _, err := wh.db.ExecContext(ctx,
		`CREATE TABLE `+stageTable+` (id INTEGER, name VARCHAR, "_epoch" BIGINT, "_deleted" BOOLEAN)`); err != nil {
		t.Fatalf("create stage: %v", err)
	}
	return wh, ctx
}

func stageRow(id int, name string, epoch int64, deleted bool) map[string]any {
	return map[string]any{
		"id":       id,
		"name":     name,
		"_epoch":   epoch,
		"_deleted": deleted,
	}
}

func rawNamesByID(t *testing.T, wh *Warehouse, ctx context.Context, table string) map[int]string {
	t.Helper()
	rows, err := wh.QueryRows(ctx, "SELECT id, name FROM "+table, 1000)
	if err != nil {
		t.Fatalf("query raw: %v", err)
	}
	out := make(map[int]string, len(rows))
	for _, r := range rows {
		id, _ := r["id"].(int32)
		name, _ := r["name"].(string)
		out[int(id)] = name
	}
	return out
}

// TestMergeEpoch_DedupKeepsLatestRowPerPK: several changes to the same key in
// one epoch collapse to a single raw row carrying the latest value.
func TestMergeEpoch_DedupKeepsLatestRowPerPK(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	rows := []map[string]any{
		stageRow(1, "v1", 1, false),
		stageRow(1, "v2", 1, false),
		stageRow(1, "v3", 1, false),
		stageRow(2, "only", 1, false),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 1); err != nil {
		t.Fatalf("merge: %v", err)
	}

	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if len(got) != 2 {
		t.Fatalf("raw row count = %d, want 2 (PK dedup): %v", len(got), got)
	}
	if got[1] != "v3" {
		t.Errorf("id=1 name = %q, want v3 (latest rowid wins)", got[1])
	}
	if got[2] != "only" {
		t.Errorf("id=2 name = %q, want only", got[2])
	}
}

// TestMergeEpoch_IdempotentReRun: merging the same epoch twice must not create
// duplicate raw rows or leave stage rows behind.
func TestMergeEpoch_IdempotentReRun(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	rows := []map[string]any{
		stageRow(1, "a", 7, false),
		stageRow(1, "b", 7, false),
		stageRow(3, "c", 7, false),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 7); err != nil {
			t.Fatalf("merge run %d: %v", i, err)
		}
	}

	cnt, err := wh.CountRows(ctx, "raw.orders")
	if err != nil {
		t.Fatal(err)
	}
	if cnt != 2 {
		t.Errorf("raw count after repeated merges = %d, want 2", cnt)
	}
	scnt, err := wh.CountRows(ctx, "stage.orders")
	if err != nil {
		t.Fatal(err)
	}
	if scnt != 0 {
		t.Errorf("stage count = %d, want 0 (no residual stage rows)", scnt)
	}
}

// TestMergeEpoch_TombstoneDeletesFromRaw: a deleted row is removed from raw.
func TestMergeEpoch_TombstoneDeletesFromRaw(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	// Seed raw with an existing row.
	if err := wh.ExecuteSQLWithArgs(ctx, `INSERT INTO raw.orders VALUES (1, 'old')`); err != nil {
		t.Fatal(err)
	}

	// Epoch contains a tombstone for id=1 and a live row for id=2.
	rows := []map[string]any{
		stageRow(1, "old", 2, true),
		stageRow(2, "new", 2, false),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 2); err != nil {
		t.Fatalf("merge: %v", err)
	}

	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if _, ok := got[1]; ok {
		t.Errorf("id=1 should have been deleted by tombstone, got %v", got)
	}
	if got[2] != "new" {
		t.Errorf("id=2 name = %q, want new", got[2])
	}
}

// TestMergeEpoch_LaterLiveRowResurrectsTombstonedKey: within one epoch a
// delete followed by a re-insert must end with the key present.
func TestMergeEpoch_LaterLiveRowResurrectsTombstonedKey(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	rows := []map[string]any{
		stageRow(5, "gone", 3, true),
		stageRow(5, "back", 3, false),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 3); err != nil {
		t.Fatalf("merge: %v", err)
	}

	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if got[5] != "back" {
		t.Errorf("id=5 = %v, want resurrected row 'back'", got[5])
	}
}

// TestMergeEpoch_LaterTombstoneWinsOverLiveRow: insert then delete within one
// epoch must end with the key absent.
func TestMergeEpoch_LaterTombstoneWinsOverLiveRow(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	if err := wh.ExecuteSQLWithArgs(ctx, `INSERT INTO raw.orders VALUES (6, 'existing')`); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{
		stageRow(6, "updated", 4, false),
		stageRow(6, "updated", 4, true),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 4); err != nil {
		t.Fatalf("merge: %v", err)
	}

	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if _, ok := got[6]; ok {
		t.Errorf("id=6 should be absent after later tombstone, got %v", got)
	}
}

// TestMergeEpoch_OnlyTouchesItsOwnRows: rows stamped with other epochs in the
// same stage table must survive and remain mergeable later.
func TestMergeEpoch_OnlyTouchesItsOwnRows(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	epoch1 := []map[string]any{stageRow(1, "e1", 1, false)}
	epoch2 := []map[string]any{stageRow(2, "e2", 2, false)}
	if err := wh.InsertRows(ctx, "stage.orders", epoch1); err != nil {
		t.Fatal(err)
	}
	if err := wh.InsertRows(ctx, "stage.orders", epoch2); err != nil {
		t.Fatal(err)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 1); err != nil {
		t.Fatalf("merge epoch 1: %v", err)
	}

	scnt, _ := wh.CountRows(ctx, "stage.orders")
	if scnt != 1 {
		t.Errorf("stage count after epoch 1 = %d, want 1 (epoch 2 row retained)", scnt)
	}
	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if len(got) != 1 || got[1] != "e1" {
		t.Errorf("raw after epoch 1 = %v, want only id=1", got)
	}

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 2); err != nil {
		t.Fatalf("merge epoch 2: %v", err)
	}
	got = rawNamesByID(t, wh, ctx, "raw.orders")
	if len(got) != 2 || got[1] != "e1" || got[2] != "e2" {
		t.Errorf("raw after epoch 2 = %v, want both rows", got)
	}
}

// TestMergeEpoch_FailureRollsBackAndStaysRetryable: an error part-way through
// the merge rolls back every change; raw is untouched and stage still holds the
// epoch's rows, so the same epoch can be retried successfully.
func TestMergeEpoch_FailureRollsBackAndStaysRetryable(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	// Give raw an extra column: the INSERT step fails after the DELETE steps,
	// exercising rollback of an already-executed statement in the transaction.
	if _, err := wh.db.ExecContext(ctx, `ALTER TABLE raw.orders ADD COLUMN extra VARCHAR`); err != nil {
		t.Fatal(err)
	}
	if err := wh.ExecuteSQLWithArgs(ctx, `INSERT INTO raw.orders (id, name, extra) VALUES (9, 'kept', 'x')`); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{
		stageRow(9, "changed", 8, false),
		stageRow(10, "new", 8, false),
	}
	if err := wh.InsertRows(ctx, "stage.orders", rows); err != nil {
		t.Fatal(err)
	}

	err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 8)
	if err == nil {
		t.Fatal("expected merge failure due to raw/stage column mismatch")
	}

	// Raw must be unchanged after rollback.
	got := rawNamesByID(t, wh, ctx, "raw.orders")
	if len(got) != 1 || got[9] != "kept" {
		t.Errorf("raw after failed merge = %v, want unchanged id=9 'kept'", got)
	}
	scnt, _ := wh.CountRows(ctx, "stage.orders")
	if scnt != 2 {
		t.Errorf("stage after failed merge = %d rows, want 2 retained for retry", scnt)
	}

	// Repair the schema so the retry can succeed, then re-run the same epoch.
	if _, err := wh.db.ExecContext(ctx, `ALTER TABLE raw.orders DROP COLUMN extra`); err != nil {
		t.Fatal(err)
	}
	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, 8); err != nil {
		t.Fatalf("retry merge: %v", err)
	}
	got = rawNamesByID(t, wh, ctx, "raw.orders")
	if len(got) != 2 || got[9] != "changed" || got[10] != "new" {
		t.Errorf("raw after retry = %v, want id=9 'changed' and id=10 'new'", got)
	}
	scnt, _ = wh.CountRows(ctx, "stage.orders")
	if scnt != 0 {
		t.Errorf("stage after retry = %d, want 0", scnt)
	}
}

// TestMergeEpoch_MissingStageTableIsNoOp: an epoch spanning a table that simply
// has no staged rows must succeed (the epoch still counts as landed for it).
func TestMergeEpoch_MissingStageTableIsNoOp(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.does_not_exist", "raw.orders", []string{"id"}, 11); err != nil {
		t.Fatalf("missing stage table should be a no-op, got: %v", err)
	}
	cnt, _ := wh.CountRows(ctx, "raw.orders")
	if cnt != 0 {
		t.Errorf("raw count = %d, want 0", cnt)
	}
}

// TestMergeEpoch_RequiresPrimaryKey: without a PK there is no safe merge key,
// so the adapter must return an error instead of silently corrupting data.
func TestMergeEpoch_RequiresPrimaryKey(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", nil, 1); err == nil {
		t.Fatal("expected error when primary keys are empty")
	}
}

// TestMergeEpoch_CompositePrimaryKey: dedup and tombstone logic must work with
// multi-column keys.
func TestMergeEpoch_CompositePrimaryKey(t *testing.T) {
	ctx := context.Background()
	wh := NewWarehouse("")
	if err := wh.Open(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wh.Close() })
	if err := wh.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := wh.db.ExecContext(ctx,
		`CREATE TABLE raw.items (a INTEGER, b INTEGER, note VARCHAR)`); err != nil {
		t.Fatal(err)
	}
	if _, err := wh.db.ExecContext(ctx,
		`CREATE TABLE stage.items (a INTEGER, b INTEGER, note VARCHAR, "_epoch" BIGINT, "_deleted" BOOLEAN)`); err != nil {
		t.Fatal(err)
	}

	rows := []map[string]any{
		{"a": 1, "b": 1, "note": "first", "_epoch": int64(1), "_deleted": false},
		{"a": 1, "b": 1, "note": "second", "_epoch": int64(1), "_deleted": false},
		{"a": 1, "b": 2, "note": "other", "_epoch": int64(1), "_deleted": false},
		{"a": 2, "b": 1, "note": "tomb", "_epoch": int64(1), "_deleted": true},
	}
	if err := wh.InsertRows(ctx, "stage.items", rows); err != nil {
		t.Fatal(err)
	}
	if err := wh.MergeStageToRawForEpoch(ctx, "stage.items", "raw.items", []string{"a", "b"}, 1); err != nil {
		t.Fatalf("merge: %v", err)
	}

	cnt, _ := wh.CountRows(ctx, "raw.items")
	if cnt != 2 {
		t.Errorf("raw count = %d, want 2 composite-key rows", cnt)
	}
	got, err := wh.QueryRows(ctx, `SELECT note FROM raw.items WHERE a = 1 AND b = 1`, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0]["note"] != "second" {
		t.Errorf("composite dedup result = %v, want single 'second'", got)
	}
}

// TestMergeEpoch_SequentialEpochsConverge: end-to-end sequence of inserts,
// updates and deletes across several epochs converges to the expected raw
// contents with no duplicate or residual stage rows.
func TestMergeEpoch_SequentialEpochsConverge(t *testing.T) {
	wh, ctx := newEpochMergeWarehouse(t, "stage.orders", "raw.orders")

	type step struct {
		epoch   int64
		rows    []map[string]any
		wantIDs map[int]string
	}
	steps := []step{
		{1, []map[string]any{
			stageRow(1, "a", 1, false),
			stageRow(2, "b", 1, false),
		}, map[int]string{1: "a", 2: "b"}},
		{2, []map[string]any{
			stageRow(1, "a2", 2, false),
			stageRow(3, "c", 2, false),
		}, map[int]string{1: "a2", 2: "b", 3: "c"}},
		{3, []map[string]any{
			stageRow(2, "b", 3, true),
		}, map[int]string{1: "a2", 3: "c"}},
		{4, []map[string]any{
			stageRow(2, "b-reborn", 4, false),
			stageRow(3, "c2", 4, false),
			stageRow(3, "c3", 4, false),
		}, map[int]string{1: "a2", 2: "b-reborn", 3: "c3"}},
	}

	for _, st := range steps {
		if err := wh.InsertRows(ctx, "stage.orders", st.rows); err != nil {
			t.Fatal(err)
		}
		if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, st.epoch); err != nil {
			t.Fatalf("merge epoch %d: %v", st.epoch, err)
		}
		// Idempotency: re-running the same epoch changes nothing.
		if err := wh.MergeStageToRawForEpoch(ctx, "stage.orders", "raw.orders", []string{"id"}, st.epoch); err != nil {
			t.Fatalf("re-merge epoch %d: %v", st.epoch, err)
		}
		got := rawNamesByID(t, wh, ctx, "raw.orders")
		if len(got) != len(st.wantIDs) {
			t.Errorf("epoch %d: got %v, want %v", st.epoch, got, st.wantIDs)
			continue
		}
		for id, want := range st.wantIDs {
			if got[id] != want {
				t.Errorf("epoch %d: id %d = %q, want %q", st.epoch, id, got[id], want)
			}
		}
		scnt, _ := wh.CountRows(ctx, "stage.orders")
		if scnt != 0 {
			t.Errorf("epoch %d: stage has %d residual rows", st.epoch, scnt)
		}
	}
}
