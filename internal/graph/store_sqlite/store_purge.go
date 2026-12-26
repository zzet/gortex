package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// This file adds the repo-scoped store hygiene the base eviction path lacks.
// EvictRepo (store.go) deletes ONLY nodes+edges, but a repo owns fifteen
// other sidecar tables (file_mtimes, repo_index_state, enrichment_state,
// contract_state, semantic_binding_types, clone_shingles, constant_values,
// files, ref_facts, vectors, churn/coverage/release/blame_enrichment,
// symbol_fts, symbol_fts_rowid, content_fts — see schema.go). Untracking a repo through
// EvictRepo leaks every one of them, so a long-lived store accumulates
// sidecar rows for repos removed from config long ago. PurgeRepo clears a
// repo whole; OrphanRepoPrefixes finds prefixes that outlived their config
// entry; RekeyRepoPrefix moves a lone repo's residue when it earns a prefix.
//
// INVARIANT — the empty repo_prefix is NEVER purged. In a live multi-repo
// store repo_prefix='' identifies SYNTHETIC GLOBAL EXTERNALS (external_call
// ::dep:* / builtin:: / module:: nodes shared across every repo) and, in a
// single-repo store, the sole repo's live data. Deleting '' rows would strip
// the shared externals out from under every repo, or wipe the lone repo.
// Every method here refuses or excludes ''.

// GENERATION SCOPE — every statement driven by the four table lists in this
// file is deliberately generation-UNSCOPED, as are PurgeRepo and the explicit
// EvictRepoAllGenerations path in store.go. Untracking or re-keying a repository
// removes it from the store entirely, not from one payload view of it: a row
// left behind in another generation would be residue no later call could reach,
// which is exactly what these sweeps exist to prevent. Ordinary EvictRepo and
// per-repo reads and writes carry the caller's view_gen; these do not.
//
// purgeSidecarTables are the repo_prefix-keyed sidecar tables PurgeRepo
// clears for a prefix, alongside nodes+edges. Each carries a repo_prefix
// column a plain `DELETE ... WHERE repo_prefix = ?` keys on. The two FTS5
// vtables (symbol_fts, content_fts) carry repo_prefix UNINDEXED, so their
// delete is a full scan — acceptable for a purge (a rare, whole-repo op),
// unlike the per-edit hot path. Vectors are repo-keyed too; deleting them by
// repo_prefix is essential because synthetic chunk IDs are not graph node IDs.
var purgeSidecarTables = []string{
	"file_index_failures",
	"file_mtimes",
	"repo_index_state",
	"ts_alias_state",
	"ts_alias_inputs",
	"symbol_fts_state",
	"enrichment_state",
	"enrichment_resume",
	"contract_state",
	"semantic_binding_types",
	"clone_shingles",
	"clone_corpus_state",
	"constant_values",
	"files",
	"ref_facts",
	"vectors",
	"churn_enrichment",
	"coverage_enrichment",
	"release_enrichment",
	"blame_enrichment",
	"symbol_fts",
	"symbol_fts_rowid",
	"content_fts",
	"content_fts_rowid",
	// Work-outstanding records die with their repository; the workspace
	// record's empty prefix is never purged (see the INVARIANT above).
	"repo_work_outstanding",
}

// PurgeRepo deletes EVERY row a repo owns — nodes, edges, every
// repo_prefix-keyed sidecar table, and vectors — across all generations in one
// transaction. It is the sidecar-complete form of EvictRepoAllGenerations,
// wired into UntrackRepo so removing a repo from config leaves no residue.
// Refuses prefix=="" (shared global externals / solo-mode live data — see the
// file-level INVARIANT).
func (s *Store) PurgeRepo(prefix string) error {
	return s.PurgeRepoContext(context.Background(), prefix)
}

// PurgeRepoContext preserves the maintenance producer lifetime through writer
// admission, SQL work and commit. Rollback joins before the writer is released.
func (s *Store) PurgeRepoContext(ctx context.Context, prefix string) error {
	return s.purgeRepoContext(ctx, prefix, false)
}

// PurgeStartupOrphanContext completes only a small, time-bounded residue.
// Larger work stays orphaned rather than taking an unrestricted writer turn.
func (s *Store) PurgeStartupOrphanContext(ctx context.Context, prefix string) error {
	budget, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := s.purgeRepoContext(budget, prefix, true)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && errors.Is(budget.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: final sweep exceeded its time budget: %w", ErrStartupOrphanDeferred, err)
	}
	return err
}

