package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/burnside-project/pg-warehouse/internal/domain/warehouse"
	"github.com/burnside-project/pg-warehouse/internal/logging"
	"github.com/burnside-project/pg-warehouse/internal/models"
	"github.com/burnside-project/pg-warehouse/internal/ports"
)

// errEpochLandingFailed wraps any failure while staging, committing or merging
// an epoch. It is fatal for the current process: reconnecting would resume from
// a received LSN that has not landed and could skip the failed change. The
// committed epoch stays in the state DB and is retried on restart instead.
var errEpochLandingFailed = errors.New("epoch landing failed")

// errLagExceeded signals that replication slot lag passed max_lag_bytes. It is
// fatal: the process must stop rather than keep retaining WAL, and the audit
// trail (cdc.lag_exceeded) is written before returning.
var errLagExceeded = errors.New("replication lag exceeded threshold")

// Watermark names persisted in the state database.
const (
	// watermarkConfirmedLSN is the LSN confirmed back to PostgreSQL.
	// It is bounded by watermarkLandedLSN and must never advance past it.
	watermarkConfirmedLSN = "cdc_confirmed_lsn"
	// watermarkLandedLSN is the end LSN of the latest fully merged epoch:
	// every change up to this position is durably present in the raw tables.
	// Restart recovery streams from this position.
	watermarkLandedLSN = "cdc_landed_lsn"
)

// CDCService handles CDC lifecycle management.
type CDCService struct {
	cdcSource ports.CDCSource
	warehouse ports.WarehouseStore
	state     ports.StateStore
	pgSource  ports.PostgresSource
	logger    *logging.Logger

	// Epoch tracking for CDC writes
	cdcCfg          models.CDCCfg
	cdcTableConfigs map[string]models.TableConfig
	currentEpoch    *models.Epoch
	epochRowCount   int64

	// landedLSN tracks the end LSN of the latest epoch that has been merged
	// into raw for every configured table. Confirmations to PostgreSQL are
	// clamped to this position so an unmerged change can never be acknowledged
	// and then lost to a crash.
	landedLSN string

	// lastReceivedLSN is the highest LSN seen on the wire in the current
	// streaming session. It is reconnect bookkeeping only and is never used
	// for confirmation or recovery — those derive from merged epochs.
	lastReceivedLSN string

	// landingCtx is a detached, deadline-bounded context used for every state
	// and warehouse write involved in landing an epoch (stage inserts, epoch
	// commit/merge, watermarks). Cancellation of the streaming context must
	// not abort an in-flight merge halfway: the DuckDB transaction would roll
	// back safely, but detaching lets the current epoch finish landing so the
	// shutdown state is consistent. The deadline bounds the work anyway.
	landingCtx    context.Context
	landingCancel context.CancelFunc
}

// NewCDCService creates a new CDCService.
func NewCDCService(cdc ports.CDCSource, wh ports.WarehouseStore, state ports.StateStore, pg ports.PostgresSource, logger *logging.Logger) *CDCService {
	return &CDCService{
		cdcSource: cdc,
		warehouse: wh,
		state:     state,
		pgSource:  pg,
		logger:    logger,
	}
}

// Setup creates the publication and replication slot.
func (s *CDCService) Setup(ctx context.Context, cfg models.CDCCfg) error {
	s.logger.Info("setting up CDC: publication=%s slot=%s tables=%v", cfg.PublicationName, cfg.SlotName, cfg.Tables)

	if err := s.cdcSource.Setup(ctx, cfg.Tables, cfg.PublicationName, cfg.SlotName); err != nil {
		_ = s.state.AddAuditEntry(ctx, models.AuditError, models.EventCDCSetup,
			fmt.Sprintf("CDC setup failed: %v", err), nil)
		return fmt.Errorf("CDC setup failed: %w", err)
	}

	for _, table := range cfg.Tables {
		cdcState := &models.CDCState{
			TableName:       table,
			SlotName:        cfg.SlotName,
			PublicationName: cfg.PublicationName,
			Status:          "stopped",
		}
		if err := s.state.UpsertCDCState(ctx, cdcState); err != nil {
			return fmt.Errorf("failed to save CDC state: %w", err)
		}
	}

	_ = s.state.AddAuditEntry(ctx, models.AuditInfo, models.EventCDCSetup,
		"CDC setup complete", map[string]any{
			"publication": cfg.PublicationName,
			"slot":        cfg.SlotName,
			"tables":      cfg.Tables,
		})

	s.logger.Info("CDC setup complete")
	return nil
}

