package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// basePurgeNodeChunkSize bounds one yielding base-drain transaction to a
// single SQLite IN-list batch (under SQLITE_MAX_VARIABLE_NUMBER=999). Each
// chunk removes at most this many view_gen=0 rows using indexed seeks, then
// releases writeMu so waiting edit writes do not sit behind a multi-second
// whole-repo delete.
const basePurgeNodeChunkSize = 900

// ErrStartupOrphanDeferred leaves generic orphan residue for later maintenance.
var ErrStartupOrphanDeferred = errors.New("store_sqlite: startup orphan purge deferred")

type baseDrainChunkHook struct {
	fn func(prefix, phase string, count int)
}

var baseDrainChunkObserver atomic.Pointer[baseDrainChunkHook]

// SetBaseDrainChunkHookForTest registers an observer invoked outside writeMu
// after each committed base-drain chunk, and returns a restore closure.
// Production leaves the hook unset.
func SetBaseDrainChunkHookForTest(fn func(prefix, phase string, count int)) func() {
	var next *baseDrainChunkHook
	if fn != nil {
		next = &baseDrainChunkHook{fn: fn}
	}
	prev := baseDrainChunkObserver.Swap(next)
	return func() {
		baseDrainChunkObserver.Store(prev)
	}
}

func notifyBaseDrainChunk(prefix, phase string, count int) {
	if h := baseDrainChunkObserver.Load(); h != nil && h.fn != nil {
		h.fn(prefix, phase, count)
	}
}

// DrainUnreferencedBaseRepoRowsContext shrinks a departing cataloged
// repository's base (view_gen=0) corpus in bounded, yielding transactions
// before the final atomic PurgeRepoWithRestubsContext cut.
//
// It only runs when the repository has more than basePurgeNodeChunkSize base
// nodes and both edges_by_from and edges_by_to exist; otherwise it returns nil
// immediately and lets PurgeRepoWithRestubsContext handle everything in one
// transaction.
//
// Preservation invariants (checked inside each transaction under writeMu):
//   - Phase 1 deletes only outgoing base edges (sources in prefix). Cross-repo
//     restub planning never reads a departing repository's outgoing edges.
//   - Phase 2 deletes only base nodes with ZERO incoming edges in ANY
//     generation (checked via edges_by_to for every generation present in edges
//     under writeMu) and ZERO non-base outgoing edges, while preserving one
//     kind='file' sentinel per (language, extension) pair so
//     RepoFilePathsContext answers remain non-empty for Go and npm restub
//     planning. Any node targeted by an existing, cross-generation, or
//     late-arriving edge is preserved untouched for the final atomic
//     PurgeRepoWithRestubsContext cut so purgeRepoEdgesTxContext never misses
//     edges in other generations pointing at a drained node.
//
// Because no restub or incoming cross-repo edge is touched here, cancellation
// or failure mid-drain leaves every surviving consumer reference intact and
// idempotent for the next retry without dropping parked Go calls.
func (s *Store) DrainUnreferencedBaseRepoRowsContext(ctx context.Context, prefix string) error {
	if s.bulkWindowOpen.Load() {
		return nil
	}
	return s.drainUnreferencedBaseRepoRows(ctx, prefix, nil, false)
}

// DrainStartupOrphanBaseRowsContext reports the existing bounded base drain's
// committed chunks. The caller must fence the prefix through the final purge.
func (s *Store) DrainStartupOrphanBaseRowsContext(ctx context.Context, prefix string, committed func(string, int)) error {
	return s.drainUnreferencedBaseRepoRows(ctx, prefix, committed, true)
}

func (s *Store) drainUnreferencedBaseRepoRows(ctx context.Context, prefix string, committed func(string, int), startup bool) error {
	report := func(phase string, count int) {
		if committed != nil {
			committed(phase, count)
		}
		notifyBaseDrainChunk(prefix, phase, count)
	}
	if prefix == "" || s.viewGen != baseViewGeneration {
		return nil
	}
	shouldDrain, err := s.shouldDrainBaseRepoRows(ctx, prefix)
	if !startup && errors.Is(err, ErrStartupOrphanDeferred) {
		return nil
	}
	if err != nil || !shouldDrain {
		return err
	}

	var walEpisode retirementWALEpisode
	// Phase 1: drain outgoing base edges (sources owned by prefix).
	for afterID := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.yieldToEditWriters(ctx); err != nil {
			return err
		}
		if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, &walEpisode); err != nil {
			return err
		}
		nextAfter, deleted, stop, err := s.drainBaseRepoOutgoingEdgesStep(ctx, prefix, afterID)
		if !startup && errors.Is(err, ErrStartupOrphanDeferred) {
			break
		}
		if err != nil {
			return err
		}
		if deleted > 0 {
			report("outgoing_edges", deleted)
		}
		if stop {
			break
		}
		afterID = nextAfter
	}

	// Phase 2: drain unreferenced non-sentinel base nodes.
	keptFileSentinels := make(map[string]struct{})
	for afterID := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.yieldToEditWriters(ctx); err != nil {
			return err
		}
		if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, &walEpisode); err != nil {
			return err
		}
		nextAfter, deleted, stop, err := s.drainBaseRepoUnreferencedNodesStep(ctx, prefix, afterID, keptFileSentinels)
		if !startup && errors.Is(err, ErrStartupOrphanDeferred) {
			break
		}
		if err != nil {
			return err
		}
		if deleted > 0 {
			report("unreferenced_nodes", deleted)
		}
		if stop {
			break
		}
		afterID = nextAfter
	}
	return nil
}

