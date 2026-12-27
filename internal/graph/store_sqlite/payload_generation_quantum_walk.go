package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// Only the quantum API batches empty proofs. Hints are transaction-local until
// commit; a canceled statement cannot skip an unproved source on resumption.
type payloadQuantumHints struct {
	step                int
	analysisPointerDone bool
	analysisID          int64
	analysisPhase       int
}

func (p *payloadSweepState) quantumHints() payloadQuantumHints {
	p.mu.Lock()
	defer p.mu.Unlock()
	return payloadQuantumHints{p.step, p.analysisPointerDone, p.analysisID, p.analysisPhase}
}

func (p *payloadSweepState) noteQuantumHints(hints payloadQuantumHints) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.step, p.analysisPointerDone, p.analysisID, p.analysisPhase = hints.step, hints.analysisPointerDone, hints.analysisID, hints.analysisPhase
}

type payloadQuantumGuardKey struct{}

// A quantum is one 16-row chunk because a writer may be waiting for it. When
// the caller knows nobody is — no interactive build queued, no writer on the
// gate — a wide quantum deletes chunks of the learned size (up to the full
// sweep batch) and keeps going within one transaction until
// payloadWideQuantumBudget has passed. A writer that queues meanwhile still
// interrupts the transaction within the writer poll, and it rolls back: its
// deletes (at most the budget's worth) are redone by a later quantum, and the
// writer waits for an interrupt and a rollback, never for the rest of the
// quantum or its commit — an interrupted DELETE takes its whole transaction
// with it, so the deletes could be kept only by finishing the chunk in flight
// first. The WAL pause, crossed after the quantum deleted rows and with no
// writer waiting, ends it instead: what it deleted commits, and the pause
// refuses the next quantum.
const (
	payloadWideQuantumBudget      = 25 * time.Millisecond
	payloadWideQuantumChunkTarget = 8 * time.Millisecond
)

type payloadWideQuantumKey struct{}

// WithWideRetirementQuantum marks ctx for wide retirement quanta: the caller
// has checked that no interactive work waits for the writer.
func WithWideRetirementQuantum(ctx context.Context) context.Context {
	return context.WithValue(ctx, payloadWideQuantumKey{}, true)
}

// WideRetirementQuantumRequested reports the caller's requested width.
// A waiting writer can still narrow or interrupt the transaction.
func WideRetirementQuantumRequested(ctx context.Context) bool {
	wide, _ := ctx.Value(payloadWideQuantumKey{}).(bool)
	return wide
}

// wideRetirementBatch is the chunk size wide quanta learned last.
func (s *Store) wideRetirementBatch() int {
	if batch := int(s.wideSweepBatch.Load()); batch > 0 {
		return batch
	}
	return payloadSweepInitialBatch
}

func payloadQuantumStatementGuard(ctx context.Context) error {
	if s, ok := ctx.Value(payloadQuantumGuardKey{}).(*Store); ok {
		return s.retirementQuantumAdmission(ctx)
	}
	return ctx.Err()
}

// commitsThroughWALPause reports a statement guard's refusal a wide quantum
// ends on and commits through: the WAL pause, crossed after it deleted rows,
// with no writer waiting. Every other refusal rolls the quantum back.
func (s *Store) commitsThroughWALPause(wide bool, removed int64, err error) bool {
	return wide && removed > 0 && errors.Is(err, ErrPayloadSweepBudgetExhausted) && s.writeMu.waiting() == 0
}

// payloadQuantumChunkObserverKey carries a test's observer of every chunk a
// quantum's walk deletes (rows removed), called inside the transaction.
type payloadQuantumChunkObserverKey struct{}

func observePayloadQuantumChunk(ctx context.Context, n int64) {
	if observe, ok := ctx.Value(payloadQuantumChunkObserverKey{}).(func(int64)); ok {
		observe(n)
	}
}