// Teardown drops the publication and replication slot.
func (s *CDCService) Teardown(ctx context.Context, cfg models.CDCCfg) error {
	s.logger.Info("tearing down CDC: publication=%s slot=%s", cfg.PublicationName, cfg.SlotName)

	if err := s.cdcSource.Teardown(ctx, cfg.PublicationName, cfg.SlotName); err != nil {
		return fmt.Errorf("CDC teardown failed: %w", err)
	}

	_ = s.state.AddAuditEntry(ctx, models.AuditInfo, models.EventCDCTeardown,
		"CDC teardown complete", nil)

	s.logger.Info("CDC teardown complete")
	return nil
}

// Status returns the current CDC replication status.
func (s *CDCService) Status(ctx context.Context, cfg models.CDCCfg) (*ports.CDCStatus, []models.CDCState, error) {
	status, err := s.cdcSource.Status(ctx, cfg.SlotName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get slot status: %w", err)
	}

	states, err := s.state.GetAllCDCStates(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get CDC states: %w", err)
	}

	return status, states, nil
}

// Start begins the CDC streaming process.
// If fromLSN is non-empty, the initial snapshot is skipped and all tables are
// set to that LSN. This supports fast-seed workflows where DuckDB has been
// pre-populated via bulk copy (pg_dump, COPY TO, or DuckDB postgres_scan).
func (s *CDCService) Start(ctx context.Context, cfg models.CDCCfg, tableConfigs []models.TableConfig, fromLSN string) error {
	pid := os.Getpid()
	hostname, _ := os.Hostname()

	acquired, err := s.state.TryAcquireLock(ctx, pid, hostname, 24*time.Hour)
	if err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}
	if !acquired {
		lockState, _ := s.state.GetLockState(ctx)
		if lockState != nil {
			return fmt.Errorf("another pg-warehouse process is running (PID %d on %s since %s); refusing to start while the execution lock is held",
				lockState.HolderPID, lockState.HolderHost, lockState.AcquiredAt.Format(time.RFC3339))
		}
		return fmt.Errorf("failed to acquire execution lock")
	}
	// The lock must be released on every exit path — graceful stop, context
	// cancellation, or merge failure. Use a background context so a cancelled
	// request context cannot prevent the release and strand the lock until
	// its 24h TTL expires.
	defer s.releaseLockSafely()

	// Detached context for durability writes so an in-flight epoch merge is not
	// torn down mid-transaction when the stream context is cancelled.
	s.landingCtx, s.landingCancel = context.WithTimeout(context.Background(), 10*time.Minute)
	defer s.landingCancel()

	_ = s.state.AddAuditEntry(ctx, models.AuditInfo, models.EventCDCStart,
		"CDC streaming started", map[string]any{"slot": cfg.SlotName})

	// Store CDC config for epoch management
	s.cdcCfg = cfg

	tableConfigMap := make(map[string]models.TableConfig)
	for _, tc := range tableConfigs {
		tableConfigMap[tc.Name] = tc
	}
	s.cdcTableConfigs = tableConfigMap

	// Phase 1: Fast-seed mode — skip snapshot, set all tables to the provided LSN
	if fromLSN != "" {
		s.logger.Info("fast-seed mode: setting all tables to LSN %s, skipping snapshot", fromLSN)
		for _, table := range cfg.Tables {
			newState := &models.CDCState{
				TableName:       table,
				SlotName:        cfg.SlotName,
				PublicationName: cfg.PublicationName,
				ConfirmedLSN:    fromLSN,
				Status:          "snapshot",
			}
			if err := s.state.UpsertCDCState(ctx, newState); err != nil {
				return fmt.Errorf("failed to set CDC state for %s: %w", table, err)
			}
		}
		// The bulk-loaded data represents everything up to fromLSN, so treat
		// that position as already landed and confirmable.
		if err := s.advanceLandedLSN(ctx, fromLSN); err != nil {
			return err
		}
		_ = s.state.AddAuditEntry(ctx, models.AuditInfo, "cdc.fast_seed",
			fmt.Sprintf("fast-seed: set %d tables to LSN %s", len(cfg.Tables), fromLSN), nil)
	} else {
		// Phase 1 (normal): Initial snapshot for tables not yet synced
		for _, table := range cfg.Tables {
			cdcState, err := s.state.GetCDCState(ctx, table)
			if err != nil {
				return fmt.Errorf("failed to get CDC state for %s: %w", table, err)
			}

			if cdcState == nil || cdcState.ConfirmedLSN == "" {
				s.logger.Info("performing initial snapshot for %s", table)

				rows, columns, snapshotLSN, err := s.cdcSource.StartSnapshot(ctx, table)
				if err != nil {
					return fmt.Errorf("snapshot failed for %s: %w", table, err)
				}

				parts := strings.SplitN(table, ".", 2)
				rawName := table
				if len(parts) == 2 {
					rawName = parts[1]
				}
				rawTable := warehouse.RawTableName(rawName)

				if err := s.warehouse.CreateTableFromRows(ctx, rawTable, rows, columns); err != nil {
					return fmt.Errorf("failed to write snapshot for %s: %w", table, err)
				}

				newState := &models.CDCState{
					TableName:       table,
					SlotName:        cfg.SlotName,
					PublicationName: cfg.PublicationName,
					ConfirmedLSN:    snapshotLSN,
					Status:          "snapshot",
				}
				if err := s.state.UpsertCDCState(ctx, newState); err != nil {
					return fmt.Errorf("failed to update CDC state: %w", err)
				}

				s.logger.Info("snapshot complete for %s: %d rows, LSN=%s", table, len(rows), snapshotLSN)
			}
		}
	}

	// Phase 2: Recover durability state from the state database, never from an
	// in-memory "last received" position. Any epoch that was committed but not
	// merged before the previous process exited is merged now, strictly in id
	// order; a failure here blocks streaming so later epochs cannot jump ahead.
	if err := s.recoverLandedState(ctx); err != nil {
		return err
	}
	if err := s.mergePendingEpochs(ctx, tableConfigMap); err != nil {
		return err
	}

	startLSN, err := s.recoveryStartLSN(ctx, cfg)
	if err != nil {
		return err
	}

	// Phase 3: Stream changes with reconnection
	s.logger.Info("starting CDC stream from LSN %s", startLSN)

	for _, table := range cfg.Tables {
		cs := &models.CDCState{
			TableName:       table,
			SlotName:        cfg.SlotName,
			PublicationName: cfg.PublicationName,
			ConfirmedLSN:    startLSN,
			Status:          "streaming",
		}
		_ = s.state.UpsertCDCState(ctx, cs)
	}

	currentLSN := startLSN
	const maxRetries = 10
	backoff := 1 * time.Second

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if attempt > 0 {
			s.logger.Info("reconnecting CDC stream (attempt %d/%d) from LSN %s in %s",
				attempt, maxRetries, currentLSN, backoff)
			_ = s.state.AddAuditEntry(ctx, models.AuditInfo, "cdc.reconnect",
				fmt.Sprintf("reconnecting attempt %d from LSN %s", attempt, currentLSN), nil)

			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}

			// Exponential backoff: 1s, 2s, 4s, 8s, 16s, 30s max
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}

		lastLSN, streamErr := s.streamOnce(ctx, cfg, currentLSN, tableConfigMap)
		if lastLSN != "" {
			// Track the received position for reconnect bookkeeping only. It is
			// never used for confirmation or recovery — those derive from
			// merged epochs in the state database.
			currentLSN = lastLSN
		}

		// A landing failure (stage write, epoch commit or merge) is fatal for
		// this process. Reconnecting from the received LSN could skip the very
		// change that failed to land. The failed epoch stays committed in the
		// state DB and a future restart retries it from the landed position.
		if streamErr != nil && errors.Is(streamErr, errEpochLandingFailed) {
			s.logger.Error("CDC landing failure, exiting so the epoch can be retried on restart: %v", streamErr)
			_ = s.state.AddAuditEntry(context.Background(), models.AuditError, models.EventCDCError,
				fmt.Sprintf("CDC landing failure: %v", streamErr), nil)
			s.finalizeOnExit()
			_ = s.state.AddAuditEntry(context.Background(), models.AuditError, models.EventCDCStop,
				"CDC stopped after epoch landing failure", nil)
			return streamErr
		}

		// Lag guardrail tripped: stop CDC immediately. The cdc.lag_exceeded
		// audit entry was written inside checkReplicationHealth.
		if streamErr != nil && errors.Is(streamErr, errLagExceeded) {
			s.logger.Error("CDC stopping on replication lag guardrail: %v", streamErr)
			s.finalizeOnExit()
			_ = s.state.AddAuditEntry(context.Background(), models.AuditCritical, models.EventCDCStop,
				fmt.Sprintf("CDC stopped: %v", streamErr), nil)
			return streamErr
		}

		if streamErr == nil || ctx.Err() != nil {
			// Graceful shutdown or clean exit. Land everything still buffered
			// in an open epoch, then confirm only the landed position. Use a
			// detached context: the request context is already cancelled here,
			// and state/warehouse writes must still be allowed to complete.
			s.finalizeOnExit()
			_ = s.state.AddAuditEntry(context.Background(), models.AuditInfo, models.EventCDCStop,
				"CDC streaming stopped", nil)
			return streamErr
		}

		// Recoverable stream error — retry from a position that is safely
		// replayable: the last landed LSN, or the original start LSN when
		// nothing has landed yet. Changes past it that were only staged are
		// replayed by PostgreSQL and merged idempotently, so nothing is
		// skipped or double-applied.
		if s.landedLSN != "" {
			currentLSN = s.landedLSN
		} else {
			currentLSN = startLSN
		}
		s.logger.Error("CDC stream error: %v", streamErr)
		_ = s.state.AddAuditEntry(context.Background(), models.AuditError, models.EventCDCError,
			fmt.Sprintf("CDC stream error (will retry): %v", streamErr), nil)

		// Reset backoff when we have landed data to replay from.
		if s.landedLSN != "" {
			backoff = 1 * time.Second
			attempt = 0
		}
	}

	_ = s.state.AddAuditEntry(context.Background(), models.AuditError, models.EventCDCStop,
		fmt.Sprintf("CDC stopped after %d retries", maxRetries), nil)
	return fmt.Errorf("CDC stream failed after %d reconnection attempts", maxRetries)
}

