package services

import (
	"context"
	"sync"

	"github.com/burnside-project/pg-warehouse/internal/domain/warehouse"
	"github.com/burnside-project/pg-warehouse/internal/models"
	"github.com/burnside-project/pg-warehouse/internal/ports"
)

// fakeCDCSource is an in-process stand-in for the PostgreSQL logical
// replication adapter. It replays a scripted event stream and records every
// LSN confirmed back to the "server", so tests can assert that confirmations
// never run ahead of landed data.
type fakeCDCSource struct {
	mu sync.Mutex

	// events are replayed in order into the stream channel.
	events []ports.CDCEvent
	// streamErr, if non-nil, is returned by Stream after replaying events
	// (unless the context is cancelled first).
	streamErr error
	// statusErr, if non-nil, makes Status fail (health check backoff case).
	statusErr error
	// status is returned by Status.
	status *ports.CDCStatus

	// confirmedLSNs records every ConfirmLSN call in order.
	confirmedLSNs []string
	// setupCalled / teardownCalled track lifecycle calls.
	setupCalled    int
	teardownCalled int
	closed         bool
}

func (f *fakeCDCSource) Setup(_ context.Context, _ []string, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setupCalled++
	return nil
}

func (f *fakeCDCSource) Teardown(_ context.Context, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teardownCalled++
	return nil
}

func (f *fakeCDCSource) StartSnapshot(_ context.Context, _ string) ([]map[string]any, []models.ColumnInfo, string, error) {
	return nil, nil, "0/0", nil
}

func (f *fakeCDCSource) Stream(ctx context.Context, _, _, startLSN string, events chan<- ports.CDCEvent) error {
	for _, ev := range f.events {
		// Model replication-slot semantics: the server replays only changes
		// strictly after the confirmed position. Events at or before the start
		// LSN have already been delivered and must not be re-emitted.
		if warehouse.CompareLSN(ev.LSN, startLSN) <= 0 {
			continue
		}
		select {
		case events <- ev:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Block until the caller cancels, mirroring a long-lived replication
	// stream, unless the script specifies an error to deliver.
	if f.streamErr != nil {
		return f.streamErr
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeCDCSource) ConfirmLSN(_ context.Context, lsn string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmedLSNs = append(f.confirmedLSNs, lsn)
	return nil
}

func (f *fakeCDCSource) Status(_ context.Context, _ string) (*ports.CDCStatus, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if f.status != nil {
		return f.status, nil
	}
	return &ports.CDCStatus{SlotName: "slot", LagBytes: 0}, nil
}

func (f *fakeCDCSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeCDCSource) confirmations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.confirmedLSNs))
	copy(out, f.confirmedLSNs)
	return out
}
