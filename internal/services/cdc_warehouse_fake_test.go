package services

import (
	"context"
	"fmt"
	"sync"

	"github.com/burnside-project/pg-warehouse/internal/ports"
)

// failingWarehouse wraps a real WarehouseStore and can be configured to fail
// epoch merges deterministically. All other calls delegate unchanged. This
// lets tests simulate a mid-pipeline merge failure without fighting DuckDB's
// own table locks.
type failingWarehouse struct {
	ports.WarehouseStore

	mu sync.Mutex
	// failTable, when non-empty, causes MergeStageToRawForEpoch targeting this
	// stage table to fail failCount times (negative = forever).
	failTable string
	failCount int
	// blockCall, when > 0, blocks the Nth merge call (1-based ordinal) until
	// releaseBlock is invoked. Robust to epoch id numbering.
	blockCall int
	// blockTable, when non-empty, blocks every merge targeting that stage
	// table until releaseBlock is invoked.
	blockTable  string
	blockCh     chan struct{}
	blockClosed bool
	// mergeCalls records every merge attempt (epoch id, stage table) in order.
	mergeCalls []mergeCall
}

type mergeCall struct {
	epoch      int64
	stageTable string
}

func newFailingWarehouse(inner ports.WarehouseStore) *failingWarehouse {
	return &failingWarehouse{WarehouseStore: inner}
}

// blockMergesForEpoch makes the given 1-based merge call ordinal block until
// releaseBlock is invoked.
func (f *failingWarehouse) blockMergeCall(ordinal int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockCall = ordinal
	f.blockCh = make(chan struct{})
	f.blockClosed = false
}

func (f *failingWarehouse) releaseBlock() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blockCh != nil && !f.blockClosed {
		close(f.blockCh)
		f.blockClosed = true
	}
}

// blockMergesForTable blocks every merge targeting the given stage table until
// releaseBlock is invoked.
func (f *failingWarehouse) blockMergesForTable(stageTable string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockTable = stageTable
	f.blockCh = make(chan struct{})
	f.blockClosed = false
}

// failMergesForStage makes merges for the given stage table fail the requested
// number of times; pass -1 to fail until explicitly reset.
func (f *failingWarehouse) failMergesForStage(stageTable string, times int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failTable = stageTable
	f.failCount = times
}

func (f *failingWarehouse) MergeStageToRawForEpoch(ctx context.Context, stageTable, rawTable string, primaryKeys []string, epochID int64) error {
	f.mu.Lock()
	f.mergeCalls = append(f.mergeCalls, mergeCall{epoch: epochID, stageTable: stageTable})
	ordinal := len(f.mergeCalls)

	// Determine whether this call should block.
	var wait <-chan struct{}
	if f.blockCh != nil && !f.blockClosed &&
		((f.blockCall > 0 && ordinal == f.blockCall) ||
			(f.blockTable != "" && stageTable == f.blockTable)) {
		wait = f.blockCh
	}

	shouldFail := f.failTable != "" && stageTable == f.failTable &&
		(f.failCount < 0 || f.failCount > 0)
	if shouldFail && f.failCount > 0 {
		f.failCount--
	}
	f.mu.Unlock()

	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if shouldFail {
		return fmt.Errorf("injected merge failure for %s epoch %d", stageTable, epochID)
	}
	return f.WarehouseStore.MergeStageToRawForEpoch(ctx, stageTable, rawTable, primaryKeys, epochID)
}

func (f *failingWarehouse) calls() []mergeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]mergeCall, len(f.mergeCalls))
	copy(out, f.mergeCalls)
	return out
}

var _ ports.WarehouseStore = (*failingWarehouse)(nil)
