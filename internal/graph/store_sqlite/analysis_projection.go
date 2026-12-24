package store_sqlite

import (
	"context"
	"database/sql"
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// BindAnalysisPages returns a non-owning handle over the same generation and
// context. Only callers with an analysis revision publication fence opt in.
func (s *Store) BindAnalysisPages() graph.Store {
	if s == nil {
		return s
	}
	bound := *s
	bound.ownsCore = false
	bound.analysisPaged = true
	return &bound
}

var _ graph.AnalysisPageBinder = (*Store)(nil)

// analysisProjectionPageSize bounds the metadata-free rows held in Go and the
// lifetime of each SQLite snapshot. No cursor survives a consumer callback.
var analysisProjectionPageSize = 4096

var nodesLightOrderedSQL = `SELECT ` + lookupNodeSummaryCols + ` FROM nodes INDEXED BY nodes_by_generation WHERE view_gen = ? ORDER BY id`

// NodesLightSeq retains its single-statement identity/location snapshot unless
// a revision-validated analysis explicitly binds bounded page reads.
func (s *Store) NodesLightSeq() iter.Seq[*graph.Node] {
	if s.analysisPaged {
		return s.nodesLightSeqPages()
	}
	return func(yield func(*graph.Node) bool) {
		var (
			rows *sql.Rows
			err  error
		)
		if w := s.effectiveWithdrawn(); w == nil {
			rows, err = s.db.Query(nodesLightOrderedSQL, s.viewGen)
		} else {
			notIn, wArgs := w.notInSQL("repo_prefix")
			q := `SELECT ` + lookupNodeSummaryCols + ` FROM nodes INDEXED BY nodes_by_generation WHERE view_gen = ? AND ` + notIn + ` ORDER BY id`
			rows, err = s.db.Query(q, append([]any{s.viewGen}, wArgs...)...)
		}
		if err != nil {
			panicOnFatal(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			node, scanErr := scanNodeSummary(rows)
			if scanErr != nil {
				panicOnFatal(scanErr)
				return
			}
			if node != nil && !yield(node) {
				return
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			panicOnFatal(rowsErr)
		}
	}
}

func (s *Store) nodesLightSeqPages() iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		ctx := s.readContext()
		db := s.readPool()
		indexed, err := analysisProjectionIndexPresent(ctx, db, nodesByGenerationIndexName)
		if err != nil {
			analysisProjectionReadError(ctx, err)
			return
		}
		w := s.effectiveWithdrawn()
		var high string
		if w == nil {
			err = db.QueryRowContext(ctx, nodesLightHighWaterSQL(indexed), s.viewGen).Scan(&high)
		} else {
			notIn, wArgs := w.notInSQL("repo_prefix")
			q := `SELECT id FROM nodes` + analysisProjectionIndexHint(indexed, nodesByGenerationIndexName) + ` WHERE view_gen = ? AND ` + notIn + ` ORDER BY id DESC LIMIT 1`
			err = db.QueryRowContext(ctx, q, append([]any{s.viewGen}, wArgs...)...).Scan(&high)
		}
		if err != nil {
			analysisProjectionReadError(ctx, err)
			return
		}
		after, first := "", true
		for ctx.Err() == nil {
			var page []*graph.Node
			if w == nil {
				page, err = nodesLightPage(ctx, db, nodesLightPageSQL(indexed, first), s.viewGen, after, high, analysisProjectionPageSize)
			} else {
				notIn, wArgs := w.notInSQL("repo_prefix")
				op := ">"
				if first {
					op = ">="
				}
				q := `SELECT ` + lookupNodeSummaryCols + ` FROM nodes` + analysisProjectionIndexHint(indexed, nodesByGenerationIndexName) +
					` WHERE view_gen = ? AND id ` + op + ` ? AND id <= ? AND ` + notIn + ` ORDER BY id LIMIT ?`
				args := append([]any{s.viewGen, after, high}, wArgs...)
				args = append(args, analysisProjectionPageSize)
				page, err = nodesLightPage(ctx, db, q, args...)
			}
			if err != nil {
				analysisProjectionReadError(ctx, err)
				return
			}
			for _, node := range page {
				if ctx.Err() != nil || !yield(node) {
					return
				}
			}
			if len(page) < analysisProjectionPageSize || page[len(page)-1].ID == high {
				return
			}
			after, first = page[len(page)-1].ID, false
		}
	}
}

func nodesLightHighWaterSQL(indexed bool) string {
	return `SELECT id FROM nodes` + analysisProjectionIndexHint(indexed, nodesByGenerationIndexName) + ` WHERE view_gen = ? ORDER BY id DESC LIMIT 1`
}

func nodesLightPageSQL(indexed, first bool) string {
	op := ">"
	if first {
		op = ">=" // retain even an empty identity in a legacy physical payload
	}
	return `SELECT ` + lookupNodeSummaryCols + ` FROM nodes` + analysisProjectionIndexHint(indexed, nodesByGenerationIndexName) +
		` WHERE view_gen = ? AND id ` + op + ` ? AND id <= ? ORDER BY id LIMIT ?`
}

func nodesLightPage(ctx context.Context, db *sql.DB, query string, args ...any) ([]*graph.Node, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]*graph.Node, 0, analysisProjectionPageSize)
	for rows.Next() {
		node, err := scanNodeSummary(rows)
		if err != nil {
			return nil, err
		}
		page = append(page, node)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}