// finalizeOnExit lands any buffered epoch and confirms the landed position
// using a detached context with its own deadline, so shutdown work completes
// even when the caller's context has been cancelled.
func (s *CDCService) finalizeOnExit() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := s.flushAndLand(ctx, s.cdcTableConfigs); err != nil {
		s.logger.Error("failed to land buffered changes on shutdown: %v", err)
		_ = s.state.AddAuditEntry(ctx, models.AuditError, models.EventCDCError,
			fmt.Sprintf("shutdown merge failed: %v", err), nil)
	}
	if err := s.confirmLandedPosition(ctx); err != nil {
		s.logger.Error("failed to confirm landed LSN on shutdown: %v", err)
	}
}

// releaseLockSafely releases the execution lock with a detached context so a
// cancelled or expired request context cannot block the release.
func (s *CDCService) releaseLockSafely() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.state.ReleaseLock(ctx); err != nil {
		s.logger.Error("failed to release execution lock: %v", err)
	}
}

// recoverLandedState loads the durability watermarks from the state database.
// The landed LSN is the source of truth for both recovery and confirmation.
func (s *CDCService) recoverLandedState(ctx context.Context) error {
	s.landedLSN = ""
	if w, err := s.state.GetWatermark(ctx, watermarkLandedLSN); err != nil {
		return fmt.Errorf("failed to read landed watermark: %w", err)
	} else if w != nil {
		s.landedLSN = w.Value
	}

	// Cross-check with the epochs table: the latest merged epoch must agree
	// with the watermark. If the watermark is missing (older state DBs), derive
	// it from epochs so recovery still works.
	latest, err := s.state.GetLatestMergedEpoch(ctx)
	if err != nil {
		return fmt.Errorf("failed to read latest merged epoch: %w", err)
	}
	if latest != nil && latest.EndLSN != "" {
		if s.landedLSN == "" {
			s.landedLSN = latest.EndLSN
			if err := s.state.SetWatermark(ctx, watermarkLandedLSN, s.landedLSN); err != nil {
				return fmt.Errorf("failed to initialize landed watermark: %w", err)
			}
		} else if warehouse.CompareLSN(latest.EndLSN, s.landedLSN) > 0 {
			// Defensive: epoch bookkeeping is ahead of the watermark, reconcile.
			s.landedLSN = latest.EndLSN
			if err := s.state.SetWatermark(ctx, watermarkLandedLSN, s.landedLSN); err != nil {
				return fmt.Errorf("failed to reconcile landed watermark: %w", err)
			}
		}
	}
	s.logger.Info("recovered landed LSN %s", s.landedLSN)
	return nil
}