func (s *Store) shouldDrainBaseRepoRows(ctx context.Context, prefix string) (bool, error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if err := rejectBareOwnerPrefixRemoval(ctx, conn, prefix); err != nil {
		return false, err
	}
	var idxCount int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('edges_by_from', 'edges_by_to')`,
	).Scan(&idxCount); err != nil {
		return false, err
	}
	if idxCount != 2 {
		return false, fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
	}
	rows, err := conn.QueryContext(ctx,
		`SELECT id FROM nodes WHERE repo_prefix = ? AND view_gen = 0 ORDER BY id LIMIT ?`,
		prefix, basePurgeNodeChunkSize+1,
	)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return n > basePurgeNodeChunkSize, nil
}

func (s *Store) drainBaseRepoOutgoingEdgesStep(ctx context.Context, prefix, afterID string) (nextAfter string, deleted int, stop bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return afterID, 0, false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return afterID, 0, false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return afterID, 0, false, err
	}
	defer owner.finish(&err)

	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return afterID, 0, false, err
	}
	hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, owner.tx)
	if err != nil {
		return afterID, 0, false, err
	}
	if !hasIndexes {
		return afterID, 0, false, fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
	}
	ids, err := baseRepoNodeIDsAfterTx(ctx, owner.tx, prefix, afterID, basePurgeNodeChunkSize)
	if err != nil {
		return afterID, 0, false, err
	}
	if len(ids) == 0 {
		return afterID, 0, true, nil
	}
	nextAfter = ids[len(ids)-1]
	done := len(ids) < basePurgeNodeChunkSize

	res, err := owner.tx.ExecContext(ctx, `DELETE FROM edges WHERE view_gen = 0 AND from_key IN `+symbolKeysSQL(len(ids)), toAnyArgs(ids)...)
	noteTableRows("edges", res, err)
	if err != nil {
		return afterID, 0, false, fmt.Errorf("store_sqlite: drain base outgoing edges: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nextAfter, 0, done, nil
	}
	invalidating := s.analysisGenerationPresent
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return afterID, 0, false, fmt.Errorf("store_sqlite: invalidate analysis for base edge drain: %w", err)
		}
	}
	if err := owner.commit(ctx); err != nil {
		return afterID, 0, false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	return nextAfter, int(affected), done, nil
}

type baseDrainNodeMeta struct {
	id       string
	kind     string
	language string
	filePath string
}

func (s *Store) drainBaseRepoUnreferencedNodesStep(
	ctx context.Context,
	prefix, afterID string,
	keptFileSentinels map[string]struct{},
) (nextAfter string, deleted int, stop bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return afterID, 0, false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return afterID, 0, false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return afterID, 0, false, err
	}
	defer owner.finish(&err)

	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return afterID, 0, false, err
	}
	hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, owner.tx)
	if err != nil {
		return afterID, 0, false, err
	}
	if !hasIndexes {
		return afterID, 0, false, fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
	}
	nodes, err := baseRepoNodeMetaAfterTx(ctx, owner.tx, prefix, afterID, basePurgeNodeChunkSize)
	if err != nil {
		return afterID, 0, false, err
	}
	if len(nodes) == 0 {
		return afterID, 0, true, nil
	}
	nextAfter = nodes[len(nodes)-1].id
	done := len(nodes) < basePurgeNodeChunkSize

	candidates := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.kind == string(graph.KindFile) {
			path := n.filePath
			if path == "" {
				path = n.id
			}
			key := strings.ToLower(n.language) + "|" + strings.ToLower(filepath.Ext(path))
			if _, kept := keptFileSentinels[key]; !kept {
				keptFileSentinels[key] = struct{}{}
				continue
			}
		}
		candidates = append(candidates, n.id)
	}
	if len(candidates) == 0 {
		return nextAfter, 0, done, nil
	}
	referenced, err := baseNodesReferencedByEdgesTx(ctx, owner.tx, candidates)
	if err != nil {
		return afterID, 0, false, err
	}
	deletable := candidates[:0]
	for _, id := range candidates {
		if _, hasIn := referenced[id]; !hasIn {
			deletable = append(deletable, id)
		}
	}
	if len(deletable) == 0 {
		return nextAfter, 0, done, nil
	}
	invalidating := s.analysisGenerationPresent
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return afterID, 0, false, fmt.Errorf("store_sqlite: invalidate analysis for base node drain: %w", err)
		}
	}
	placeholders, args := sqlInList(deletable)
	if _, err := countNodeWrite(owner.tx.ExecContext(ctx, `DELETE FROM nodes WHERE view_gen = 0 AND id IN (`+placeholders+`)`, args...)); err != nil {
		return afterID, 0, false, fmt.Errorf("store_sqlite: drain unreferenced base nodes: %w", err)
	}
	if err := owner.commit(ctx); err != nil {
		return afterID, 0, false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	return nextAfter, len(deletable), done, nil
}

func hasBasePurgeEdgeIndexesTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('edges_by_from', 'edges_by_to')`,
	).Scan(&count)
	return count == 2, err
}

