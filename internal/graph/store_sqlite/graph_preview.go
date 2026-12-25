package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// graphPreviewRankSQL is the degree ranking: one row per node with its
// full-corpus degree, every stored edge at it in either direction. With a
// visible set (preview_visible) only those nodes are ranked, but every edge at
// them still counts, so each leg probes the visible nodes through an endpoint
// index. Binds ?1 to the generation.
func graphPreviewRankSQL(visible bool) string {
	leg := func(col string) string {
		q := `SELECT e.` + col + ` AS key, COUNT(*) AS c FROM edges e WHERE e.view_gen = ?1`
		if visible {
			q += ` AND e.` + col + ` IN (SELECT known.key FROM preview_visible AS visible CROSS JOIN symbol_ids AS known ON known.text = visible.id)`
		}
		return q + ` GROUP BY e.` + col
	}
	return `SELECT ifnull((SELECT text FROM symbol_ids WHERE symbol_ids.key = ranked.key), '') AS id, SUM(c) AS deg FROM (` + leg(`from_key`) + ` UNION ALL ` + leg(`to_key`) + `) AS ranked GROUP BY ranked.key`
}

// Each batch owns disjoint sources but repeats every destination. Unary +
// keeps SQLite from probing the same high-degree destinations in each batch.
// Order by the edge's own texts and kind at the edge cap, never by row id or key: a
// rewritten file gets new row ids. Edges that still tie read back as identical rows.
func graphPreviewEdgesSQL(flagExpr, crossFilter string, sources, targets int) string {
	return `SELECT (SELECT text FROM symbol_ids WHERE key = e.from_key) AS source, target.text, ` + flagExpr + ` FROM edges e
		CROSS JOIN symbol_ids AS target ON target.key = e.to_key
		WHERE e.view_gen = ?1 AND e.from_key IN ` + symbolKeysSQL(sources) + `
		AND +e.to_key IN ` + symbolKeysSQL(targets) + crossFilter + `
		ORDER BY target.text, e.kind, source LIMIT ?`
}