func (s *Store) sweepPayloadQuantumTransaction(ctx context.Context, generationID int64, pass *payloadSweepPass) (err error) {
	companions := s.fenceRetirementCompanions(ctx, generationID)
	defer companions.release()
	var finished retirementCompanions
	// The observer may read from the store, so it runs after the unlock below.
	defer func() {
		for _, companion := range finished {
			s.noteGenerationRetired(companion.row, &companion.seal.sweep)
		}
	}()
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if err := s.retirementQuantumAdmission(ctx); err != nil {
		return err
	}
	committed := false
	ctx, stop := s.preemptRetirementQuantum(ctx)
	defer stop()
	defer func() {
		if !committed && err != nil && errors.Is(context.Cause(ctx), ErrPayloadRetirementWriteWanted) {
			err = ErrPayloadRetirementWriteWanted
		}
	}()
	wide := WideRetirementQuantumRequested(ctx) && s.writeMu.waiting() == 0
	batch := payloadSweepMinBatch
	if wide {
		batch = s.wideRetirementBatch()
	}
	ctx = context.WithValue(ctx, payloadQuantumGuardKey{}, s)
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	transactionStarted := payloadQuantumNow(ctx)
	if err := payloadQuantumStatementGuard(ctx); err != nil {
		return err
	}
	retiring, err := payloadGenerationRetiringTx(ctx, tx, generationID)
	if err != nil {
		return err
	}
	if !retiring {
		return fmt.Errorf("payload generation gc: generation %d left the retiring state", generationID)
	}
	walk := &payloadQuantumWalk{store: s, wide: wide, batch: batch, started: transactionStarted}
	state := pass.state
	hints := state.quantumHints()
	advanced, err := walk.run(ctx, tx, generationID, &hints)
	if err != nil {
		return err
	}
	// The rest of the budget goes to the companions, in this same transaction:
	// small generations share most of the pages their rows sit on, and a
	// transaction logs a page once however many of them it clears.
	catalogWrite := func() {}
	if walk.finished(hints) && len(companions) > 0 && walk.wide {
		if err := walk.retireWithCompanions(ctx, tx, generationID, pass, companions); err != nil {
			return err
		}
		if pass.retired != nil {
			catalogWrite = s.beginCatalogWrite()
		}
	}
	removed := walk.removed
	if err := payloadQuantumStatementGuard(ctx); err != nil && !s.commitsThroughWALPause(wide, removed, err) {
		return err
	}
	err = tx.Commit()
	catalogWrite()
	if err != nil {
		pass.retired = nil
		return err
	}
	committed = true
	viewmetrics.Count(viewmetrics.RetirementQuantaTotal)
	state.noteQuantumHints(hints)
	pass.spend(removed)
	pass.budget.quantum.StepsAdvanced += advanced
	if removed > 0 {
		s.constantInputCounter(generationID).Add(1)
	}
	for _, companion := range companions {
		pass.companionRows += companion.removed
	}
	finished = s.finishRetiredCompanions(companions, pass.budget.quantum)
	if !walk.finished(hints) {
		return fmt.Errorf("%w: generation %d", ErrPayloadSweepBudgetExhausted, generationID)
	}
	return nil
}

// payloadQuantumWalk deletes payload rows inside one quantum transaction. It
// is shared by every generation that transaction serves, so its row count and
// its clock bound the transaction and not one generation.
type payloadQuantumWalk struct {
	store   *Store
	wide    bool
	batch   int
	started time.Time
	removed int64
}

// finished reports that hints has walked every step of its generation.
func (w *payloadQuantumWalk) finished(hints payloadQuantumHints) bool {
	return hints.step >= payloadQuantumSteps()
}

// spent reports that a wide quantum has deleted rows for its whole budget.
func (w *payloadQuantumWalk) spent(ctx context.Context) bool {
	return w.wide && w.removed > 0 && payloadQuantumNow(ctx).Sub(w.started) >= w.store.wideQuantumBudget()
}

func payloadQuantumSteps() int {
	return 1 + len(generationFTSDocidMaps) + len(payloadSweepTables()) + 2
}