// recoveryStartLSN determines where streaming resumes. It is the highest
// position that is safely replayable: the landed position if epochs exist,
// otherwise the minimum per-table snapshot LSN. Streaming re-requests changes
// from this point, so nothing is skipped; already-merged epochs are simply
// not present in the stage tables anymore.
func (s *CDCService) recoveryStartLSN(ctx context.Context, cfg models.CDCCfg) (string, error) {
	if s.landedLSN != "" {
		return s.landedLSN, nil
	}

	startLSN := ""
	allStates, err := s.state.GetAllCDCStates(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get CDC states: %w", err)
	}
	for _, cs := range allStates {
		if cs.ConfirmedLSN != "" {
			if startLSN == "" || warehouse.CompareLSN(cs.ConfirmedLSN, startLSN) < 0 {
				startLSN = cs.ConfirmedLSN
			}
		}
	}
	if startLSN == "" {
		startLSN = "0/0"
	}
	return startLSN, nil
}

// streamOnce runs a single streaming session. Returns the last received LSN
// and any error. The last received LSN is reconnect bookkeeping only; it is
// never confirmed to PostgreSQL until an epoch covering it has been merged.
func (s *CDCService) streamOnce(ctx context.Context, cfg models.CDCCfg, startLSN string, tableConfigMap map[string]models.TableConfig) (string, error) {
	events := make(chan ports.CDCEvent, 1000)
	errCh := make(chan error, 1)

	go func() {
		errCh <- s.cdcSource.Stream(ctx, cfg.SlotName, cfg.PublicationName, startLSN, events)
	}()

	var batch []ports.CDCEvent
	flushTicker := time.NewTicker(1 * time.Second)
	defer flushTicker.Stop()

	confirmTicker := time.NewTicker(10 * time.Second)
	defer confirmTicker.Stop()

	// Health check ticker for lag monitoring
	healthInterval := time.Duration(cfg.HealthCheckSec) * time.Second
	if healthInterval <= 0 {
		healthInterval = 60 * time.Second
	}
	healthTicker := time.NewTicker(healthInterval)
	defer healthTicker.Stop()

	var lastLSN string

	for {
		select {
		case event, ok := <-events:
			if !ok {
				if len(batch) > 0 {
					if err := s.flushBatch(s.landingCtx, batch, tableConfigMap); err != nil {
						return lastLSN, s.landingError(err)
					}
					batch = batch[:0]
				}
				return lastLSN, <-errCh
			}
			batch = append(batch, event)
			lastLSN = event.LSN
			s.lastReceivedLSN = lastLSN

			if len(batch) >= 100 {
				if err := s.flushBatch(s.landingCtx, batch, tableConfigMap); err != nil {
					return lastLSN, s.landingError(err)
				}
				batch = batch[:0]
			}

		case <-flushTicker.C:
			if len(batch) > 0 {
				if err := s.flushBatch(s.landingCtx, batch, tableConfigMap); err != nil {
					return lastLSN, s.landingError(err)
				}
				batch = batch[:0]
			}

		case <-confirmTicker.C:
			// Close and merge any epoch that has reached its thresholds, then
			// confirm only the landed position — never a raw received LSN.
			if s.currentEpoch != nil {
				if err := s.commitEpochIfNeeded(s.landingCtx, lastLSN, tableConfigMap); err != nil {
					return lastLSN, s.landingError(err)
				}
			}
			if err := s.confirmLandedPosition(s.landingCtx); err != nil {
				s.logger.Error("failed to confirm landed LSN: %v", err)
			}

		case <-healthTicker.C:
			if err := s.checkReplicationHealth(ctx, cfg); err != nil {
				// Lag exceeded threshold — flush buffered rows into the open
				// epoch and return the error to trigger shutdown. The epoch
				// stays uncommitted/unmerged, so nothing unlanded is confirmed.
				if len(batch) > 0 {
					if ferr := s.flushBatch(s.landingCtx, batch, tableConfigMap); ferr != nil {
						s.logger.Error("failed to flush batch during lag shutdown: %v", ferr)
					}
					batch = batch[:0]
				}
				return lastLSN, err
			}

		case err := <-errCh:
			if len(batch) > 0 {
				if ferr := s.flushBatch(s.landingCtx, batch, tableConfigMap); ferr != nil {
					s.logger.Error("failed to flush batch on stream end: %v", ferr)
				}
				batch = batch[:0]
			}
			return lastLSN, err
		}
	}
}

