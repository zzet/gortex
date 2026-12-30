package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// A partially committed copy has neither a stable input nor a durable cursor.
// A new flight must allocate another generation, not infer completion from the
// presence of nodes or the index-state sidecar.
const initialCopyProducer = "initial_base_copy"

var ErrInitialCopyAbandoned = errors.New("store_sqlite: initial base copy must start on a fresh generation")

// Only a writer that actually parks behind a copy pays for a stack sample.
// The operation, not a path or SQL arguments, identifies the competing work.
type initialCopyWaiter struct {
	operation atomic.Pointer[string]
}

func (w *initialCopyWaiter) queued() func() {
	var pcs [12]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var name string
	for {
		frame, more := frames.Next()
		method := frame.Function[strings.LastIndexByte(frame.Function, '.')+1:]
		if !strings.Contains(frame.Function, "(*sqliteWriteGate).") {
			if name == "" {
				name = frame.Function
			}
			if method != "" && method[0] >= 'A' && method[0] <= 'Z' {
				name = frame.Function
				break
			}
		}
		if !more {
			break
		}
	}
	name = name[strings.LastIndexByte(name, '/')+1:]
	w.operation.Store(&name)
	return func() { w.operation.CompareAndSwap(&name, nil) }
}

type initialCopyCursor struct {
	graph                         initialGraphCursor
	sidecars                      initialSidecarCursor
	graphDone, sidecarsDone, done bool
}

func (c initialCopyCursor) operation() string {
	switch {
	case !c.graphDone:
		return c.graph.operation()
	case !c.sidecarsDone:
		return c.sidecars.operation()
	default:
		return "repo_index_state"
	}
}

// The caller advances a private candidate, installed only after Commit. Keep
// adjacent small tables together but don't traverse sparse pages indefinitely.
func (c *initialCopyCursor) advance(ctx context.Context, tx *sql.Tx, to int64, repo string, budget int) (counts GenerationCopyCounts, err error) {
	started := time.Now()
	for {
		var page GenerationCopyCounts
		operation := c.operation()
		limit := budget - int(counts.Rows)
		switch {
		case !c.graphDone:
			c.graph, page, c.graphDone, err = c.graph.step(ctx, tx, to, repo, limit)
		case !c.sidecarsDone:
			c.sidecars, page, c.sidecarsDone, err = c.sidecars.step(ctx, tx, to, repo, limit)
		default:
			page.Rows, err = copyGenerationTableTx(ctx, tx, "repo_index_state", 0, to, repo)
			c.done = true
		}
		if err != nil {
			return counts, err
		}
		counts.Nodes += page.Nodes
		counts.Edges += page.Edges
		counts.Rows += page.Rows
		// Fill the remaining budget after a short adjacency tail. A page
		// of filtered misses still consumes its input budget. Don't carry
		// a large page estimate into the first write of a new operation.
		if c.operation() != operation {
			budget = min(budget, chainFoldFirstRows)
		} else if page.Rows == 0 {
			return counts, nil
		}
		if c.done || counts.Rows >= int64(budget) || c.graph.needsSourceWindow() ||
			c.sidecars.needsSymbolWindow() || time.Since(started) >= chainFoldStepTarget {
			return counts, nil
		}
	}
}

// Size an edge transaction by the committed WAL cost of the preceding
// one, not elapsed time alone. Only consecutive, uncontended writer turns
// can share a second page; the first two turns establish the rate. The
// estimate bounds growth, not SQLite's actual frame count.
type initialEdgeRun struct {
	nextTurn int64
	through  WALWriteMark
	rows     int
}

func (r *initialEdgeRun) begin(s *Store, budget int) int {
	turn := s.WriterTurns()
	if turn != r.nextTurn || s.CompetingWriteWanted() {
		*r = initialEdgeRun{}
	}
	r.nextTurn = turn + 1
	return max(0, min(budget, r.rows-budget))
}

func (r *initialEdgeRun) record(mark WALWriteMark, rows int64) {
	const targetBytes = 3 << 20
	delta := WALWrittenBetween(r.through, mark)
	r.through, r.rows = mark, 0
	if delta.Valid && !delta.Reset && delta.Bytes > 0 && rows > 0 {
		r.rows = min(chainFoldMaxRows, int(rows*targetBytes/delta.Bytes))
	}
}