func (s *Store) purgeRepoContext(ctx context.Context, prefix string, startup bool) (err error) {
	if prefix == "" {
		return fmt.Errorf("store_sqlite: PurgeRepo refuses empty repo prefix (would delete shared global externals / solo-repo data)")
	}
	// The sweep is generation-unscoped; invalidate the base so every view's
	// analysis and process-local mutation witness observes the removal.
	if s.viewGen != baseViewGeneration {
		return s.atBase().purgeRepoContext(ctx, prefix, startup)
	}

	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.StartupOrphanPending(prefix) {
		return fmt.Errorf("%w: prefix has a startup orphan claim", ErrStartupOrphanDeferred)
	}
	if startup && s.bulkWindowOpen.Load() {
		return fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}

	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)
	tx := owner.tx
	if err := rejectBareOwnerPrefixRemoval(ctx, tx, prefix); err != nil {
		return err
	}

	if startup {
		hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, tx)
		if err != nil {
			return err
		}
		if !hasIndexes {
			return fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
		}
		if err := checkStartupOrphanResidue(ctx, tx, prefix); err != nil {
			return err
		}
	}

	// Collect this repo's node IDs first for edge deletion. Vectors are removed
	// below by repo_prefix so synthetic chunk rows are covered too. Edge deletion
	// semantics mirror scope eviction's (store.go): delete every edge touching
	// one of these nodes, then the nodes themselves.
	ids, err := repoNodeIDsTxContext(ctx, tx, prefix)
	if err != nil {
		return err
	}
	graphChanged, changed, err := purgeRepositoryRowsTx(ctx, tx, prefix, ids)
	if err != nil {
		return err
	}
	invalidating := s.analysisGenerationPresent && graphChanged
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, tx); err != nil {
			return fmt.Errorf("store_sqlite: PurgeRepo invalidate active analysis: %w", err)
		}
	}
	if err := owner.commit(ctx); err != nil {
		return err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	s.noteRepositoryPurgeCommitLocked(prefix, graphChanged, changed)
	if startup {
		s.repoWorkDelete(prefix, graph.RepoWorkStartupOrphan)
	}
	return nil
}

// purgeRepositoryRowsTx removes nodes, incident edges, placeholder dataflow
// and sidecars from all payload generations. The first result reports graph
// changes even when no nodes remain. The second includes sidecar changes.
// The caller must check the bare-owner guard before collecting ids.
func purgeRepositoryRowsTx(ctx context.Context, tx *sql.Tx, prefix string, ids []string) (graphChanged, changed bool, err error) {
	if err := purgeRepoEdgesTxContext(ctx, tx, ids); err != nil {
		return false, false, fmt.Errorf("store_sqlite: PurgeRepo edges: %w", err)
	}
	sited, err := purgeRepoPlaceholderEdgesTxContext(ctx, tx, prefix)
	if err != nil {
		return false, false, fmt.Errorf("store_sqlite: PurgeRepo placeholder edges: %w", err)
	}
	graphChanged = len(ids) > 0 || sited
	changed = graphChanged
	for _, table := range purgeSidecarTables {
		res, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repo_prefix = ?`, prefix)
		noteTableRows(table, res, err)
		if err != nil {
			return false, false, fmt.Errorf("store_sqlite: PurgeRepo %s: %w", table, err)
		}
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
		}
	}

	res, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE repo_prefix = ?`, prefix))
	if err != nil {
		return false, false, fmt.Errorf("store_sqlite: PurgeRepo nodes: %w", err)
	}
	if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
		changed = true
	}

	return graphChanged, changed, nil
}

func (s *Store) noteRepositoryPurgeCommitLocked(prefix string, graphChanged, changed bool) {
	s.firstIndexDrainsMu.Lock()
	delete(s.firstIndexDrains, prefix)
	s.firstIndexDrainsMu.Unlock()
	s.repoWorkDeletePrefixExcept(prefix, graph.RepoWorkStartupOrphan)
	s.finishAnalysisMutationLocked(graphChanged)
	if changed {
		s.payloadInputAdminRevision.Add(1)
		s.markMutationReceiptsIncompleteLocked()
	}
}

// orphanScanTables are the tables OrphanRepoPrefixes unions DISTINCT
// repo_prefix over. They span the primary graph, warm-restart provenance,
// enrichment/file metadata, compiler-derived bindings, clone corpus state,
// and durable vectors. Vector coverage matters because a failed legacy
// untrack can leave only synthetic chunk rows after graph nodes are gone.
// A prefix whose nodes are gone but whose sidecars remain is invisible to a
// nodes-only scan, which is why the sidecar tables are unioned in.
var orphanScanTables = []string{
	"file_index_failures",
	"nodes",
	"file_mtimes",
	"repo_index_state",
	"ts_alias_state",
	"ts_alias_inputs",
	"symbol_fts_state",
	"enrichment_state",
	"files",
	"semantic_binding_types",
	"clone_corpus_state",
	"vectors",
	"repo_work_outstanding",
}