// A small exclusion leaves almost the entire corpus visible. Rank globally
// in that case: hydration and the 3D window still enforce the full predicate
// before either limit. Bound the probe to one selection's worth of rows.
func previewNeedsVisibleSet(ctx context.Context, tx *sql.Tx, scope graph.PreviewScope, limit int) (bool, error) {
	if len(scope.Repos) != 0 || len(scope.NodeKinds) != 0 {
		return true, nil
	}
	if len(scope.ExcludeRepos) == 0 {
		return false, nil
	}
	args := make([]any, 0, len(scope.ExcludeRepos)+1)
	for _, repo := range scope.ExcludeRepos {
		args = append(args, repo)
	}
	// The always-live index covers all generations. Counting extra rows
	// can only choose the original scoped plan.
	var large bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind
		WHERE repo_prefix IN (?`+strings.Repeat(",?", len(args)-1)+`) LIMIT 1 OFFSET ?
	)`, append(args, limit)...).Scan(&large)
	return large, err
}

// graphPreviewNodePredicate renders the repo/kind scope as a WHERE suffix for
// the nodes table (leading space included when non-empty), plus its arguments.
func graphPreviewNodePredicate(scope graph.PreviewScope) (string, []any) {
	var b strings.Builder
	var args []any
	if len(scope.Repos) > 0 {
		b.WriteString(` AND repo_prefix IN (`)
		for i, repo := range scope.Repos {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, repo)
		}
		b.WriteByte(')')
	}
	if len(scope.NodeKinds) > 0 {
		b.WriteString(` AND kind IN (`)
		for i, kind := range scope.NodeKinds {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, kind)
		}
		b.WriteByte(')')
	} else {
		b.WriteString(` AND kind != 'file'`)
	}
	if len(scope.ExcludeRepos) > 0 {
		b.WriteString(` AND repo_prefix NOT IN (`)
		for i, repo := range scope.ExcludeRepos {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, repo)
		}
		b.WriteByte(')')
	}
	return b.String(), args
}

// readPreviewCountsTx reads corpus node and edge totals within tx under ctx:
// the maintained row counters when ready, falling back to indexed exact counts
// in the same transaction snapshot.
func (s *Store) readPreviewCountsTx(ctx context.Context, tx *sql.Tx) (nodes, edges int, err error) {
	w := s.effectiveWithdrawn()
	if w == nil && s.rowCountersReady.Load() {
		err = tx.QueryRowContext(ctx, `SELECT nodes, edges FROM `+rowCountsTable+` WHERE view_gen = ?`, s.viewGen).Scan(&nodes, &edges)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, ctxErr
		}
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, nil
		}
		if err == nil {
			return nodes, edges, nil
		}
		if !isNoSuchTableErr(err) {
			return 0, 0, err
		}
		s.rowCountersReady.Store(false)
	}
	nodeSQL := `SELECT COUNT(*) FROM nodes WHERE view_gen = ?`
	edgeSQL := `SELECT COUNT(*) FROM edges WHERE view_gen = ?`
	nodeArgs := []any{s.viewGen}
	edgeArgs := []any{s.viewGen}
	if s.viewGen > baseViewGeneration {
		nodeSQL = generationNodeCountSQL
		edgeSQL = generationEdgeCountSQL
	} else if w != nil {
		notIn, nArgs := w.notInSQL("repo_prefix")
		nodeSQL += ` AND ` + notIn
		nodeArgs = append(nodeArgs, nArgs...)
		edgePred, eArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		edgeSQL += ` AND ` + edgePred
		edgeArgs = append(edgeArgs, eArgs...)
	}
	if err := tx.QueryRowContext(ctx, nodeSQL, nodeArgs...).Scan(&nodes); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, ctxErr
		}
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx, edgeSQL, edgeArgs...).Scan(&edges); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, ctxErr
		}
		return 0, 0, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, 0, ctxErr
	}
	return nodes, edges, nil
}

// previewYieldError normalizes errors returned from a preview read whose
// buildCtx may have been canceled either by the caller (parent) or by the
// store's read gate (WAL reclaim). Caller cancellation wins; store-side
// cancellation wraps graph.ErrPreviewPreempted alongside buildCtx.Err().
func previewYieldError(parent, buildCtx context.Context, err error) error {
	if ctxErr := parent.Err(); ctxErr != nil {
		return ctxErr
	}
	if buildErr := buildCtx.Err(); buildErr != nil {
		return fmt.Errorf("%w: %w", graph.ErrPreviewPreempted, buildErr)
	}
	return err
}

// ReadGraphPreviewCounts returns the corpus node and edge totals under ctx
// without scanning or ranking the graph.
func (s *Store) ReadGraphPreviewCounts(ctx context.Context) (int, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if s.coreless() || s.closed.Load() {
		return 0, 0, errPreviewRankClosed
	}
	buildCtx, doneAudit := s.readGate.ownershipAuditContext(ctx)
	defer doneAudit()
	if err := buildCtx.Err(); err != nil {
		return 0, 0, previewYieldError(ctx, buildCtx, err)
	}
	tx, err := s.db.BeginTx(buildCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, previewYieldError(ctx, buildCtx, err)
	}
	defer func() { _ = tx.Rollback() }()
	nodes, edges, err := s.readPreviewCountsTx(buildCtx, tx)
	if err != nil {
		return 0, 0, previewYieldError(ctx, buildCtx, err)
	}
	return nodes, edges, nil
}

// ReadGraphPreviewTop builds a bounded preview of the scope: rank its nodes by
// edge degree in SQL (temp store, no Go-side corpus), hydrate the best ranked
// nodes until maxNodes pass the kind filter, then read only the edges between
// them. Memory stays proportional to maxNodes, not the corpus. perRepoLimit > 0
// switches the selection to the top perRepoLimit nodes of EACH repository (the
// 3D scene's per-repo groups), still capped at maxNodes overall. size receives
// the corpus node and edge totals from the same snapshot (maintained counters
// when ready, falling back to exact counts).
//
// When a read gate is installed, the build runs under an ownership-audit
// context so WAL reclaim can cancel a long-running preview rather than letting
// the log grow unboundedly; store-initiated cancellation returns an error
// wrapping graph.ErrPreviewPreempted (and context.Canceled) while ctx is live.
func (s *Store) ReadGraphPreviewTop(ctx context.Context, scope graph.PreviewScope, includeCalls bool, maxNodes, perRepoLimit int, size func(int, int), node func(graph.Node, int), edge func(string, string, int)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxNodes <= 0 {
		maxNodes = 1
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The degree ranking groups and sorts the corpus's endpoints in SQLite's
	// temp store. On a large store that scratch is corpus-sized, so it runs on
	// the store's dedicated ranking pool, whose temp store is on disk: the
	// shared reader pool keeps its in-memory temp store for hot paths, and a
	// preview build cannot hold gigabytes of RAM.
	db, diskTemp, err := s.previewRankDB()
	if err != nil {
		return err
	}
	buildCtx, doneAudit := s.readGate.ownershipAuditContext(ctx)
	defer doneAudit()
	previewErr := func(err error) error {
		return previewYieldError(ctx, buildCtx, err)
	}
	if err := buildCtx.Err(); err != nil {
		return previewErr(err)
	}
	// Coordinate disk-backed temp usage with VACUUM's process-global
	// temp_store_directory mutation. The shared hold stays held until conn.Close
	// joins any rollback and closes the physical SQLite connection.
	if diskTemp {
		if err := vacuumTempDirectoryGate.RLockContext(buildCtx); err != nil {
			return previewErr(err)
		}
		defer vacuumTempDirectoryGate.RUnlock()
	}
	conn, err := db.Conn(buildCtx)
	if err != nil {
		return previewErr(err)
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(buildCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return previewErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	totalNodes, totalEdges, err := s.readPreviewCountsTx(buildCtx, tx)
	if err != nil {
		return previewErr(err)
	}
	size(totalNodes, totalEdges)
	if w := s.effectiveWithdrawn(); w != nil {
		if len(scope.Repos) > 0 {
			kept, allExcluded := w.filterRepos(scope.Repos)
			if allExcluded {
				return nil
			}
			scope.Repos = kept
		}
		merged := append([]string(nil), scope.ExcludeRepos...)
		for _, p := range w.list {
			if !slices.Contains(merged, p) {
				merged = append(merged, p)
			}
		}
		scope.ExcludeRepos = merged
	}
	nodeWhere, nodeArgs := graphPreviewNodePredicate(scope)
	// A scoped filter's visible-node set feeds both ranking legs; build it once
	// as a keyed temp table on the ranking connection (disk-backed temp store)
	// so one index serves both probes instead of a fresh ephemeral index per
	// leg, and kind-only filters avoid scanning every ranked edge endpoint.
	visibleRef := ``
	needVisible, err := previewNeedsVisibleSet(buildCtx, tx, scope, maxNodes)
	if err != nil {
		return previewErr(err)
	}
	if needVisible {
		if _, err := tx.ExecContext(buildCtx, `CREATE TEMPORARY TABLE preview_visible (id TEXT PRIMARY KEY)`); err != nil {
			return previewErr(err)
		}
		if _, err := tx.ExecContext(buildCtx, `INSERT INTO preview_visible SELECT id FROM nodes WHERE view_gen = ?1`+nodeWhere, append([]any{s.viewGen}, nodeArgs...)...); err != nil {
			return previewErr(err)
		}
		visibleRef = `preview_visible`
	}
	rankBody := graphPreviewRankSQL(visibleRef != ``)
	rankSQL := rankBody + ` ORDER BY deg DESC, id ASC`
	// The visible set rides the temp table, so the legs bind no node args.
	rankArgs := []any{s.viewGen}

	selected := make(map[string]int, maxNodes) // id -> degree
	if perRepoLimit > 0 {
		// Per-repo selection for the 3D scene: each repository keeps its own
		// best nodes instead of competing for one global budget. The window
		// ranks degree-zero rows too, so no fill pass is needed.
		// Plain ? placeholders number from ?1 onward in occurrence order, so the
		// per-repo limit binds LAST: the filter's placeholders take ?2, ?3, …
		rows, err := tx.QueryContext(buildCtx, `WITH ranked AS (`+rankBody+`), visible AS (
			SELECT n.id, n.kind, n.name, n.file_path, n.start_line, n.repo_prefix, COALESCE(r.deg, 0) AS deg,
				ROW_NUMBER() OVER (PARTITION BY n.repo_prefix ORDER BY COALESCE(r.deg, 0) DESC, n.id) AS rn
			FROM nodes n LEFT JOIN ranked r ON r.id = n.id
			WHERE n.view_gen = ?1`+nodeWhere+`
		)
		SELECT id, kind, name, file_path, start_line, repo_prefix, deg FROM visible WHERE rn <= ? ORDER BY repo_prefix, rn`,
			append(append(rankArgs, nodeArgs...), perRepoLimit)...)
		if err != nil {
			return previewErr(err)
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() && len(selected) < maxNodes {
				if err := buildCtx.Err(); err != nil {
					return err
				}
				var n graph.Node
				var degree int
				if err := rows.Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix, &degree); err != nil {
					return err
				}
				selected[n.ID] = degree
				node(n, degree)
				if err := buildCtx.Err(); err != nil {
					return err
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return previewErr(err)
		}
	} else {
		rankRows, err := tx.QueryContext(buildCtx, rankSQL, rankArgs...)
		if err != nil {
			return previewErr(err)
		}
		err = func() error {
			defer rankRows.Close()
			hydrateStmt, err := tx.PrepareContext(buildCtx, `SELECT id, kind, name, file_path, start_line, repo_prefix FROM nodes WHERE view_gen = ?1 AND id = ?`+nodeWhere)
			if err != nil {
				return err
			}
			defer hydrateStmt.Close()
			hydrateArgs := make([]any, 2+len(nodeArgs))
			hydrateArgs[0] = s.viewGen
			copy(hydrateArgs[2:], nodeArgs)
			for rankRows.Next() && len(selected) < maxNodes {
				if err := buildCtx.Err(); err != nil {
					return err
				}
				var id string
				var degree int
				if err := rankRows.Scan(&id, &degree); err != nil {
					return err
				}
				hydrateArgs[1] = id
				var n graph.Node
				err := hydrateStmt.QueryRowContext(buildCtx, hydrateArgs...).Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix)
				if err == sql.ErrNoRows {
					continue // a kind the scope excludes, or an endpoint without a node row
				}
				if err != nil {
					return err
				}
				selected[n.ID] = degree
				node(n, degree)
				if err := buildCtx.Err(); err != nil {
					return err
				}
			}
			return rankRows.Err()
		}()
		if err != nil {
			return previewErr(err)
		}
		// Degree-zero nodes appear in no ranking row. Fill the remaining budget
		// in id order so small corpora stay complete; on a large corpus the
		// ranked pass already filled it and this never scans.
		if len(selected) < maxNodes {
			fillRows, err := tx.QueryContext(buildCtx, `SELECT id, kind, name, file_path, start_line, repo_prefix FROM nodes WHERE view_gen = ?1`+nodeWhere+` ORDER BY id`, append([]any{s.viewGen}, nodeArgs...)...)
			if err != nil {
				return previewErr(err)
			}
			err = func() error {
				defer fillRows.Close()
				for fillRows.Next() && len(selected) < maxNodes {
					if err := buildCtx.Err(); err != nil {
						return err
					}
					var n graph.Node
					if err := fillRows.Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix); err != nil {
						return err
					}
					if _, ok := selected[n.ID]; ok {
						continue
					}
					selected[n.ID] = 0
					node(n, 0)
					if err := buildCtx.Err(); err != nil {
						return err
					}
				}
				return fillRows.Err()
			}()
			if err != nil {
				return previewErr(err)
			}
		}
	}

	// Edges between selected nodes, driven from an endpoint index in id chunks:
	// the from-side pages, the to-side always binds the FULL selection so an
	// edge never depends on two ids sharing a chunk. Retention is capped: many
	// call sites can share endpoints, so a node cap alone does not bound it.
	// Cross-repo edges are read FIRST under their own pass so local calls can
	// never exhaust the budget before the skybridges are seen.
	const maxSelectionEdges = 100_000
	accepted := 0
	if ids := slices.Sorted(maps.Keys(selected)); len(ids) > 0 {
		flagExpr := `(e.cross_repo != 0)`
		if includeCalls {
			flagExpr = `(e.cross_repo != 0) + 2 * (e.kind = 'calls')`
		}
		toArgs := make([]any, 0, len(ids))
		for _, id := range ids {
			toArgs = append(toArgs, id)
		}
		const chunk = 500
		for _, crossFirst := range []string{` AND e.cross_repo != 0`, ` AND e.cross_repo = 0`} {
			for start := 0; start < len(ids) && accepted < maxSelectionEdges; start += chunk {
				if err := buildCtx.Err(); err != nil {
					return previewErr(err)
				}
				part := ids[start:min(start+chunk, len(ids))]
				args := make([]any, 0, len(part)+len(toArgs)+2)
				args = append(args, s.viewGen)
				for _, id := range part {
					args = append(args, id)
				}
				args = append(args, toArgs...)
				args = append(args, maxSelectionEdges-accepted)
				rows, err := tx.QueryContext(buildCtx, graphPreviewEdgesSQL(flagExpr, crossFirst, len(part), len(ids)), args...)
				if err != nil {
					return previewErr(err)
				}
				var from, to string
				var flags int
				scanErr := func() error {
					defer rows.Close()
					for rows.Next() {
						if err := buildCtx.Err(); err != nil {
							return err
						}
						if err := rows.Scan(&from, &to, &flags); err != nil {
							return err
						}
						edge(from, to, flags)
						if err := buildCtx.Err(); err != nil {
							return err
						}
						accepted++
						if accepted >= maxSelectionEdges {
							return nil
						}
					}
					return rows.Err()
				}()
				if scanErr != nil {
					return previewErr(scanErr)
				}
			}
		}
	}
	if err := buildCtx.Err(); err != nil {
		return previewErr(err)
	}
	// Drop the visible-set table BEFORE the commit: single-connection/in-memory
	// stores reuse the connection across calls, and a drop deferred past
	// tx.Commit fails with ErrTxDone and leaves the table for the next scoped
	// build to collide with. A failed build rolls back, which undoes the CREATE.
	if visibleRef != `` {
		if _, err := tx.ExecContext(buildCtx, `DROP TABLE IF EXISTS preview_visible`); err != nil {
			return previewErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return previewErr(err)
	}
	return nil
}