// CopyPayloadGenerationCooperatively builds an unpublished snapshot of the
// repository protected by witness. The caller owns its build flight through
// PublishPayloadGenerationWithInputWitness. A queued writer interrupts only
// the current transaction; a lost source or cursor invalidates the whole copy.
func (s *Store) CopyPayloadGenerationCooperatively(ctx context.Context, to int64, witness *PayloadInputWitness, onYield func(*GenerationCopyYield)) (GenerationCopyCounts, error) {
	var counts GenerationCopyCounts
	if ctx == nil || s == nil || s.coreless() || witness == nil || witness.core != s.storeCore || witness.initialCopyRepo() == "" || witness.initialCopyReady != 0 {
		return counts, fmt.Errorf("%w: initial copy requires its repository witness", ErrCatalogInvalidValue)
	}
	destination, err := s.AtManagedGeneration(to)
	if err != nil {
		return counts, err
	}
	if err := destination.refuseSealedPayloadWrite(); err != nil {
		return counts, err
	}
	repo := witness.initialCopyRepo()
	var cursor initialCopyCursor
	var run initialEdgeRun
	var steps, stalls int
	budget := chainFoldFirstRows
	for !cursor.done {
		if cursor.graph.needsSourceWindow() {
			phase := cursor.graph.phase
			if err := cursor.graph.prepareSourceWindow(ctx, s.db, repo, initialSourceWindow); err != nil {
				return counts, err
			}
			if cursor.graph.phase != phase {
				budget = chainFoldFirstRows
			}
		}
		if cursor.sidecars.needsSymbolWindow() {
			if err := cursor.sidecars.loadSymbolWindow(ctx, s.db, repo, initialSymbolWindow); err != nil {
				return counts, err
			}
		}
		// No connection, bulk lease, reader or transaction is held across
		// admission. The reclaim can reset the log between any two pages.
		if err := s.AwaitWarmupWAL(ctx); err != nil {
			return counts, err
		}
		edges := cursor.graph.phase == initialOwnedEdges
		next := cursor
		var moved GenerationCopyCounts
		var started time.Time
		err := s.withInitialCopyTx(ctx, destination, func(step context.Context, tx *sql.Tx) error {
			started = time.Now()
			extra := 0
			if edges {
				extra = run.begin(s, budget)
			}
			if err := witness.validateInitialCopyTx(step, tx); err != nil {
				return err
			}
			if steps == 0 {
				// Reverse seeks work only when every destination table starts
				// empty. An interrupted reparse can leave just sidecar rows.
				present, err := payloadGenerationHasRows(step, tx, to)
				if err != nil {
					return err
				}
				if present {
					return fmt.Errorf("%w: %w: generation %d", ErrInitialCopyAbandoned, ErrGenerationBulkLoadPopulated, to)
				}
				if _, err := tx.ExecContext(step, `INSERT INTO generation_producer_completeness
 (view_gen,producer,state,reason) VALUES (?,?,?,'copy in progress')`, to, initialCopyProducer, string(ProducerStateBuilding)); err != nil {
					return err
				}
			}
			var err error
			moved, err = next.advance(step, tx, to, repo, budget)
			// Only extend a full, fast edge page. A late waiter can still
			// interrupt both pages until the transaction commits.
			if err != nil || extra < chainFoldMinRows || next.graph.phase != initialOwnedEdges || next.graph.needsSourceWindow() ||
				moved.Rows < int64(budget) || time.Since(started) >= chainFoldStepTarget || s.CompetingWriteWanted() {
				return err
			}
			if err := witness.validateInitialCopyTx(step, tx); err != nil {
				return err
			}
			more, err := next.advance(step, tx, to, repo, extra)
			moved.Rows += more.Rows
			moved.Edges += more.Edges
			moved.Nodes += more.Nodes
			return err
		})
		if err != nil {
			var yield *GenerationCopyYield
			if !errors.As(err, &yield) {
				return counts, err
			}
			yield.Operation, yield.Steps, yield.Rows = cursor.operation(), steps, counts.Rows
			if onYield != nil {
				onYield(yield)
			}
			if steps == 0 {
				// No durable writes: the caller can still back off on its
				// empty reservation or reconsider a newly dirty source.
				return counts, yield
			}
			run = initialEdgeRun{}
			stalls++
			if stalls >= 16 {
				return counts, fmt.Errorf("%w: no progress in %s after %d yields", ErrInitialCopyAbandoned, yield.Operation, stalls)
			}
			budget = max(chainFoldMinRows, budget/2)
			yieldToEditWritersWhile(ctx, s.CompetingWriteWanted, chainFoldStepTarget)
			continue
		}
		if edges {
			run.record(s.WALWriteMark(), moved.Rows)
		}
		steps++
		stalls = 0
		counts.Rows += moved.Rows
		counts.Nodes += moved.Nodes
		counts.Edges += moved.Edges
		if next.operation() != cursor.operation() {
			budget = chainFoldFirstRows
		} else if moved.Rows > 0 {
			// Grow slowly after an interruption; shrink immediately on a
			// slow page. Include commit time, never gate or reclaim waits.
			target := int(time.Duration(moved.Rows) * chainFoldStepTarget / max(time.Since(started), time.Microsecond))
			budget = max(chainFoldMinRows, min(target, budget*2, chainFoldMaxRows))
		}
		cursor = next
	}
	witness.initialCopyReady = to
	return counts, nil
}

// The durable fence disappears in the same transaction that makes the
// destination ready. A crash even after the last page loses the live proof.
func (c *Catalog) publishInitialCopyLocked(ctx context.Context, w *PayloadInputWitness, subject, query string, args ...any) error {
	s := c.store
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.beginWriteOnConnContext(ctx, conn)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := w.validateInitialCopyTx(ctx, tx); err != nil {
		return err
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM generation_producer_completeness WHERE view_gen=? AND producer=? AND state=?`, []any{w.initialCopyReady, initialCopyProducer, string(ProducerStateBuilding)}},
		{query, args},
	} {
		result, err := tx.ExecContext(ctx, stmt.sql, stmt.args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%w: %s or lost copy fence", ErrCatalogStaleGuard, subject)
		}
	}
	defer s.beginCatalogWrite()()
	return tx.Commit()
}