// OrphanRepoPrefixes returns every repo_prefix present in the store but
// absent from known — repos whose rows outlived their config entry (an
// untrack that predated PurgeRepo, or a repo dropped straight from config
// with no untrack at all). The empty prefix is NEVER reported (shared global
// externals / solo data). known is matched case-insensitively as a safety
// net, so a case-only spelling drift on a case-insensitive filesystem can
// never flag a still-tracked repo as an orphan (the #270 failure mode).
// Startup warmup feeds the result to PurgeRepo.
func (s *Store) OrphanRepoPrefixes(known []string) []string {
	return s.OrphanRepoPrefixesContext(context.Background(), known)
}

// OrphanRepoPrefixesContext binds startup discovery to the daemon lifetime.
func (s *Store) OrphanRepoPrefixesContext(ctx context.Context, known []string) []string {
	knownFold := make(map[string]struct{}, len(known))
	for _, k := range known {
		if k == "" {
			continue
		}
		knownFold[strings.ToLower(k)] = struct{}{}
	}

	seen := make(map[string]struct{})
	var out []string
	for _, table := range orphanScanTables {
		// WHERE repo_prefix <> '' both excludes the protected empty prefix
		// and lets the nodes scan ride the partial nodes_by_repo index
		// (defined WHERE repo_prefix <> ''). A table absent on an older
		// schema simply contributes nothing.
		if ctx.Err() != nil {
			return out
		}
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT repo_prefix FROM `+table+` WHERE repo_prefix <> ''`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				break
			}
			if p == "" {
				continue
			}
			if _, ok := knownFold[strings.ToLower(p)]; ok {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
		// The result drives PurgeRepo, so a truncated scan can only
		// under-report orphans — it can never promote a tracked repo into
		// the purge list. Losing a candidate defers the purge to the next
		// warmup, which is the safe direction for a destructive caller.
		_ = rows.Err()
		_ = rows.Close()
	}
	return out
}

// rekeyMoveTables are the sidecar tables RekeyRepoPrefix relabels from old
// to new. Every one is keyed by repo_prefix (+ file_path or provider), NOT
// by node_id, so its row content survives a node-id change: file_mtimes /
// files by (repo_prefix, file_path); repo_index_state / contract_state /
// enrichment_state by repo_prefix (+ provider). At a solo->multi migration
// every ” row in these belongs to the one migrating repo — global externals
// live in the NODES table and hold NO rows here — so moving them wholesale
// is safe. UPDATE OR REPLACE folds any row the re-mint re-index already wrote
// under new (identical content: same files, same mtimes, same commit) instead
// of tripping the primary-key conflict a plain UPDATE would.
var rekeyMoveTables = []string{
	"file_mtimes",
	"files",
	"repo_index_state",
	"ts_alias_state",
	"ts_alias_inputs",
	"enrichment_state",
	"contract_state",
}

// rekeyDropTables are the sidecar tables RekeyRepoPrefix DROPS (rather than
// relabels) for old. Most are keyed by node_id, and a re-key accompanies a
// re-mint that changes every node id (`<old>/pkg.go::X` -> `<new>/pkg.go::X`),
// so their old-id rows are already dangling against the evicted nodes.
// semantic_binding_types is the exception: it is keyed by repo_prefix and
// file_path, but a re-mint rewrites every file path too, so relabeling would
// preserve unusable stale keys. enrichment_resume is dropped for the same
// reason: its cursor is a file path under the old prefix.
// Dropping these tables is correct: re-index rewrites index-time sidecars
// and semantic bindings under the new IDs and paths, while enrichment
// sidecars must re-run for the new IDs regardless. The FTS vtables sit here
// too — their rows carry the old node ids, and UPDATE over an FTS5 UNINDEXED
// column is awkward, so delete-then-reindex is the clean path.
var rekeyDropTables = []string{
	"file_index_failures",
	"enrichment_resume",
	"semantic_binding_types",
	"clone_shingles",
	"clone_corpus_state",
	"constant_values",
	"ref_facts",
	"churn_enrichment",
	"coverage_enrichment",
	"release_enrichment",
	"blame_enrichment",
	"symbol_fts",
	"symbol_fts_rowid",
	"content_fts",
	"content_fts_rowid",
}

// RekeyRepoPrefix moves a repo's sidecar residue from one prefix to another.
// The prefix/path-keyed provenance tables (rekeyMoveTables) are relabeled so
// warm restart finds the repo's mtimes + freshness under new instead of
// full-re-tracking it; stale ID/path-keyed tables (rekeyDropTables) are
// dropped because a re-mint changes every node ID and file path out from
// under them (see the two table lists for the per-table rationale).
//
// It was written for the solo→multi transition, where a lone unprefixed repo
// earned a real prefix the moment a second repo joined. Every repo is
// prefixed from its first index now, so that caller is gone; this stays as
// the general re-key primitive.
//
// Refuses new=="" (cannot rekey INTO the protected empty prefix). old=="" is
// allowed, and is safe because this method touches SIDECAR tables ONLY — the
// synthetic global externals that also carry an empty repo_prefix live in the
// NODES table, which RekeyRepoPrefix never writes.
func (s *Store) RekeyRepoPrefix(oldPrefix, newPrefix string) error {
	if newPrefix == "" {
		return fmt.Errorf("store_sqlite: RekeyRepoPrefix refuses empty destination prefix")
	}
	if oldPrefix == newPrefix {
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.StartupOrphanPending(oldPrefix) || s.StartupOrphanPending(newPrefix) {
		return ErrStartupOrphanDeferred
	}

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op

	for _, prefix := range []string{oldPrefix, newPrefix} {
		if err := rejectBareOwnerPrefixRemoval(context.Background(), tx, prefix); err != nil {
			return err
		}
	}

	changed := false
	for _, table := range rekeyMoveTables {
		res, err := tx.Exec(`UPDATE OR REPLACE `+table+` SET repo_prefix = ? WHERE repo_prefix = ?`, newPrefix, oldPrefix)
		noteTableRows(table, res, err)
		if err != nil {
			return fmt.Errorf("store_sqlite: RekeyRepoPrefix move %s: %w", table, err)
		}
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
		}
	}
	for _, table := range rekeyDropTables {
		res, err := tx.Exec(`DELETE FROM `+table+` WHERE repo_prefix = ?`, oldPrefix)
		noteTableRows(table, res, err)
		if err != nil {
			return fmt.Errorf("store_sqlite: RekeyRepoPrefix drop %s: %w", table, err)
		}
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
		}
	}
	// The symbol FTS corpus above is dropped rather than relabeled because its
	// node IDs change. Invalidate both possible markers in the same transaction:
	// moving the old marker would falsely certify the now-empty destination,
	// while retaining a prior destination marker would do the same after merge.
	stateRes, err := tx.Exec(`DELETE FROM symbol_fts_state WHERE repo_prefix IN (?, ?)`, oldPrefix, newPrefix)
	if err != nil {
		return fmt.Errorf("store_sqlite: RekeyRepoPrefix invalidate symbol FTS normalization: %w", err)
	}
	if n, rowsErr := stateRes.RowsAffected(); rowsErr == nil && n > 0 {
		changed = true
	}
	// Vectors are handled explicitly instead of joining rekeyDropTables because
	// that shared list is also used by the historical v6→v7 migration, whose
	// vector schema predates repo_prefix. At the current schema the old node and
	// parent IDs cannot be relabeled safely, so drop the complete old corpus.
	res, err := tx.Exec(`DELETE FROM vectors WHERE repo_prefix = ?`, oldPrefix)
	if err != nil {
		return fmt.Errorf("store_sqlite: RekeyRepoPrefix drop vectors: %w", err)
	}
	if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
		changed = true
	}
	// Work-outstanding records are dropped, not moved, and explicitly for the
	// same reason as vectors: the shared lists above also serve the v6→v7
	// migration, which runs before this table exists. The re-mint re-index
	// has already rebuilt the repository under the new prefix, so a moved
	// re-track record would only force a pointless second re-track. Not a
	// payload change, so it does not set changed. The empty prefix keys the
	// workspace record, which belongs to no repository and stays.
	if oldPrefix != "" {
		if _, err := tx.Exec(`DELETE FROM repo_work_outstanding WHERE repo_prefix = ?`, oldPrefix); err != nil {
			return fmt.Errorf("store_sqlite: RekeyRepoPrefix drop work-outstanding records: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if oldPrefix != "" {
		s.repoWorkDeletePrefix(oldPrefix)
	}
	s.firstIndexDrainsMu.Lock()
	if observation, ok := s.firstIndexDrains[oldPrefix]; ok {
		if current, exists := s.firstIndexDrains[newPrefix]; !exists || current.CompletedAt.Before(observation.CompletedAt) {
			s.firstIndexDrains[newPrefix] = observation
		}
		delete(s.firstIndexDrains, oldPrefix)
	}
	s.firstIndexDrainsMu.Unlock()
	if changed {
		s.payloadInputAdminRevision.Add(1)
		s.markMutationReceiptsIncompleteLocked()
	}
	return nil
}

// repoNodeIDsTx returns every node id in repoPrefix, read inside tx. The
// caller holds writeMu. Rows are fully drained + closed before the caller
// issues writes on the same tx — SQLite forbids an open read cursor while
// writing on the same connection.
func repoNodeIDsTxContext(ctx context.Context, tx *sql.Tx, repoPrefix string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM nodes WHERE repo_prefix = ?`, repoPrefix)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	return ids, nil
}

