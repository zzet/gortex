package store_sqlite

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// graphPreviewNodePredicate renders the repo/kind scope as a WHERE suffix for
// the nodes table (leading space included when non-empty), plus its arguments.
// graphPreviewRankSQL is the degree ranking: one row per node with its
// full-corpus degree, every stored edge at it in either direction. With a
// visible set (preview_visible) only those nodes are ranked, but every edge at
// them still counts, so each leg probes the visible nodes through an endpoint
// index. Binds ?1 to the generation.
func graphPreviewRankSQL(visible bool) string {
	leg := func(col string) string {
		q := `SELECT e.` + col + ` AS id, COUNT(*) AS c FROM edges e WHERE e.view_gen = ?1`
		if visible {
			q += ` AND e.` + col + ` IN (SELECT id FROM preview_visible)`
		}
		return q + ` GROUP BY e.` + col
	}
	return `SELECT id, SUM(c) AS deg FROM (` + leg(`from_id`) + ` UNION ALL ` + leg(`to_id`) + `) GROUP BY id`
}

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

// ReadGraphPreviewTop builds a bounded preview of the scope: rank its nodes by
// edge degree in SQL (temp store, no Go-side corpus), hydrate the best ranked
// nodes until maxNodes pass the kind filter, then read only the edges between
// them. Memory stays proportional to maxNodes, not the corpus. perRepoLimit > 0
// switches the selection to the top perRepoLimit nodes of EACH repository (the
// 3D scene's per-repo groups), still capped at maxNodes overall. size receives
// the corpus node and edge totals from the store's maintained counters.
func (s *Store) ReadGraphPreviewTop(ctx context.Context, scope graph.PreviewScope, includeCalls bool, maxNodes, perRepoLimit int, size func(int, int), node func(graph.Node, int), edge func(string, string, int)) error {
	if maxNodes <= 0 {
		maxNodes = 1
	}
	// The degree ranking groups and sorts the corpus's endpoints in SQLite's
	// temp store. On a large store that scratch is corpus-sized, so it runs on
	// the store's dedicated ranking connection, whose temp store is on disk:
	// the shared reader pool keeps its in-memory temp store for hot paths, and
	// a preview build cannot hold gigabytes of RAM.
	db, err := s.previewRankDB()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The in-memory store has only one connection. Fetch the maintained
	// corpus counters before the ranking transaction takes that connection.
	size(s.NodeCount(), s.EdgeCount())
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	nodeWhere, nodeArgs := graphPreviewNodePredicate(scope)
	// A repo filter's visible-node set feeds both ranking legs; build it once as
	// a keyed temp table on the ranking connection (disk-backed temp store) so
	// one index serves both probes instead of a fresh ephemeral index per leg.
	visibleRef := ``
	if len(scope.Repos) > 0 || len(scope.ExcludeRepos) > 0 {
		if _, err := tx.ExecContext(ctx, `CREATE TEMPORARY TABLE preview_visible (id TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO preview_visible SELECT id FROM nodes WHERE view_gen = ?1`+nodeWhere, append([]any{s.viewGen}, nodeArgs...)...); err != nil {
			return err
		}
		visibleRef = `preview_visible`
	}
	rankBody := graphPreviewRankSQL(visibleRef != ``)
	rankSQL := rankBody + ` ORDER BY deg DESC`
	// The visible set rides the temp table, so the legs bind no node args.
	rankArgs := []any{s.viewGen}

	selected := make(map[string]int, maxNodes) // id -> degree
	if perRepoLimit > 0 {
		// Per-repo selection for the 3D scene: each repository keeps its own
		// best nodes instead of competing for one global budget. The window
		// ranks degree-zero rows too, so no fill pass is needed.
		// Plain ? placeholders number from ?1 onward in occurrence order, so the
		// per-repo limit binds LAST: the filter's placeholders take ?2, ?3, …
		rows, err := tx.QueryContext(ctx, `WITH ranked AS (`+rankBody+`), visible AS (
			SELECT n.id, n.kind, n.name, n.file_path, n.start_line, n.repo_prefix, COALESCE(r.deg, 0) AS deg,
				ROW_NUMBER() OVER (PARTITION BY n.repo_prefix ORDER BY COALESCE(r.deg, 0) DESC, n.id) AS rn
			FROM nodes n LEFT JOIN ranked r ON r.id = n.id
			WHERE n.view_gen = ?1`+nodeWhere+`
		)
		SELECT id, kind, name, file_path, start_line, repo_prefix, deg FROM visible WHERE rn <= ? ORDER BY repo_prefix, rn`,
			append(append(rankArgs, nodeArgs...), perRepoLimit)...)
		if err != nil {
			return err
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() && len(selected) < maxNodes {
				if err := ctx.Err(); err != nil {
					return err
				}
				var n graph.Node
				var degree int
				if err := rows.Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix, &degree); err != nil {
					return err
				}
				selected[n.ID] = degree
				node(n, degree)
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	} else {
		rankRows, err := tx.QueryContext(ctx, rankSQL, rankArgs...)
		if err != nil {
			return err
		}
		hydrate := `SELECT id, kind, name, file_path, start_line, repo_prefix FROM nodes WHERE view_gen = ?1 AND id = ?` + nodeWhere
		hydrateArgs := func(id string) []any { return append([]any{s.viewGen, id}, nodeArgs...) }
		err = func() error {
			defer rankRows.Close()
			for rankRows.Next() && len(selected) < maxNodes {
				if err := ctx.Err(); err != nil {
					return err
				}
				var id string
				var degree int
				if err := rankRows.Scan(&id, &degree); err != nil {
					return err
				}
				var n graph.Node
				err := tx.QueryRowContext(ctx, hydrate, hydrateArgs(id)...).Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix)
				if err == sql.ErrNoRows {
					continue // a kind the scope excludes, or an endpoint without a node row
				}
				if err != nil {
					return err
				}
				selected[n.ID] = degree
				node(n, degree)
			}
			return rankRows.Err()
		}()
		if err != nil {
			return err
		}
		// Degree-zero nodes appear in no ranking row. Fill the remaining budget
		// in id order so small corpora stay complete; on a large corpus the
		// ranked pass already filled it and this never scans.
		if len(selected) < maxNodes {
			fillRows, err := tx.QueryContext(ctx, `SELECT id, kind, name, file_path, start_line, repo_prefix FROM nodes WHERE view_gen = ?1`+nodeWhere+` ORDER BY id`, append([]any{s.viewGen}, nodeArgs...)...)
			if err != nil {
				return err
			}
			err = func() error {
				defer fillRows.Close()
				for fillRows.Next() && len(selected) < maxNodes {
					var n graph.Node
					if err := fillRows.Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix); err != nil {
						return err
					}
					if _, ok := selected[n.ID]; ok {
						continue
					}
					selected[n.ID] = 0
					node(n, 0)
				}
				return fillRows.Err()
			}()
			if err != nil {
				return err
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
		toMarks := strings.Repeat(",?", len(ids)-1)
		toArgs := make([]any, 0, len(ids))
		for _, id := range ids {
			toArgs = append(toArgs, id)
		}
		const chunk = 500
		for _, crossFirst := range []string{` AND e.cross_repo != 0`, ` AND e.cross_repo = 0`} {
			for start := 0; start < len(ids) && accepted < maxSelectionEdges; start += chunk {
				if err := ctx.Err(); err != nil {
					return err
				}
				part := ids[start:min(start+chunk, len(ids))]
				args := make([]any, 0, len(part)+len(toArgs)+1)
				args = append(args, s.viewGen)
				for _, id := range part {
					args = append(args, id)
				}
				args = append(args, toArgs...)
				rows, err := tx.QueryContext(ctx, `SELECT e.from_id, e.to_id, `+flagExpr+` FROM edges e
					WHERE e.view_gen = ?1 AND e.from_id IN (?`+strings.Repeat(",?", len(part)-1)+`) AND e.to_id IN (?`+toMarks+`)`+crossFirst, args...)
				if err != nil {
					return err
				}
				var from, to string
				var flags int
				scanErr := func() error {
					defer rows.Close()
					for rows.Next() {
						if err := rows.Scan(&from, &to, &flags); err != nil {
							return err
						}
						edge(from, to, flags)
						accepted++
						if accepted >= maxSelectionEdges {
							return nil
						}
					}
					return rows.Err()
				}()
				if scanErr != nil {
					return scanErr
				}
			}
		}
	}
	// Drop the visible-set table BEFORE the commit: the ranking connection is
	// long-lived, and a drop deferred past tx.Commit fails with ErrTxDone and
	// leaves the table for the next scoped build to collide with. A failed
	// build rolls back, which undoes the CREATE.
	if visibleRef != `` {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS preview_visible`); err != nil {
			return err
		}
	}
	return tx.Commit()
}
