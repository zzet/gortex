package store_sqlite

import "github.com/zzet/gortex/internal/graph"

// edgeKindPages pages one kind's edges of the handle's generation by edge id.
// Each page is its own statement and its cursor closes before any row is
// yielded, so no read snapshot is held across a large kind or while the
// caller works on the rows. The high-water mark is read once per call: an
// edge inserted (or rewritten by delete and insert) after the call starts has
// a larger id and is not yielded, so no edge is yielded twice. A row deleted
// before its page is read is not yielded either, which a single statement's
// snapshot would still have returned.
//
// Each read keeps the access path its single statement had. The base
// generation, and any call that asks for it kind first, reads edges_by_kind
// with view_gen kept out of index selection ("+view_gen": with view_gen
// usable the planner can seek the generation's prefix of edges_by_generation
// or edges_by_to and read every edge of the generation to find one kind); a
// derived generation reads its own rows through edges_by_generation. Either index can be missing
// (edges_by_kind is dropped inside a cold bulk window, edges_by_generation is
// optional), and INDEXED BY a missing index fails the statement, so a missing
// index is never named: the read is left to the planner, and a page that
// finds its index dropped since the probe is read again unhinted.
type edgeKindPages struct {
	s               *Store
	generationFirst bool
	hint            string
	high            int64
}

// newEdgeKindPages probes the indexes and the generation's high-water mark.
// ok is false when the generation holds no edge.
func (s *Store) newEdgeKindPages(kindFirst bool) (edgeKindPages, bool) {
	p := edgeKindPages{s: s, generationFirst: !kindFirst && s.viewGen > baseViewGeneration}
	generationIndexed := s.edgeGenerationIndexPresent()
	switch {
	case p.generationFirst && generationIndexed:
		p.hint = edgesByGenerationIndexName
	case !p.generationFirst && s.edgeKindIndexPresent():
		p.hint = edgesByKindIndexName
	}
	err := s.db.QueryRow(edgeGenerationHighWaterSQL(generationIndexed), s.viewGen).Scan(&p.high)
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
// order. Its parameters are the generation, the kind, the bounds and the
// limit, in that order, whatever the access path.
func edgeKindPageSQL(cols, hint string, generationFirst bool) string {
	generation := `+view_gen = ?`
	if generationFirst {
		generation = `view_gen > 0 AND view_gen = ?`
	}
	source := `edges`
	if hint != "" {
		source += ` INDEXED BY ` + hint
	}
	return `SELECT id, ` + cols + ` FROM ` + source + ` WHERE ` + generation +
		` AND kind = ? AND id > ? AND id <= ? ORDER BY id LIMIT ?`
}

// page reads the rows of kind after after, handing each to scan. It returns
// the last id read and how many rows were read.
func (p *edgeKindPages) page(kind graph.EdgeKind, cols string, after int64, scan func(*analysisEdgePageScanner) error) (int64, int, error) {
	args := []any{p.s.viewGen, string(kind), after, p.high, analysisProjectionPageSize}
	rows, err := p.s.db.Query(edgeKindPageSQL(cols, p.hint, p.generationFirst), args...)
	if isNoSuchIndexErr(err) && p.hint != "" {
		p.hint = ""
		rows, err = p.s.db.Query(edgeKindPageSQL(cols, p.hint, p.generationFirst), args...)
	}
	if err != nil {
		return after, 0, err
	}
	defer rows.Close()
	scanner := analysisEdgePageScanner{rows: rows, id: after}
	read := 0
	for rows.Next() {
		if err := scan(&scanner); err != nil {
			return scanner.id, read, err
		}
		read++
	}
	if err := rows.Err(); err != nil {
		return scanner.id, read, err
	}
	return scanner.id, read, rows.Close()
}

// pageEdgesOfKind reads every row of kind page by page, collecting what scan
// returns (keep false skips a row; the row's id is in the scanner after its
// Scan) and yielding each page only after its cursor is closed. It returns false when yield stopped the read or a read
// failed.
func pageEdgesOfKind[T any](
	s *Store,
	kind graph.EdgeKind,
	kindFirst bool,
	cols string,
	scan func(*analysisEdgePageScanner) (T, bool, error),
	yield func(T) bool,
) bool {
	pages, ok := s.newEdgeKindPages(kindFirst)
	if !ok {
		return true
	}
	var after int64
	for after < pages.high {
		var batch []T
		last, read, err := pages.page(kind, cols, after, func(row *analysisEdgePageScanner) error {
			value, keep, err := scan(row)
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
func (s *Store) yieldEdgesOfKind(kind graph.EdgeKind, kindFirst bool, yield func(*graph.Edge) bool) bool {
	return pageEdgesOfKind(s, kind, kindFirst, lookupEdgeCols, func(row *analysisEdgePageScanner) (*graph.Edge, bool, error) {
		edge, err := s.scanEdgeCursor(row)
		return edge, edge != nil, err
	}, yield)
}

// yieldLightEdgesOfKind pages meta-less edge rows of one kind.
func (s *Store) yieldLightEdgesOfKind(kind graph.EdgeKind, yield func(*graph.Edge) bool) bool {
	return pageEdgesOfKind(s, kind, false, edgeColsLight, func(row *analysisEdgePageScanner) (*graph.Edge, bool, error) {
		edge, err := s.scanEdgeLight(row)
		return edge, edge != nil, err
	}, yield)
}
