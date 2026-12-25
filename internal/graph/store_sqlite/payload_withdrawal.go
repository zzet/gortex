package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// PayloadWithdrawal is the remaining work of one private build. The builder
// freezes exact keys before deleting anything. In particular a surviving
// caller's edge is never removed and does not need a restoration journal.
// A cursor belongs to one flight, not to the catalog or to a published view.
// Only a successful commit consumes a prefix of its input slices.
type PayloadWithdrawal struct {
	RepoPrefix string
	Files      []string
	NodeIDs    []string
	Edges      []*graph.Edge
	// Provider carry-over replaces exact edges and annotates retained nodes
	// after the old adjacency is gone.
	AddNodes []*graph.Node
	AddEdges []*graph.Edge

	owner *Store
}

// Count a node and its clone, FTS document and docid together. Index updates
// (including an indivisible FTS page merge) make this a work limit, not a byte
// quota. File-keyed projections have unbounded multiplicity and need SQL LIMIT.
const (
	withdrawalBudget   = 512
	withdrawalNodeCost = 4
)

func (w *PayloadWithdrawal) done() bool {
	return len(w.Files)+len(w.NodeIDs)+len(w.Edges)+len(w.AddNodes)+len(w.AddEdges) == 0
}

// WithdrawalSession spans every separation phase of one private build.
// Like its cursors it is single-writer. The builder settles the producer
// with the rest of its declarations, after all phases and masks succeed.
type WithdrawalSession struct {
	*Store
	producer  string
	marked    bool
	remaining time.Duration
	// AfterCommit runs outside the gate, after the cursor advances.
	AfterCommit func(*Store) error
}

const withdrawalWaitBudget = 500 * time.Millisecond

type checkoutWithdrawalKey struct{}

// WithCheckoutWithdrawalLane marks a refresh that owns the interactive lane
// through separation. A producer blocked on WAL headroom cannot itself be
// the edit that prevents the reclaim from giving it that headroom.
func WithCheckoutWithdrawalLane(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkoutWithdrawalKey{}, true)
}

const withdrawalReason = "private context withdrawal"

// NewWithdrawalSession binds the build's existing syntax producer. Its
// building row doubles as a durable publication fence, not a resume cursor.
func (s *Store) NewWithdrawalSession(producer string) *WithdrawalSession {
	return &WithdrawalSession{Store: s, producer: producer, remaining: withdrawalWaitBudget}
}

// ResetWaitBudget refreshes the bounded admission wait allowance for a resumed
// turn without altering the durable withdrawal fence state.
func (d *WithdrawalSession) ResetWaitBudget() {
	if d == nil {
		return
	}
	d.remaining = withdrawalWaitBudget
}

// Both waits happen without a transaction or write gate. Spend a single
// allowance across all slices, not a new timeout for each path or phase.
//
// A background build and a commit layer (WithStartupWALWait) wait for the log as
// long as a startup reconcile does, and none of that comes out of the allowance:
// half a second is too short to copy most logs that are over the mark, and a
// refusal throws away everything the build has done, minutes of work.
func (d *WithdrawalSession) admit(ctx context.Context) error {
	if d.CompetingWriteWanted() {
		started := time.Now()
		yieldToEditWritersWhile(ctx, d.CompetingWriteWanted, d.remaining)
		d.remaining = max(0, d.remaining-time.Since(started))
	}
	if startupWALWaitOf(ctx) != nil {
		return d.AwaitWarmupWAL(ctx)
	}
	started := time.Now()
	err := d.awaitWarmupWAL(ctx, d.remaining)
	d.remaining = max(0, d.remaining-time.Since(started))
	return err
}