// EdgesLightSeq retains its single-statement, kind-indexed snapshot unless
// a revision-validated analysis explicitly binds bounded page reads.
func (s *Store) EdgesLightSeq(kinds ...graph.EdgeKind) iter.Seq[*graph.Edge] {
	if s.analysisPaged {
		return s.edgesLightSeqPages(kinds...)
	}
	_, args := aggDedupeEdgeKinds(kinds)
	return func(yield func(*graph.Edge) bool) {
		if len(args) == 0 {
			return
		}
		params := append(args, s.viewGen)
		w := s.effectiveWithdrawn()
		edgeSuffix := ""
		if w != nil {
			edgeCond, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
			edgeSuffix = ` AND ` + edgeCond
			params = append(params, wArgs...)
		}
		var rows *sql.Rows
		var err error
		if s.kindGenerationIndexPresent() {
			q := `SELECT ` + edgeColsLight + ` FROM edges INDEXED BY ` + edgesByKindGenerationIndexName +
				` WHERE kind IN (` + inPlaceholders(len(args)) + `) AND view_gen = ?` + edgeSuffix
			rows, err = s.db.Query(q, params...)
			if isNoSuchIndexErr(err) {
				s.forgetKindGenerationIndex()
				rows, err = s.db.Query(edgesLightSnapshotSQL(len(args), s.viewGen)+edgeSuffix, params...)
			}
		} else {
			rows, err = s.db.Query(edgesLightSnapshotSQL(len(args), s.viewGen)+edgeSuffix, params...)
		}
		if err != nil {
			panicOnFatal(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			edge, scanErr := s.scanEdgeLight(rows)
			if scanErr != nil {
				panicOnFatal(scanErr)
				return
			}
			if edge != nil && !yield(edge) {
				return
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			panicOnFatal(rowsErr)
		}
	}
}

// edgesLightSnapshotSQL keeps base kind scans driven by edges_by_kind,
// matching baseEdgesByKindSQL. A usable view_gen predicate can otherwise make
// SQLite scan every base edge through a generation-leading index. Positive
// generations retain their generation-selective predicate.
func edgesLightSnapshotSQL(kindCount int, viewGen int64) string {
	generationColumn := "view_gen"
	if viewGen == baseViewGeneration {
		generationColumn = "+view_gen"
	}
	return `SELECT ` + edgeColsLight + ` FROM edges WHERE kind IN (` +
		inPlaceholders(kindCount) + `) AND ` + generationColumn + ` = ?`
}

func (s *Store) edgesLightSeqPages(kinds ...graph.EdgeKind) iter.Seq[*graph.Edge] {
	_, kindsArgs := aggDedupeEdgeKinds(kinds)
	return func(yield func(*graph.Edge) bool) {
		if len(kindsArgs) == 0 {
			return
		}
		ctx := s.readContext()
		db := s.readPool()
		indexed, err := analysisProjectionIndexPresent(ctx, db, edgesByGenerationIndexName)
		if err != nil {
			analysisProjectionReadError(ctx, err)
			return
		}
		var high int64
		err = db.QueryRowContext(ctx, edgeGenerationHighWaterSQL(indexed), s.viewGen).Scan(&high)
		if err != nil {
			analysisProjectionReadError(ctx, err)
			return
		}
		w := s.effectiveWithdrawn()
		query := edgesLightPageSQLWithdrawn(indexed, len(kindsArgs), w)
		after, err := s.edgesLightGapEnd(ctx, db, indexed, 0, high)
		if err != nil {
			analysisProjectionReadError(ctx, err)
			return
		}
		for after < high && ctx.Err() == nil {
			// A LIMIT bounds the matches and not the rows read: a page of a rare
			// kind read every edge of the generation. The window bounds both.
			end := min(high, after+edgeRowIDScanWindow)
			args := []any{s.viewGen, after, end}
			args = append(args, kindsArgs...)
			if w != nil {
				_, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
				args = append(args, wArgs...)
			}
			args = append(args, analysisProjectionPageSize)
			page, scanned, last, err := s.edgesLightPage(ctx, db, query, args...)
			if isNoSuchIndexErr(err) && indexed {
				indexed = false
				query = edgesLightPageSQLWithdrawn(false, len(kindsArgs), w)
				page, scanned, last, err = s.edgesLightPage(ctx, db, query, args...)
			}
			if err != nil {
				analysisProjectionReadError(ctx, err)
				return
			}
			for _, edge := range page {
				if ctx.Err() != nil || !yield(edge) {
					return
				}
			}
			if scanned == analysisProjectionPageSize {
				after = last
				continue
			}
			if after, err = s.edgesLightGapEnd(ctx, db, indexed, end, high); err != nil {
				analysisProjectionReadError(ctx, err)
				return
			}
		}
	}
}

// edgesLightGapEnd is edgeRowIDGapEnd on the pool and context of the handle.
func (s *Store) edgesLightGapEnd(ctx context.Context, db *sql.DB, indexed bool, after, high int64) (int64, error) {
	if !indexed || after >= high {
		return after, nil
	}
	var first sql.NullInt64
	err := db.QueryRowContext(ctx, edgeRowIDGapSQL, s.viewGen, after, high).Scan(&first)
	switch {
	case isNoSuchIndexErr(err):
		return after, nil
	case err != nil:
		return after, err
	case !first.Valid:
		return high, nil
	}
	return first.Int64 - 1, nil
}

func edgesLightPageSQL(indexed bool, kinds int) string {
	return edgesLightPageSQLWithdrawn(indexed, kinds, nil)
}

func edgesLightPageSQLWithdrawn(indexed bool, kinds int, w *withdrawnRepoSet) string {
	cond := ""
	if w != nil {
		edgeCond, _ := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
		cond = ` AND ` + edgeCond
	}
	return `SELECT id, ` + edgeColsLight + ` FROM edges` + analysisProjectionIndexHint(indexed, edgesByGenerationIndexName) +
		` WHERE view_gen = ? AND id > ? AND id <= ? AND kind IN (` + inPlaceholders(kinds) + `)` + cond + ` ORDER BY id LIMIT ?`
}

// The physical id is a keyset cursor, not part of graph.Edge's projection.
type analysisEdgePageScanner struct {
	rows *sql.Rows
	id   int64
}

func (r *analysisEdgePageScanner) Scan(dest ...any) error {
	return r.rows.Scan(append([]any{&r.id}, dest...)...)
}

func (s *Store) edgesLightPage(ctx context.Context, db *sql.DB, query string, args ...any) ([]*graph.Edge, int, int64, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	page := make([]*graph.Edge, 0, analysisProjectionPageSize)
	scanner := analysisEdgePageScanner{rows: rows}
	scanned := 0
	for rows.Next() {
		edge, err := s.scanEdgeLight(&scanner)
		if err != nil {
			return nil, 0, 0, err
		}
		scanned++
		if edge != nil {
			page = append(page, edge)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	return page, scanned, scanner.id, rows.Close()
}

func analysisProjectionIndexHint(indexed bool, name string) string {
	if indexed {
		return " INDEXED BY " + name
	}
	return ""
}

func analysisProjectionIndexPresent(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var present bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`, name).Scan(&present)
	return present, err
}

func analysisProjectionReadError(ctx context.Context, err error) {
	if ctx.Err() == nil {
		panicOnFatal(err)
	}
}

// NodesByKindsSeq streams full node rows for a compact fixed kind set. Process
// scoring needs three Meta keys, but only function/method rows pay that decode;
// the rest of the node corpus is never scanned or materialized.
func (s *Store) NodesByKindsSeq(kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	_, args := aggDedupeNodeKinds(kinds)
	return func(yield func(*graph.Node) bool) {
		if len(args) == 0 {
			return
		}
		query := `SELECT ` + lookupNodeCols + ` FROM nodes WHERE kind IN (` +
			inPlaceholders(len(args)) + `) AND view_gen = ?`
		qArgs := append(args, s.viewGen)
		if w := s.effectiveWithdrawn(); w != nil {
			notIn, wArgs := w.notInSQL("repo_prefix")
			query += ` AND ` + notIn
			qArgs = append(qArgs, wArgs...)
		}
		rows, err := s.db.Query(query, qArgs...)
		if err != nil {
			panicOnFatal(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			node, scanErr := scanNodeCursor(rows)
			if scanErr != nil {
				panicOnFatal(scanErr)
				return
			}
			if node != nil && !yield(node) {
				return
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			panicOnFatal(rowsErr)
		}
	}
}

// NodeIDNamesByKindsSeq keeps symbol-name indexing disk-resident and projects
// only the two consumed columns. Empty repoPrefix is the global view used by
// cross-repository content linking; a non-empty prefix is pushed into SQL.
func (s *Store) NodeIDNamesByKindsSeq(repoPrefix string, kinds ...graph.NodeKind) iter.Seq[graph.NodeIDName] {
	_, kindArgs := aggDedupeNodeKinds(kinds)
	return func(yield func(graph.NodeIDName) bool) {
		if len(kindArgs) == 0 {
			return
		}
		w := s.effectiveWithdrawn()
		if w != nil && repoPrefix != "" && w.has(repoPrefix) {
			return
		}
		query := `SELECT id, name FROM nodes WHERE kind IN (` + inPlaceholders(len(kindArgs)) + `)`
		args := append([]any(nil), kindArgs...)
		if repoPrefix != "" {
			query += ` AND repo_prefix = ?`
			args = append(args, repoPrefix)
		}
		query += ` AND view_gen = ?`
		args = append(args, s.viewGen)
		if w != nil && repoPrefix == "" {
			notIn, wArgs := w.notInSQL("repo_prefix")
			query += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		query += ` ORDER BY name, id`
		rows, err := s.db.Query(query, args...)
		if err != nil {
			panicOnFatal(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var row graph.NodeIDName
			if err := rows.Scan(&row.ID, &row.Name); err != nil {
				panicOnFatal(err)
				return
			}
			if !yield(row) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			panicOnFatal(err)
		}
	}
}

// EdgesLightSeqErr is the context-aware, error-reporting sibling of
// EdgesLightSeq. It checks store readiness before empty-kind short-circuits,
// honors ctx cancellation in both snapshot and analysis-paged modes, and
// surfaces query, scan, close, and cancellation errors through the returned
// error function while leaving caller early-breaks error-free when ctx is live.
func (s *Store) EdgesLightSeqErr(ctx context.Context, kinds ...graph.EdgeKind) (iter.Seq[*graph.Edge], func() error) {
	if s.coreless() || s.db == nil {
		return func(func(*graph.Edge) bool) {}, func() error { return sql.ErrConnDone }
	}
	if ctx == nil {
		ctx = s.readContext()
	}
	if err := ctx.Err(); err != nil {
		return func(func(*graph.Edge) bool) {}, func() error { return err }
	}
	_, kindsArgs := aggDedupeEdgeKinds(kinds)
	if len(kindsArgs) == 0 {
		return func(func(*graph.Edge) bool) {}, func() error { return nil }
	}
	var scanErr error
	if s.analysisPaged {
		seq := func(yield func(*graph.Edge) bool) {
			if err := ctx.Err(); err != nil {
				scanErr = err
				return
			}
			indexed, err := analysisProjectionIndexPresent(ctx, s.db, edgesByGenerationIndexName)
			if err != nil {
				scanErr = err
				return
			}
			var high int64
			err = s.db.QueryRowContext(ctx, edgeGenerationHighWaterSQL(indexed), s.viewGen).Scan(&high)
			if err != nil {
				scanErr = err
				return
			}
			w := s.effectiveWithdrawn()
			var after int64
			query := edgesLightPageSQLWithdrawn(indexed, len(kindsArgs), w)
			for after < high {
				if err := ctx.Err(); err != nil {
					scanErr = err
					return
				}
				args := make([]any, 0, 3+len(kindsArgs)+1)
				args = append(args, s.viewGen, after, high)
				args = append(args, kindsArgs...)
				if w != nil {
					_, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
					args = append(args, wArgs...)
				}
				args = append(args, analysisProjectionPageSize)
				page, scanned, last, err := s.edgesLightPage(ctx, s.db, query, args...)
				if err != nil {
					scanErr = err
					return
				}
				for _, edge := range page {
					if err := ctx.Err(); err != nil {
						scanErr = err
						return
					}
					if !yield(edge) {
						if err := ctx.Err(); err != nil {
							scanErr = err
						}
						return
					}
				}
				if scanned < analysisProjectionPageSize {
					break
				}
				after = last
			}
			if err := ctx.Err(); err != nil {
				scanErr = err
			}
		}
		return seq, func() error { return scanErr }
	}
	seq := func(yield func(*graph.Edge) bool) {
		if err := ctx.Err(); err != nil {
			scanErr = err
			return
		}
		query := edgesLightSnapshotSQL(len(kindsArgs), s.viewGen)
		queryArgs := make([]any, 0, len(kindsArgs)+1)
		queryArgs = append(queryArgs, kindsArgs...)
		queryArgs = append(queryArgs, s.viewGen)
		if w := s.effectiveWithdrawn(); w != nil {
			edgeCond, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
			query += ` AND ` + edgeCond
			queryArgs = append(queryArgs, wArgs...)
		}
		rows, err := s.db.QueryContext(ctx, query, queryArgs...)
		if err != nil {
			scanErr = err
			return
		}
		stoppedEarly := false
		for rows.Next() {
			edge, err := s.scanEdgeLight(rows)
			if err != nil {
				_ = rows.Close()
				scanErr = err
				return
			}
			if err := ctx.Err(); err != nil {
				_ = rows.Close()
				scanErr = err
				return
			}
			if edge != nil && !yield(edge) {
				stoppedEarly = true
				break
			}
		}
		if stoppedEarly {
			closeErr := rows.Close()
			if err := ctx.Err(); err != nil {
				scanErr = err
			} else if closeErr != nil {
				scanErr = closeErr
			}
			return
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			scanErr = err
			return
		}
		if err := rows.Close(); err != nil {
			scanErr = err
			return
		}
		if err := ctx.Err(); err != nil {
			scanErr = err
		}
	}
	return seq, func() error { return scanErr }
}

var (
	_ graph.NodeLightSequencer          = (*Store)(nil)
	_ graph.LightEdgeSequencer          = (*Store)(nil)
	_ graph.CheckedLightEdgeSequencer   = (*Store)(nil)
	_ graph.NodesByKindsSequencer       = (*Store)(nil)
	_ graph.NodeIDNamesByKindsSequencer = (*Store)(nil)
)