// landingError marks a staging/commit/merge failure as fatal for this process.
func (s *CDCService) landingError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %v", errEpochLandingFailed, err)
}

// checkReplicationHealth queries the replication slot lag and returns an error
// if it exceeds the configured MaxLagBytes threshold. This prevents the CDC
// process from running when the PostgreSQL server is at risk of filling its disk
// with retained WAL segments.
func (s *CDCService) checkReplicationHealth(ctx context.Context, cfg models.CDCCfg) error {
	if cfg.MaxLagBytes <= 0 {
		return nil // disabled
	}

	status, err := s.cdcSource.Status(ctx, cfg.SlotName)
	if err != nil {
		s.logger.Warn("health check: failed to query replication status: %v", err)
		return nil // don't kill CDC over a transient status query failure
	}

	if status.LagBytes > cfg.MaxLagBytes {
		msg := fmt.Sprintf(
			"CRITICAL: replication lag (%d bytes / %.1f GB) exceeds max_lag_bytes (%d bytes / %.1f GB). "+
				"Stopping CDC to prevent PostgreSQL disk fill. "+
				"Investigate and resolve before restarting.",
			status.LagBytes, float64(status.LagBytes)/(1024*1024*1024),
			cfg.MaxLagBytes, float64(cfg.MaxLagBytes)/(1024*1024*1024))

		s.logger.Error("%s", msg)
		// Persist with a detached context: this entry must survive even if the
		// streaming context is being cancelled as the guardrail trips.
		auditCtx, auditCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.state.AddAuditEntry(auditCtx, models.AuditCritical, models.EventCDCLagExceeded, msg, map[string]any{
			"event":         models.EventCDCLagExceeded,
			"lag_bytes":     status.LagBytes,
			"max_lag_bytes": cfg.MaxLagBytes,
			"lag_gb":        float64(status.LagBytes) / (1024 * 1024 * 1024),
			"max_lag_gb":    float64(cfg.MaxLagBytes) / (1024 * 1024 * 1024),
			"slot":          cfg.SlotName,
		})
		auditCancel()

		return fmt.Errorf("%w: %d bytes > %d bytes", errLagExceeded, status.LagBytes, cfg.MaxLagBytes)
	}

	// Log healthy status at debug level
	s.logger.Debug("health check: lag=%d bytes (%.1f MB), threshold=%d bytes",
		status.LagBytes, float64(status.LagBytes)/(1024*1024), cfg.MaxLagBytes)

	return nil
}