// WithdrawPayload drains committed slices. On interruption the caller can
// resume with the same cursor while it still owns the building generation.
// It must never recompute the frontier from a partially withdrawn graph.
func (d *WithdrawalSession) WithdrawPayload(ctx context.Context, w *PayloadWithdrawal) error {
	// Keep a source's index pages together across the bounded commits.
	// The snapshot is in insertion order, which can alternate sources on
	// every edge. Reorder only the private deletion list, never the graph.
	if w.owner == nil && len(w.Edges) > withdrawalBudget {
		if err := ctx.Err(); err != nil {
			return err
		}
		slices.SortFunc(w.Edges, func(a, b *graph.Edge) int {
			if a.From != b.From {
				return strings.Compare(a.From, b.From)
			}
			return strings.Compare(a.To, b.To)
		})
	}
	for !w.done() {
		if err := d.withdrawPayloadSlice(ctx, w, withdrawalBudget); err != nil {
			return fmt.Errorf("withdraw generation %d: %w", d.viewGen, err)
		}
	}
	return ctx.Err()
}

func (d *WithdrawalSession) withdrawPayloadSlice(ctx context.Context, w *PayloadWithdrawal, budget int) error {
	s := d.Store
	if !s.managedPayloadGeneration || d.producer == "" || (w.owner != nil && w.owner != s) {
		return fmt.Errorf("%w: withdrawal requires its managed building generation", ErrCatalogInvalidValue)
	}
	if err := d.admit(ctx); err != nil {
		return err
	}
	next := *w
	next.owner = s
	// Even an add-only provider phase needs a durable fence before its first
	// AddBatch. Normally the first delete installs it in the same commit.
	if !d.marked || len(w.Edges)+len(w.NodeIDs)+len(w.Files) > 0 {
		if err := d.withdrawRows(ctx, &next, budget); err != nil {
			return err
		}
		d.marked = true
	} else {
		n := min(len(w.AddNodes), budget/withdrawalNodeCost)
		e := min(len(w.AddEdges), budget-n*withdrawalNodeCost)
		if err := s.AddBatchCheckedContext(ctx, w.AddNodes[:n], w.AddEdges[:e]); err != nil {
			return err
		}
		next.AddNodes, next.AddEdges = w.AddNodes[n:], w.AddEdges[e:]
	}
	if consumed := len(w.Edges) - len(next.Edges); consumed > 0 {
		clear(w.Edges[:consumed])
	}
	if consumed := len(w.AddNodes) - len(next.AddNodes); consumed > 0 {
		clear(w.AddNodes[:consumed])
	}
	if consumed := len(w.AddEdges) - len(next.AddEdges); consumed > 0 {
		clear(w.AddEdges[:consumed])
	}
	*w = next
	if d.AfterCommit != nil {
		return d.AfterCommit(s)
	}
	return nil
}

