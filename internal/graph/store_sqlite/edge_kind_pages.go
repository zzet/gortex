package store_sqlite

import (
	"database/sql"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// edgesByKindHint names edges_by_kind (view_gen, kind) in a by-kind read. Left to
// itself the planner may seek the generation in another index and read every edge
// of it to find one kind. Entries of one kind are in edge id order.
const edgesByKindHint = ` INDEXED BY ` + edgesByKindIndexName

// edgesByFromHint, edgesByToHint and edgesByFileHint name the index that finds
// edges by source, target or file, in the statements of a save and in the list of
// unused symbols. After the statistics were measured in a small store the planner
// otherwise reads every edge, however large the store has grown: the generation in
// edges_by_from_line_kind, which holds the whole identity of an edge, or in
// edges_by_generation, or the table itself.
const (
	edgesByFromHint = ` INDEXED BY edges_by_from_line_kind`
	edgesByToHint   = ` INDEXED BY edges_by_to`
	edgesByFileHint = ` INDEXED BY ` + edgesByFileIndexName
)

var edgeIndexHint = regexp.MustCompile(` INDEXED BY edges_by_\w+`)

// readIndexed runs a statement that names indexes of edges. A cold bulk window
// drops most of them, and naming a missing one fails the statement before it
// starts: it then runs with no index of edges named.
func readIndexed[T any](query string, read func(query string) (T, error)) (T, error) {
	out, err := read(query)
	if isNoSuchIndexErr(err) {
		out, err = read(edgeIndexHint.ReplaceAllString(query, ""))
	}
	return out, err
}

// isNoSuchIndexErr reports an INDEXED BY naming an index that is gone.
func isNoSuchIndexErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such index")
}

// edgeKindPages pages one kind's edges of a BindAnalysisPages handle's
// generation by edge id. Each page is its own statement and its cursor closes
// before any row is yielded, so no read snapshot is held across a large kind
// or while the caller works on the rows. Default handles keep single-statement
// snapshot reads; only callers that opt into BindAnalysisPages (and check for
// an analysis revision change) use edgeKindPages. The high-water mark is read
// once per call: an edge inserted (or rewritten by delete and insert) after
// the call starts has a larger id and is not yielded, so no edge is yielded
// twice. A row deleted before its page is read is not yielded either, which a
// single statement's snapshot would still have returned.
type edgeKindPages struct {
	s    *Store
	high int64
}

// newEdgeKindPages reads the generation's high-water mark. ok is false when the
// generation holds no edge.
func (s *Store) newEdgeKindPages() (edgeKindPages, bool) {
	p := edgeKindPages{s: s}
	err := s.db.QueryRow(edgeGenerationHighWaterSQL(true), s.viewGen).Scan(&p.high)
	if isNoSuchIndexErr(err) {
		err = s.db.QueryRow(edgeGenerationHighWaterSQL(false), s.viewGen).Scan(&p.high)
	}
	if err != nil {
		panicOnFatal(err)
		return p, false
	}
	return p, p.high > 0
}

// edgeKindPageSQL is one page of one kind: the rows with id in (?, ?] in id
// order. Its parameters are the generation, the kind, the bounds and the limit,
// in that order.
func edgeKindPageSQL(cols string) string {
	return `SELECT id, ` + cols + ` FROM edges` + edgesByKindHint +
		` WHERE view_gen = ? AND kind = ? AND id > ? AND id <= ? ORDER BY id LIMIT ?`
}

// page reads the rows of kind after after, handing each to scan. It returns
// the last id read and how many rows were read.
func (p *edgeKindPages) page(kind graph.EdgeKind, cols string, after int64, scan func(*edgeReader, *analysisEdgePageScanner) error) (int64, int, error) {
	read := p.s.newEdgeReader()
	q := edgeKindPageSQL(cols)
	args := []any{p.s.viewGen, string(kind), after, p.high}
	if w := p.s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q = spliceWithdrawnSQL(q, " ORDER BY id LIMIT ?", " AND "+edgePred+" ORDER BY id LIMIT ?")
		args = append(args, wArgs...)
	}
	args = append(args, analysisProjectionPageSize)
	rows, err := readIndexed(read.sql(q), func(query string) (*sql.Rows, error) {
		return p.s.db.Query(query, args...)
	})
	if err != nil {
		return after, 0, err
	}
	defer rows.Close()
	scanner := analysisEdgePageScanner{rows: rows, id: after}
	count := 0
	for rows.Next() {
		if err := scan(read, &scanner); err != nil {
			return scanner.id, count, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return scanner.id, count, err
	}
	return scanner.id, count, rows.Close()
}

// pageEdgesOfKind reads every row of kind page by page, collecting what scan
// returns (keep false skips a row; the row's id is in the scanner after its
// Scan) and yielding each page only after its cursor is closed. It returns false when yield stopped the read or a read
// failed.
func pageEdgesOfKind[T any](
	s *Store,
	kind graph.EdgeKind,
	cols string,
	scan func(*edgeReader, *analysisEdgePageScanner) (T, bool, error),
	yield func(T) bool,
) bool {
	pages, ok := s.newEdgeKindPages()
	if !ok {
		return true
	}
	var after int64
	for after < pages.high {
		var batch []T
		last, read, err := pages.page(kind, cols, after, func(read *edgeReader, row *analysisEdgePageScanner) error {
			value, keep, err := scan(read, row)
			if err == nil && keep {
				batch = append(batch, value)
			}
			return err
		})
		if err != nil {
			panicOnFatal(err)
			return false
		}
		for _, value := range batch {
			if !yield(value) {
				return false
			}
		}
		if read < analysisProjectionPageSize {
			return true
		}
		after = last
	}
	return true
}

// yieldEdgesOfKind pages full edge rows (Meta decoded) of one kind.
func (s *Store) yieldEdgesOfKind(kind graph.EdgeKind, yield func(*graph.Edge) bool) bool {
	return pageEdgesOfKind(s, kind, lookupEdgeCols, func(read *edgeReader, row *analysisEdgePageScanner) (*graph.Edge, bool, error) {
		edge, err := read.scan(row)
		return edge, edge != nil, err
	}, yield)
}