// flushBatch writes a batch of events into the stage tables under the current
// open epoch. A write failure is returned to the caller instead of being
// swallowed: the affected rows stay absent from stage, the epoch stays open,
// and the stream restarts from the last landed position to replay them.
//
// A batch can contain more events than EpochMaxRows (events drain in bursts).
// When the row threshold is reached mid-batch, the current epoch is committed
// and merged immediately and a fresh epoch opened for the remaining events.
// lastLSN is the highest LSN seen so far and bounds each closed epoch.
func (s *CDCService) flushBatch(ctx context.Context, batch []ports.CDCEvent, tableConfigs map[string]models.TableConfig) error {
	for _, event := range batch {
		// Ensure we have an open epoch for stamping each row.
		if err := s.ensureOpenEpoch(ctx); err != nil {
			return fmt.Errorf("failed to ensure open epoch: %w", err)
		}

		parts := strings.SplitN(event.Table, ".", 2)
		tableName := event.Table
		if len(parts) == 2 {
			tableName = parts[1]
		}
		stageTable := warehouse.StageTableName(tableName)

		var err error
		switch event.Operation {
		case "INSERT":
			if event.NewTuple != nil {
				row := s.injectEpochMetadata(event.NewTuple, false)
				err = s.warehouse.InsertRows(ctx, stageTable, []map[string]any{row})
				if err == nil {
					s.epochRowCount++
				}
			}
		case "UPDATE":
			if event.NewTuple != nil {
				row := s.injectEpochMetadata(event.NewTuple, false)
				err = s.warehouse.InsertRows(ctx, stageTable, []map[string]any{row})
				if err == nil {
					s.epochRowCount++
				}
			}
		case "DELETE":
			// Write tombstone row with _deleted=true to stage
			tc, ok := tableConfigs[event.Table]
			if ok && len(tc.PrimaryKey) > 0 && event.OldTuple != nil {
				row := s.injectEpochMetadata(event.OldTuple, true)
				err = s.warehouse.InsertRows(ctx, stageTable, []map[string]any{row})
				if err == nil {
					s.epochRowCount++
				}
			}
		}

		if err != nil {
			return fmt.Errorf("CDC apply failed for %s %s: %w", event.Operation, event.Table, err)
		}

		// Close and land the epoch as soon as it reaches the row threshold,
		// even in the middle of a large batch. The end LSN is this event's LSN
		// — the furthest position the epoch actually covers — not the batch's
		// overall last LSN, which may belong to a later, still-open epoch.
		if s.epochRowCount >= int64(s.cdcCfg.EpochMaxRows) && s.cdcCfg.EpochMaxRows > 0 {
			if err := s.commitAndMergeEpoch(ctx, event.LSN, tableConfigs); err != nil {
				return err
			}
		}
	}
	return nil
}

// commitAndMergeEpoch commits the current open epoch at endLSN, clears the
// in-memory epoch handle, and merges all pending committed epochs in order.
func (s *CDCService) commitAndMergeEpoch(ctx context.Context, endLSN string, tableConfigs map[string]models.TableConfig) error {
	epochID := s.currentEpoch.ID
	if endLSN == "" {
		endLSN = s.landedLSN
	}
	if err := s.state.CommitEpoch(ctx, epochID, endLSN, s.epochRowCount); err != nil {
		return fmt.Errorf("failed to commit epoch %d: %w", epochID, err)
	}
	s.logger.Info("committed epoch %d (rows=%d, endLSN=%s)", epochID, s.epochRowCount, endLSN)
	s.currentEpoch = nil
	s.epochRowCount = 0
	return s.mergePendingEpochs(ctx, tableConfigs)
}

// injectEpochMetadata copies the tuple and adds _epoch and _deleted metadata columns.
func (s *CDCService) injectEpochMetadata(tuple map[string]any, deleted bool) map[string]any {
	row := make(map[string]any, len(tuple)+2)
	for k, v := range tuple {
		row[k] = v
	}
	row[warehouse.ColEpoch] = s.currentEpoch.ID
	row[warehouse.ColDeleted] = deleted
	return row
}

