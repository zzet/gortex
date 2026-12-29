package store_sqlite

import (
	"cmp"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertion: *Store serves the meta-less kind-scoped edge scan.
var _ graph.LightEdgeScanner = (*Store)(nil)

// edgeColsLight is the meta-less edge column projection: the promoted struct
// columns WITHOUT the meta blob (and without resolve_terminal, which lives in
// Meta). It is exactly the ten columns edgeReader.scanLight scans and is shared by
// every meta-less SQLite edge query so projections cannot drift from the
// scanner. Adding meta back here would defeat the whole point — the per-row
// JSON decode this projection exists to skip.
const edgeColsLight = `(SELECT text FROM symbol_ids WHERE key = from_key), (SELECT text FROM symbol_ids WHERE key = to_key), kind, (SELECT text FROM edge_paths WHERE key = file_key), line, confidence, confidence_label, origin, tier, cross_repo`

// AllEdgesLight implements graph.LightEdgeScanner: a kind-scoped edge scan that
// never decodes the meta blob. An empty kinds list scans every edge; supplying
// only empty-string kinds matches nothing (parity with the aggregators). Default
// handles read in one statement to preserve snapshot consistency; a handle bound
// through BindAnalysisPages reads page by page (edgeKindPages) and returns rows
// in edge id order. Meta is left nil; only the promoted fields
// (origin/tier/confidence/confidence_label/cross_repo/line) are hydrated.
func (s *Store) AllEdgesLight(kinds ...graph.EdgeKind) []*graph.Edge {
	w := s.effectiveWithdrawn()
	uniq, args := aggDedupeEdgeKinds(kinds)
	if len(uniq) == 0 {
		if len(kinds) > 0 {
			return nil // caller passed only empty kinds — nothing matches
		}
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			return s.queryEdgesLightSQL(`SELECT `+edgeColsLight+` FROM edges WHERE view_gen = ? AND `+edgePred+` ORDER BY id`, append([]any{s.viewGen}, wArgs...)...)
		}
		return s.queryEdgesLightSQL(`SELECT `+edgeColsLight+` FROM edges WHERE view_gen = ? ORDER BY id`, s.viewGen)
	}
	if !s.analysisPaged {
		q := `SELECT ` + edgeColsLight + ` FROM edges` + edgesByKindHint +
			` WHERE kind IN (` + inPlaceholders(len(args)) + `) AND view_gen = ?`
		params := append(args, s.viewGen)
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			q += ` AND ` + edgePred
			params = append(params, wArgs...)
		}
		q += ` ORDER BY id`
		out, err := readIndexed(q, func(query string) ([]*graph.Edge, error) {
			return s.queryEdgesLightSQLChecked(query, params...)
		})
		panicOnFatal(err)
		return out
	}
	type idEdge struct {
		id   int64
		edge *graph.Edge
	}
	var rows []idEdge
	for _, kind := range uniq {
		pageEdgesOfKind(s, kind, edgeColsLight, func(read *edgeReader, row *analysisEdgePageScanner) (idEdge, bool, error) {
			edge, err := read.scanLight(row)
			return idEdge{id: row.id, edge: edge}, edge != nil, err
		}, func(row idEdge) bool {
			rows = append(rows, row)
			return true
		})
	}
	if len(uniq) > 1 {
		slices.SortFunc(rows, func(a, b idEdge) int { return cmp.Compare(a.id, b.id) })
	}
	out := make([]*graph.Edge, len(rows))
	for i, row := range rows {
		out[i] = row.edge
	}
	return out
}

// queryEdgesLightSQL is the meta-less sibling of queryEdgesSQL: it materialises
// the rows into a slice and closes the cursor before returning (releasing the
// single pooled connection), but scans without the meta column, so the meta column
// is never transferred or decoded. Failures route through panicOnFatal like
// queryEdgesSQL: a teardown-race read degrades to empty, and anything else —
// including a row whose promoted scalars will not scan — is raised rather than
// returned as a silently truncated slice.
func (s *Store) queryEdgesLightSQL(q string, args ...any) []*graph.Edge {
	out, err := s.queryEdgesLightSQLChecked(q, args...)
	if err != nil {
		panicOnFatal(err)
		return out
	}
	return out
}

func (s *Store) queryEdgesLightSQLChecked(q string, args ...any) ([]*graph.Edge, error) {
	read := s.newEdgeReader()
	rows, err := s.db.Query(read.sql(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*graph.Edge
	for rows.Next() {
		e, err := read.scanLight(rows)
		if err != nil {
			return out, err
		}
		if e == nil {
			continue
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}
