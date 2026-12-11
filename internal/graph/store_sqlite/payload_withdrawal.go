package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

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

// WithdrawPayload drains committed slices. On interruption the caller can
// resume with the same cursor while it still owns the building generation.
// It must never recompute the frontier from a partially withdrawn graph.
func (s *Store) WithdrawPayload(ctx context.Context, w *PayloadWithdrawal) error {
	for !w.done() {
		if err := s.withdrawPayloadSlice(ctx, w, withdrawalBudget); err != nil {
			return fmt.Errorf("withdraw generation %d: %w", s.viewGen, err)
		}
	}
	return ctx.Err()
}

func (s *Store) withdrawPayloadSlice(ctx context.Context, w *PayloadWithdrawal, budget int) error {
	if !s.managedPayloadGeneration || (w.owner != nil && w.owner != s) {
		return fmt.Errorf("%w: withdrawal requires its managed building generation", ErrCatalogInvalidValue)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The generation bulk window holds a checkpoint lease. Below the ceiling
	// the reclaim cannot override it, so do not park at the earlier warmup mark.
	if _, ceiling := s.walReclaimBounds(); ceiling > 0 && s.dbPath != "" {
		ready := func() bool {
			size := s.walReclaimPolicyBytes(s.dbPath + "-wal")
			if size < ceiling {
				return true
			}
			// The ordinary lease override itself yields to an interactive
			// build. Waiting for it while owning BOTH the lease and that lane
			// would stall the build until timeout. Only the hard-cap attempt
			// can override both. Recheck on each wake; never bypass the gate.
			if !s.cycleYieldEnabled() || !s.buildLaneBusy() {
				return false
			}
			c := &s.backgroundCheckpoint
			c.mu.Lock()
			ownsLease := c.boundGeneration == s.viewGen
			c.mu.Unlock()
			if !ownsLease {
				return false
			}
			s.walReclaim.mu.Lock()
			mark := s.walReclaim.bulkEditMark
			s.walReclaim.mu.Unlock()
			return size < mark
		}
		if err := s.waitForWALReclaim(ctx, retirementWALWaitMax, ready); err != nil {
			return fmt.Errorf("waiting for WAL reclaim: %w", err)
		}
	}
	next := *w
	next.owner = s
	if len(w.Edges)+len(w.NodeIDs)+len(w.Files) > 0 {
		if err := s.withdrawRows(ctx, &next, budget); err != nil {
			return err
		}
	} else {
		n := min(len(w.AddNodes), budget/withdrawalNodeCost)
		e := min(len(w.AddEdges), budget-n*withdrawalNodeCost)
		if err := s.AddBatchCheckedContext(ctx, w.AddNodes[:n], w.AddEdges[:e]); err != nil {
			return err
		}
		next.AddNodes, next.AddEdges = w.AddNodes[n:], w.AddEdges[e:]
	}
	*w = next
	return nil
}

func (s *Store) withdrawRows(ctx context.Context, next *PayloadWithdrawal, budget int) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	// beginWriteContext checks the catalog's building predicate in this very
	// transaction, including on re-entry after a foreground writer got a turn.
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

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