func baseRepoNodeIDsAfterTx(ctx context.Context, tx *sql.Tx, prefix, afterID string, limit int) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM nodes WHERE repo_prefix = ? AND view_gen = 0 AND id > ? ORDER BY id LIMIT ?`,
		prefix, afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, minInt(limit, basePurgeNodeChunkSize))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func baseRepoNodeMetaAfterTx(ctx context.Context, tx *sql.Tx, prefix, afterID string, limit int) ([]baseDrainNodeMeta, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, kind, language, file_path FROM nodes WHERE repo_prefix = ? AND view_gen = 0 AND id > ? ORDER BY id LIMIT ?`,
		prefix, afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]baseDrainNodeMeta, 0, minInt(limit, basePurgeNodeChunkSize))
	for rows.Next() {
		var m baseDrainNodeMeta
		if err := rows.Scan(&m.id, &m.kind, &m.language, &m.filePath); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// distinctEdgeGenerationsTx returns every view_gen that currently holds at
// least one row in edges via a covering skip-scan on edges_by_generation /
// edges_by_to (one B-tree seek per distinct generation).
func distinctEdgeGenerationsTx(ctx context.Context, tx *sql.Tx) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE gens(g) AS (
			SELECT MIN(view_gen) FROM edges
			UNION ALL
			SELECT (SELECT MIN(view_gen) FROM edges WHERE view_gen > g)
			FROM gens WHERE g IS NOT NULL
		)
		SELECT g FROM gens WHERE g IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("store_sqlite: list edge generations for base drain: %w", err)
	}
	defer rows.Close()
	var gens []int64
	for rows.Next() {
		var g int64
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		gens = append(gens, g)
	}
	return gens, rows.Err()
}

// baseNodesReferencedByEdgesTx returns every id in ids that is targeted by an
// incoming edge in any generation or is the source of a non-base edge.
// Keeping those nodes ensures the final PurgeRepoWithRestubsContext sees their
// IDs in repoNodeIDsTxContext and removes every cross-generation edge cleanly.
func baseNodesReferencedByEdgesTx(ctx context.Context, tx *sql.Tx, ids []string) (map[string]struct{}, error) {
	gens, err := distinctEdgeGenerationsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if len(gens) == 0 {
		return nil, nil
	}
	wanted, idArgs := symbolKeysSQL(len(ids)), toAnyArgs(ids)
	var referenced map[string]struct{}
	addRef := func(id string) {
		if referenced == nil {
			referenced = make(map[string]struct{})
		}
		referenced[id] = struct{}{}
	}

	// Check incoming edges in every generation present in edges using
	// edges_by_to(view_gen, to_key, kind).
	inArgs := make([]any, 1+len(idArgs))
	copy(inArgs[1:], idArgs)
	inQuery := `SELECT text FROM symbol_ids WHERE key IN (SELECT to_key FROM edges WHERE view_gen = ? AND to_key IN ` + wanted + `)`
	nonBase := make([]int64, 0, len(gens))
	for _, g := range gens {
		if g != baseViewGeneration {
			nonBase = append(nonBase, g)
		}
		inArgs[0] = g
		rows, err := tx.QueryContext(ctx, inQuery, inArgs...)
		if err != nil {
			return nil, fmt.Errorf("store_sqlite: check incoming edges for base drain (gen %d): %w", g, err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			addRef(id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	// Preserve any node still referenced as an edge source in a non-base
	// generation. The generations are named because every index over the source
	// leads with view_gen.
	if len(nonBase) > 0 {
		rows, err := tx.QueryContext(ctx,
			`SELECT text FROM symbol_ids WHERE key IN (SELECT from_key FROM edges
			  WHERE view_gen IN (`+sqlInt64List(nonBase)+`) AND from_key IN `+wanted+`)`,
			idArgs...,
		)
		if err != nil {
			return nil, fmt.Errorf("store_sqlite: check non-base outgoing edges for base drain: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			addRef(id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return referenced, nil
}

func sqlInList(ids []string) (string, []any) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return placeholders, args
}
