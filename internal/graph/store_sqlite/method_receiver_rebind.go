package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.GoMethodReceiverRebinder      = (*Store)(nil)
	_ graph.GoMethodReceiverBatchRebinder = (*Store)(nil)
)

// The global candidate query is deliberately driven by the narrow kind index.
// It scans only member_of rowids and projects (edge rowid, canonical target)
// into a temp table; no graph rows cross the SQLite/Go boundary. Scoped
// warm/partial paths remain driven by edges_by_from below.
//
// Every one of the four relations binds the handle's payload view generation,
// so the edge, its owning method, its current target and its canonical
// replacement all come from the same corpus. The phantom-target probe rides in
// the LEFT JOIN's ON clause rather than the WHERE, so a target that exists only
// in another generation reads as absent instead of dropping the row.
//
// Both queries use CROSS JOIN, and that keyword is load-bearing (issue #651).
// INDEXED BY pins which index a relation is read through, but it does not pin
// the order of the nested loops: the planner still picks the outer relation
// from sqlite_stat1. When the partial receiver index nodes_go_receiver_type
// carried a tiny or zero believed cardinality — the literal '0 0 0 0 0' row
// that ANALYZE writes when no Go type/interface node exists yet is the common
// case, and a believed 1-3 rows flips the same way — SQLite chose to SCAN the
// receiver index outermost and re-drove the member_of side once per receiver
// type: O(types * member_of), hours on a real store. CROSS JOIN is SQLite's
// documented join-order constraint (the right relation is always the inner
// loop), so the plan below is independent of statistics at every believed
// cardinality. Only the two inner joins carry the keyword: t can never precede
// e because it depends on e, so the LEFT JOIN cannot become the driver whether
// or not it is pinned. The keyword is needed only to stop c (and m) from being
// hoisted above e. Pinning t ahead of c is not a cost regression — t is one
// primary-key probe per surviving (e, m) row wherever it sits in the loop
// order — and the plan it yields is e, m, t, c.
//
// goMethodReceiverCandidatesForFilesSQL in method_receiver_rebind_batch.go
// uses the same construct, and for the same reason, to pin its
// frontier -> method -> edge -> receiver chain; the batch_frontier_zero_row
// plan lock holds that one to the seek plan.
const goMethodReceiverCandidatesGlobalSQL = `
SELECT e.id, MIN(c.id)
FROM edges AS e INDEXED BY edges_by_kind
CROSS JOIN nodes AS m ON m.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND m.view_gen = ?
CROSS JOIN symbol_ids AS target ON target.key = e.to_key
LEFT JOIN nodes AS t ON t.id = target.text AND t.view_gen = ?
CROSS JOIN nodes AS c INDEXED BY nodes_go_receiver_type
  ON c.repo_prefix = m.repo_prefix
 AND c.file_dir = target.receiver_dir
 AND c.name = target.receiver
 AND c.view_gen = ?
WHERE e.kind = 'member_of'
  AND e.view_gen = ?
  AND target.receiver IS NOT NULL
  AND target.receiver_dir IS NOT NULL
  AND m.language = 'go'
  AND m.kind = 'method'
  AND (t.id IS NULL OR t.kind NOT IN ('type', 'interface'))
  AND c.language = 'go'
  AND c.kind IN ('type', 'interface')
  AND c.name <> ''
  AND c.file_path <> ''
GROUP BY e.id
HAVING COUNT(*) = 1 AND MIN(c.id) <> target.text`

// The scoped sibling starts from nodes_by_file and reaches member_of through
// edges_by_from. This matters for partial indexing: repeatedly scanning the
// global member index once per changed file would turn the streaming tail back
// into O(files*all_methods). The CROSS JOINs keep that method-first order
// fixed for the same reason the global query needs them: the file-scoped
// method set must stay the outermost loop no matter what sqlite_stat1
// believes about the receiver or edge indexes.
const goMethodReceiverCandidatesForFileSQL = `
SELECT e.id, MIN(c.id)
FROM nodes AS m INDEXED BY nodes_by_file
CROSS JOIN edges AS e INDEXED BY edges_by_from
  ON e.from_key = (SELECT key FROM symbol_ids WHERE text = m.id)
 AND e.kind = 'member_of'
 AND e.view_gen = ?
CROSS JOIN symbol_ids AS target ON target.key = e.to_key
LEFT JOIN nodes AS t ON t.id = target.text AND t.view_gen = ?
CROSS JOIN nodes AS c INDEXED BY nodes_go_receiver_type
  ON c.repo_prefix = m.repo_prefix
 AND c.file_dir = target.receiver_dir
 AND c.name = target.receiver
 AND c.view_gen = ?
WHERE m.file_path = ?
  AND m.view_gen = ?
  AND m.language = 'go'
  AND m.kind = 'method'
  AND target.receiver IS NOT NULL
  AND target.receiver_dir IS NOT NULL
  AND (t.id IS NULL OR t.kind NOT IN ('type', 'interface'))
  AND c.language = 'go'
  AND c.kind IN ('type', 'interface')
  AND c.name <> ''
  AND c.file_path <> ''
GROUP BY e.id
HAVING COUNT(*) = 1 AND MIN(c.id) <> target.text`

const goMethodReceiverCandidateTableSQL = `CREATE TEMP TABLE IF NOT EXISTS go_receiver_rebind_candidates (
    edge_id INTEGER PRIMARY KEY,
    new_to  TEXT NOT NULL
) WITHOUT ROWID`