// ensureOpenEpoch gets or creates an open epoch for the current CDC session.
func (s *CDCService) ensureOpenEpoch(ctx context.Context) error {
	if s.currentEpoch != nil {
		return nil
	}

	// Try to resume an existing open epoch
	epoch, err := s.state.GetOpenEpoch(ctx)
	if err != nil {
		return fmt.Errorf("failed to get open epoch: %w", err)
	}
	if epoch != nil {
		s.currentEpoch = epoch
		s.epochRowCount = epoch.RowCount
		return nil
	}

	// Open a new epoch
	epoch, err = s.state.OpenEpoch(ctx)
	if err != nil {
		return fmt.Errorf("failed to open new epoch: %w", err)
	}
	s.currentEpoch = epoch
	s.epochRowCount = 0
	s.logger.Info("opened new epoch %d", epoch.ID)
	return nil
}

// commitEpochIfNeeded checks if the current epoch should be committed based on
// elapsed time or row count thresholds. If so it commits the epoch and merges
// every committed epoch in order. A merge failure is returned and leaves the
// affected epoch in 'committed' state for retry on the next tick or restart.
func (s *CDCService) commitEpochIfNeeded(ctx context.Context, lastLSN string, tableConfigs map[string]models.TableConfig) error {
	if s.currentEpoch == nil {
		return nil
	}

	elapsed := time.Since(s.currentEpoch.StartedAt)
	intervalExceeded := elapsed >= time.Duration(s.cdcCfg.EpochIntervalSec)*time.Second
	rowsExceeded := s.epochRowCount >= int64(s.cdcCfg.EpochMaxRows)

	if !intervalExceeded && !rowsExceeded {
		return nil
	}

	// end_lsn records the furthest position covered by the epoch's stage rows;
	// nothing past this LSN may be confirmed until it is merged for every table.
	endLSN := lastLSN
	if endLSN == "" {
		endLSN = s.landedLSN
	}
	return s.commitAndMergeEpoch(ctx, endLSN, tableConfigs)
}

// flushAndLand forces the open epoch to commit and merges all pending epochs.
// Used on graceful shutdown so buffered changes become durable before the
// process exits. The epoch closes at the last received LSN when one exists so
// that the landed position covers everything the server has delivered.
func (s *CDCService) flushAndLand(ctx context.Context, tableConfigs map[string]models.TableConfig) error {
	if s.currentEpoch == nil {
		return s.mergePendingEpochs(ctx, tableConfigs)
	}
	// Close at the last received LSN so the landed position covers everything
	// the server has delivered; fall back to the current landed position.
	endLSN := s.lastReceivedLSN
	if endLSN == "" {
		endLSN = s.landedLSN
	}
	return s.commitAndMergeEpoch(ctx, endLSN, tableConfigs)
}

// mergePendingEpochs merges every committed epoch into raw, strictly in epoch
// id order. An epoch counts as landed only after it merges successfully for
// ALL configured tables; only then is it marked merged and the landed LSN
// advanced. On the first failure the loop stops, so a later epoch can never
// land while an earlier one is still pending.
func (s *CDCService) mergePendingEpochs(ctx context.Context, tableConfigs map[string]models.TableConfig) error {
	epochs, err := s.state.GetCommittedEpochs(ctx)
	if err != nil {
		return fmt.Errorf("failed to get committed epochs: %w", err)
	}

	// Iterate tables in a deterministic order so multi-table epochs land
	// reproducibly and the "all tables merged" decision is stable.
	for _, epoch := range epochs {
		for _, tc := range orderedTableConfigs(tableConfigs) {
			tableName := tc.Name
			parts := strings.SplitN(tableName, ".", 2)
			if len(parts) == 2 {
				tableName = parts[1]
			}
			stageTable := warehouse.StageTableName(tableName)
			rawTable := warehouse.RawTableName(tableName)

			if err := s.warehouse.MergeStageToRawForEpoch(ctx, stageTable, rawTable, tc.PrimaryKey, epoch.ID); err != nil {
				s.logger.Error("failed to merge epoch %d for table %s: %v — epoch stays committed and will be retried", epoch.ID, tc.Name, err)
				_ = s.state.AddAuditEntry(ctx, models.AuditError, models.EventCDCError,
					fmt.Sprintf("merge failed for epoch %d table %s: %v", epoch.ID, tc.Name, err),
					map[string]any{"epoch_id": epoch.ID, "table": tc.Name})
				return fmt.Errorf("merge failed for epoch %d table %s: %w", epoch.ID, tc.Name, err)
			}
		}

		// All tables merged: mark landed and advance the durable watermark.
		if err := s.state.MarkEpochMerged(ctx, epoch.ID); err != nil {
			return fmt.Errorf("failed to mark epoch %d as merged: %w", epoch.ID, err)
		}
		if epoch.EndLSN != "" {
			if err := s.advanceLandedLSN(ctx, epoch.EndLSN); err != nil {
				return err
			}
		}
		s.logger.Info("merged epoch %d (landed LSN %s)", epoch.ID, s.landedLSN)
		_ = s.state.AddAuditEntry(ctx, models.AuditInfo, models.EventCDCEpochMerged,
			fmt.Sprintf("epoch %d merged into raw for %d tables", epoch.ID, len(tableConfigs)),
			map[string]any{
				"epoch_id": epoch.ID,
				"end_lsn":  epoch.EndLSN,
				"tables":   len(tableConfigs),
			})

		// Acknowledge the newly landed position immediately so PostgreSQL can
		// release WAL without waiting for the next confirmation tick. This can
		// never overtake landed data because it runs only after the merge above.
		if err := s.confirmLandedPosition(ctx); err != nil {
			s.logger.Error("failed to confirm landed position after epoch %d: %v", epoch.ID, err)
		}
	}
	return nil
}