// run walks one generation's steps from hints until they are finished, the
// budget is spent or, in a narrow quantum, one chunk is deleted.
func (w *payloadQuantumWalk) run(ctx context.Context, tx *sql.Tx, generationID int64, hints *payloadQuantumHints) (advanced int, err error) {
	ctx = context.WithValue(ctx, sweepBatchKey{}, w.batch)
	tables := payloadSweepTables()
	totalSteps := payloadQuantumSteps()
	if hints.step < 0 || hints.step > totalSteps {
		hints.step = 0
	}
walk:
	for hints.step < totalSteps {
		// A queued writer is the guard's to refuse: the quantum rolls back.
		if w.spent(ctx) {
			break
		}
		if err := payloadQuantumStatementGuard(ctx); err != nil {
			if w.store.commitsThroughWALPause(w.wide, w.removed, err) {
				break
			}
			return advanced, err
		}
		var chunk payloadSweepChunk
		switch {
		case hints.step == 0:
			var done bool
			chunk, done, err = nextAnalysisQuantumChunk(ctx, tx, generationID, hints)
			if err != nil {
				return advanced, err
			}
			if done {
				hints.step++
				advanced++
				if payloadQuantumCommitMargin(ctx, w.started) {
					break walk
				}
				continue
			}
		case hints.step <= len(generationFTSDocidMaps):
			chunk = deleteFTSDocidChunk(generationFTSDocidMaps[hints.step-1], generationID)
		case hints.step <= len(generationFTSDocidMaps)+len(tables):
			table := tables[hints.step-1-len(generationFTSDocidMaps)]
			query, e := payloadQuantumDeleteSQL(ctx, tx, table)
			if e != nil {
				return advanced, e
			}
			chunk = deleteGenerationRowsChunk(table, query, generationID)
		case hints.step == totalSteps-2:
			chunk = deleteGenerationRowsChunk("edges", deleteGenerationEdgesSQL, generationID)
		default:
			chunk = deleteGenerationRowsChunk("nodes", deleteGenerationNodesSQL, generationID)
		}
		if err := payloadQuantumStatementGuard(ctx); err != nil {
			if w.store.commitsThroughWALPause(w.wide, w.removed, err) {
				break
			}
			return advanced, err
		}
		chunkStarted := payloadQuantumNow(ctx)
		n, err := chunk(ctx, tx)
		if err != nil {
			return advanced, err
		}
		w.removed += n
		observePayloadQuantumChunk(ctx, n)
		if n > 0 {
			if !w.wide {
				break
			}
			// Size the next chunk from this one's time, and keep deleting
			// from the same step until it proves empty or the budget is spent.
			if n >= int64(w.batch) {
				w.batch = nextSweepBatchToward(w.batch, n, payloadQuantumNow(ctx).Sub(chunkStarted), payloadWideQuantumChunkTarget)
				w.store.wideSweepBatch.Store(int64(w.batch))
				ctx = context.WithValue(ctx, sweepBatchKey{}, w.batch)
			}
			continue
		}
		if hints.step == 0 {
			if !hints.analysisPointerDone {
				hints.analysisPointerDone = true
			} else if hints.analysisPhase < len(analysisGenerationGCTables) {
				hints.analysisPhase++
			} else {
				hints.analysisID, hints.analysisPhase = 0, 0
			}
		} else {
			hints.step++
		}
		advanced++
		if payloadQuantumCommitMargin(ctx, w.started) {
			break
		}
	}
	return advanced, nil
}

func nextAnalysisQuantumChunk(ctx context.Context, tx *sql.Tx, generationID int64, hints *payloadQuantumHints) (payloadSweepChunk, bool, error) {
	if !hints.analysisPointerDone {
		return deleteAnalysisPointerChunk(generationID), false, nil
	}
	if err := payloadQuantumStatementGuard(ctx); err != nil {
		return nil, false, err
	}
	// A stable manifest ID, rather than a shrinking list ordinal, is the cursor.
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT generation_id FROM analysis_generations WHERE view_gen = ? ORDER BY generation_id DESC LIMIT 1`, generationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if hints.analysisID != id {
		hints.analysisID, hints.analysisPhase = id, 0
	}
	if hints.analysisPhase < len(analysisGenerationGCTables) {
		return deleteAnalysisChildChunkWithLimit(analysisGenerationGCTables[hints.analysisPhase], id, payloadSweepMinBatch), false, nil
	}
	return deleteAnalysisManifestChunk(id), false, nil
}

func payloadQuantumDeleteSQL(ctx context.Context, tx *sql.Tx, table string) (string, error) {
	if err := payloadQuantumStatementGuard(ctx); err != nil {
		return "", err
	}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, table)
	if err != nil {
		return "", err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			_ = rows.Close()
			return "", err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("table has no primary key")
	}
	list := strings.Join(keys, ", ")
	target := list
	if len(keys) > 1 {
		target = "(" + list + ")"
	}
	return `DELETE FROM ` + table + ` WHERE view_gen = ? AND ` + target + ` IN (SELECT ` + list + ` FROM ` + table + ` WHERE view_gen = ? LIMIT ?)`, nil
}

// Reserve best-effort commit time after a completed empty proof. This does not
// extend the original deadline or turn an expired transaction into progress.
func payloadQuantumCommitMargin(ctx context.Context, started time.Time) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return false
	}
	now := payloadQuantumNow(ctx)
	return now.Sub(started) >= deadline.Sub(now)
}

// A private per-call clock lets tests model a slow completed proof without
// sleeping or replacing the real cancellation deadline.
type payloadQuantumClockKey struct{}

func payloadQuantumNow(ctx context.Context) time.Time {
	if clock, ok := ctx.Value(payloadQuantumClockKey{}).(func() time.Time); ok {
		return clock()
	}
	return time.Now()
}