// goMethodReceiverInternSQL and goMethodReceiverRetargetSQL move the candidates to
// their canonical targets, which are nodes and so never unresolved.
const (
	goMethodReceiverInternSQL = `
INSERT INTO symbol_ids(text)
SELECT DISTINCT r.new_to FROM temp.go_receiver_rebind_candidates AS r
WHERE NOT EXISTS (SELECT 1 FROM symbol_ids AS known WHERE known.text = r.new_to)`
	goMethodReceiverRetargetSQL = `
UPDATE edges
SET is_unresolved = 0, to_key = (
    SELECT known.key
    FROM temp.go_receiver_rebind_candidates AS r
    JOIN symbol_ids AS known ON known.text = r.new_to
    WHERE r.edge_id = edges.id
)
WHERE id IN (SELECT edge_id FROM temp.go_receiver_rebind_candidates)`
)

// RebindGoMethodReceivers repairs phantom Go receiver targets entirely inside
// SQLite. filePath="" covers the whole graph; a non-empty path limits the
// source methods to that file for incremental/partial indexing.
//
// The temp table is populated once under writeMu, then the mutation transaction
// handles logical-key collisions with the same semantics as ReindexEdges:
// an already-existing canonical edge wins, and when multiple old rows collapse
// onto one canonical key the lowest old edge id (the original scan order)
// supplies the surviving payload. Every candidate is therefore either updated
// or deliberately removed; `changed` is the number of old identities consumed.
func (s *Store) RebindGoMethodReceivers(filePath string) (changed int, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	ctx := context.Background()
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind acquire writer connection: %w", err)
	}
	defer release()

	if _, err = conn.ExecContext(ctx, goMethodReceiverCandidateTableSQL); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind create candidate table: %w", err)
	}
	if _, err = conn.ExecContext(ctx, `DELETE FROM temp.go_receiver_rebind_candidates`); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind clear candidate table: %w", err)
	}
	// A pooled connection retains TEMP tables. Leave it empty when returned to
	// the pool so a diagnostic connection never sees stale candidate IDs.
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `DELETE FROM temp.go_receiver_rebind_candidates`)
	}()

	insertSQL := `INSERT INTO temp.go_receiver_rebind_candidates (edge_id, new_to) ` +
		goMethodReceiverCandidatesGlobalSQL
	var result sql.Result
	if filePath == "" {
		result, err = conn.ExecContext(ctx, insertSQL, s.viewGen, s.viewGen, s.viewGen, s.viewGen)
	} else {
		insertSQL = `INSERT INTO temp.go_receiver_rebind_candidates (edge_id, new_to) ` +
			goMethodReceiverCandidatesForFileSQL
		result, err = conn.ExecContext(ctx, insertSQL, s.viewGen, s.viewGen, s.viewGen, filePath, s.viewGen)
	}
	if err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind collect candidates: %w", err)
	}
	candidates, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind count candidates: %w", err)
	}
	if candidates == 0 {
		return 0, nil
	}

	tx, err := s.beginWriteOnConnContext(ctx, conn)
	if err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Invalidate durable whole-graph analysis in the same transaction and on
	// the same pinned connection as the topology rewrite. Besides making the
	// crash invariant atomic, this avoids checking out a second connection and
	// hanging when the SQLite pool is intentionally limited to one connection.
	analysisInvalidated := s.analysisGenerationPresent
	if analysisInvalidated {
		if err = s.invalidateAnalysisViewTx(tx); err != nil {
			return 0, fmt.Errorf("sqlite receiver rebind invalidate analysis: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, goMethodReceiverInternSQL); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind add targets: %w", err)
	}

	// ReindexEdges deletes an old identity and INSERT OR IGNOREs the new one.
	// If that new identity already exists, its row/payload survives and the old
	// row disappears. Reproduce that behavior before the in-place UPDATE.
	if _, err = countEdgeWrite(tx.ExecContext(ctx, `
DELETE FROM edges
WHERE id IN (
    SELECT old.id
    FROM edges AS old
    JOIN temp.go_receiver_rebind_candidates AS r ON r.edge_id = old.id
    WHERE EXISTS (
        SELECT 1
        FROM edges AS existing
        WHERE existing.id <> old.id
          AND existing.from_key = old.from_key
          AND existing.to_key = (SELECT key FROM symbol_ids WHERE text = r.new_to)
          AND existing.kind = old.kind
          AND existing.file_key = old.file_key
          AND existing.line = old.line
          AND existing.view_gen = old.view_gen
    )
)`)); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind remove existing-key conflicts: %w", err)
	}

	// Multiple phantom targets can collapse onto the same logical edge. Keep
	// the lowest row id deterministically, matching SQLite's kind-index scan
	// order used by the previous ReindexEdges implementation.
	if _, err = countEdgeWrite(tx.ExecContext(ctx, `
DELETE FROM edges
WHERE id IN (
    SELECT edge_id
    FROM (
        SELECT old.id AS edge_id,
               ROW_NUMBER() OVER (
                   PARTITION BY old.from_key, r.new_to, old.kind, old.file_key, old.line
                   ORDER BY old.id
               ) AS duplicate_rank
        FROM edges AS old
        JOIN temp.go_receiver_rebind_candidates AS r ON r.edge_id = old.id
    )
    WHERE duplicate_rank > 1
)`)); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind deduplicate canonical keys: %w", err)
	}

	if _, err = countEdgeWrite(tx.ExecContext(ctx, goMethodReceiverRetargetSQL)); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind update targets: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlite receiver rebind commit: %w", err)
	}
	committed = true
	if analysisInvalidated {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}

	s.finishAnalysisMutationLocked(true)
	s.noteEdgeEndpointRewriteLocked(true)
	return int(candidates), nil
}