// orderedTableConfigs returns the table configs sorted by name so multi-table
// epochs are merged in a stable order regardless of map iteration.
func orderedTableConfigs(m map[string]models.TableConfig) []models.TableConfig {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]models.TableConfig, 0, len(names))
	for _, name := range names {
		out = append(out, m[name])
	}
	return out
}

// advanceLandedLSN moves the durable landed watermark forward to lsn. The
// watermark is monotonic: a stale or smaller value can never move it
// backwards, which is what makes restart recovery safe.
func (s *CDCService) advanceLandedLSN(ctx context.Context, lsn string) error {
	if lsn == "" {
		return nil
	}
	if s.landedLSN != "" && warehouse.CompareLSN(lsn, s.landedLSN) <= 0 {
		return nil
	}
	if err := s.state.SetWatermark(ctx, watermarkLandedLSN, lsn); err != nil {
		return fmt.Errorf("failed to persist landed LSN: %w", err)
	}
	s.landedLSN = lsn
	return nil
}

// confirmLandedPosition acknowledges to PostgreSQL only the latest fully
// landed LSN. Even if events far ahead have been received, the confirmation
// never passes the end LSN of the most recently merged epoch, so PostgreSQL
// cannot discard WAL for changes that are not yet durable in raw.
func (s *CDCService) confirmLandedPosition(ctx context.Context) error {
	if s.landedLSN == "" {
		return nil
	}

	// Clamp against the previously confirmed watermark as a second guard:
	// never confirm backwards, and never confirm past landed.
	confirmed := s.landedLSN
	if w, err := s.state.GetWatermark(ctx, watermarkConfirmedLSN); err == nil && w != nil {
		if warehouse.CompareLSN(w.Value, confirmed) > 0 {
			// Existing confirmation is somehow ahead — do not move it back,
			// but do not advance either; surface the inconsistency.
			s.logger.Warn("confirmed LSN %s is ahead of landed LSN %s; holding confirmation", w.Value, confirmed)
			return nil
		}
	} else if err != nil {
		return fmt.Errorf("failed to read confirmed watermark: %w", err)
	}

	if err := s.cdcSource.ConfirmLSN(ctx, confirmed); err != nil {
		return fmt.Errorf("failed to confirm LSN %s: %w", confirmed, err)
	}
	if err := s.state.SetWatermark(ctx, watermarkConfirmedLSN, confirmed); err != nil {
		return fmt.Errorf("failed to persist confirmed watermark: %w", err)
	}

	// Mirror the safe position into per-table CDC state for observability.
	states, err := s.state.GetAllCDCStates(ctx)
	if err != nil {
		return err
	}
	for _, cs := range states {
		cs.ConfirmedLSN = confirmed
		cs.Status = "streaming"
		if err := s.state.UpsertCDCState(ctx, &cs); err != nil {
			return err
		}
	}
	return nil
}

// TeardownSlot drops the replication slot to prevent orphaned WAL accumulation.
// This should be called on CDC exit (graceful or crash) when DropSlotOnExit is enabled.
func (s *CDCService) TeardownSlot(ctx context.Context, cfg models.CDCCfg) {
	s.logger.Info("dropping replication slot %s (drop_slot_on_exit enabled)", cfg.SlotName)
	if err := s.cdcSource.Teardown(ctx, cfg.PublicationName, cfg.SlotName); err != nil {
		s.logger.Error("failed to drop slot %s on exit: %v", cfg.SlotName, err)
		_ = s.state.AddAuditEntry(ctx, "error", "cdc.slot_drop_failed",
			fmt.Sprintf("failed to drop slot on exit: %v", err), nil)
	} else {
		s.logger.Info("dropped replication slot %s successfully", cfg.SlotName)
		_ = s.state.AddAuditEntry(ctx, "info", "cdc.slot_dropped",
			fmt.Sprintf("slot %s dropped on exit to prevent WAL accumulation", cfg.SlotName), nil)
	}
}