// purgeRepoPlaceholderEdgesTxContext removes dataflow edges with node-less
// sources recorded in the repository. The source namespace distinguishes
// them from edges recorded by an independent repository with a nested name.
// Naming every generation lets the delete seek an index.
func purgeRepoPlaceholderEdgesTxContext(ctx context.Context, tx *sql.Tx, prefix string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM edges
		WHERE from_key IN (SELECT key FROM symbol_ids WHERE text >= ? AND text < ?)
		AND file_key IN (SELECT key FROM edge_paths WHERE text >= ? AND text < ?)
		AND kind IN ('arg_of', 'value_flow')
		AND view_gen IN `+edgeGenerationsSQL,
		prefix+"/unresolved::", prefix+"/unresolved:;", prefix+"/", prefix+"0")
	noteTableRows("edges", res, err)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// edgeGenerationsSQL is a parenthesised set of the generations that hold edges, read
// with one seek for each.
const edgeGenerationsSQL = `(WITH RECURSIVE held(view_gen) AS (
	SELECT MIN(view_gen) FROM edges
	UNION ALL
	SELECT (SELECT MIN(view_gen) FROM edges WHERE edges.view_gen > held.view_gen) FROM held WHERE held.view_gen IS NOT NULL
) SELECT view_gen FROM held WHERE view_gen IS NOT NULL)`

// purgeEdgeChunkRows bounds how many edge rows one incoming-edge DELETE
// visits, which also bounds the rollback journal that statement builds.
const purgeEdgeChunkRows = 10000

// purgeRepoEdgesTxContext deletes every edge touching one of ids, in every
// generation. No index serves an endpoint alone: every endpoint-keyed index
// leads with view_gen, so an endpoint batch plans as a full table scan, and one
// per batch made a large purge read the whole edges table again and again.
// Edges are instead matched against a TEMP table of the ids' keys while walking the
// primary key in bounded ranges, so the table is visited once and no single
// statement holds an unbounded change set.
//
// The TEMP table and every delete belong to the caller's transaction, so a
// rollback removes the table too and the writer connection stays reusable.
// The caller holds the writer, so no edge can be added during the walk.
func purgeRepoEdgesTxContext(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Drop first so a table some failed path left on this pooled writer
	// connection cannot block every later purge.
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.purge_node_ids`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE purge_node_ids(key INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO purge_node_ids(key) SELECT key FROM symbol_ids WHERE text = ?`)
	if err != nil {
		return err
	}
	defer insert.Close() //nolint:errcheck // the transaction owns rollback on error
	for _, id := range ids {
		if _, err := insert.ExecContext(ctx, id); err != nil {
			return err
		}
	}
	// A fixed final key avoids an extra empty DELETE for an exact-size tail.
	// The walk starts just below the first key, whatever its sign.
	// Separate MIN and MAX queries each take SQLite's one-seek shortcut;
	// combined in one SELECT they would scan the table.
	var first, last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM edges`).Scan(&first); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM edges`).Scan(&last); err != nil {
		return err
	}
	for lower := first.Int64 - 1; last.Valid && lower < last.Int64; {
		if err := ctx.Err(); err != nil {
			return err
		}
		upper := last.Int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM edges WHERE id > ? ORDER BY id LIMIT 1 OFFSET ?`, lower, purgeEdgeChunkRows-1).Scan(&upper)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The unary plus keeps the range on the primary key: the endpoint keys
		// lead with view_gen, and a skip-scan of them would probe every purged
		// id in every generation again for each chunk.
		res, err := tx.ExecContext(ctx, `DELETE FROM edges WHERE id > ? AND id <= ? AND
			(+from_key IN (SELECT key FROM purge_node_ids) OR +to_key IN (SELECT key FROM purge_node_ids))`, lower, upper)
		noteTableRows("edges", res, err)
		if err != nil {
			return err
		}
		lower = upper
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE purge_node_ids`)
	return err
}