func (d *WithdrawalSession) withdrawRows(ctx context.Context, next *PayloadWithdrawal, budget int) error {
	s := d.Store
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if err := s.refuseSealedPayloadWrite(); err != nil {
		return err
	}
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Own the transaction's lifetime under writeMu so SQLite finishes rollback
	// synchronously before releasing writeMu or a pinned bulkConn, while
	// keeping admission, the managed-generation building predicate, and every
	// statement cancellable on ctx.
	tx, err := s.beginWriteOnWithLifetimeContext(ctx, context.WithoutCancel(ctx), conn)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if !d.marked {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO generation_producer_completeness
 (view_gen,producer,state,reason) VALUES (?,?,?,?)`, s.viewGen, d.producer, string(ProducerStateBuilding), withdrawalReason); err != nil {
			return err
		}
		budget--
	}
	changed := false
	for len(next.Edges) > 0 && budget > 0 {
		n := min(len(next.Edges), budget, exactEdgeRemoveChunkSize)
		args := make([]any, 0, n*5+1)
		for _, e := range next.Edges[:n] {
			args = append(args, e.From, e.To, string(e.Kind), e.FilePath, e.Line)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", n), ",")
		result, err := countEdgeWrite(tx.ExecContext(ctx, edgeExactDeleteByIdentitySQL(values), append(args, s.viewGen)...))
		if err != nil {
			return err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = changed || removed > 0
		next.Edges = next.Edges[n:]
		budget -= n
	}
	ids := next.NodeIDs[:min(len(next.NodeIDs), budget/withdrawalNodeCost)]
	if len(ids) > 0 {
		keys, ok := projectionJSON(ids)
		if !ok {
			return fmt.Errorf("encode withdrawal identities: %w", ErrCatalogInvalidValue)
		}
		if err := s.deleteSymbolFTSTx(tx, ids); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM clone_shingles WHERE view_gen=? AND node_id IN (SELECT value FROM json_each(?))`, s.viewGen, keys); err != nil {
			return err
		}
		result, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE view_gen=? AND id IN (SELECT value FROM json_each(?))`, s.viewGen, keys))
		if err != nil {
			return err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = changed || removed > 0
		next.NodeIDs = next.NodeIDs[len(ids):]
		budget -= len(ids) * withdrawalNodeCost
	}
	var bindings, constants bool
	if len(next.NodeIDs) == 0 && len(next.Files) > 0 && budget > 0 {
		bindings, constants, err = s.withdrawFiles(ctx, tx, next, budget)
		if err != nil {
			return err
		}
	}
	invalidate := changed && s.analysisGenerationPresent
	if invalidate {
		if err := s.invalidateAnalysisViewTxContext(ctx, tx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.commitConstantInput(tx, constants); err != nil {
		return err
	}
	if !d.marked {
		s.constantInputCounter(s.viewGen).Add(1)
	}
	if invalidate {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}
	if changed {
		s.finishAnalysisMutationLocked(true)
		s.markMutationReceiptsIncompleteLocked()
	}
	if bindings {
		s.noteContractUnknownSemanticBindingsLocked()
	}
	if len(ids) > 0 {
		s.forgetFreshFTSNodes(s.viewGen, ids)
	}
	return nil
}

// Keep the same bounded path prefix until both projections are exhausted.
// Each committed deletion advances the live primary-key frontier; no OFFSET
// and no cursor into deleted rows. Drive seeks from the files, not a scan of
// the generation. The inventory is one row per path, consumed last.
func (s *Store) withdrawFiles(ctx context.Context, tx *sql.Tx, next *PayloadWithdrawal, budget int) (bindings, constants bool, err error) {
	n := min(len(next.Files), budget)
	paths, ok := projectionJSON(next.Files[:n])
	if !ok {
		return false, false, ErrCatalogInvalidValue
	}
	for i, query := range [...]string{
		`DELETE FROM semantic_binding_types WHERE (view_gen,repo_prefix,file_path,line,name) IN (
 SELECT b.view_gen,b.repo_prefix,b.file_path,b.line,b.name FROM json_each(?) p CROSS JOIN semantic_binding_types b
 WHERE b.view_gen=? AND b.repo_prefix=? AND b.file_path=CAST(p.value AS TEXT) LIMIT ?)`,
		`DELETE FROM constant_values WHERE (view_gen,node_id) IN (
 SELECT c.view_gen,c.node_id FROM json_each(?) p CROSS JOIN constant_values c INDEXED BY constant_values_by_file
 WHERE c.view_gen=? AND c.repo_prefix=? AND c.file_path=CAST(p.value AS TEXT) LIMIT ?)`,
	} {
		result, err := tx.ExecContext(ctx, query, paths, s.viewGen, next.RepoPrefix, budget)
		if err != nil {
			return false, false, err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return false, false, err
		}
		if i == 0 {
			bindings = rows > 0
		} else {
			constants = rows > 0
		}
		budget -= int(rows)
		if budget == 0 {
			return bindings, constants, nil
		}
	}
	if budget < n {
		n = budget
		paths, _ = projectionJSON(next.Files[:n])
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM files WHERE view_gen=? AND repo_prefix=? AND file_path IN (SELECT value FROM json_each(?))`, s.viewGen, next.RepoPrefix, paths)
	if err != nil {
		return false, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, false, err
	}
	next.Files = next.Files[n:]
	return bindings, constants || rows > 0, nil
}
