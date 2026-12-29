package store_sqlite

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertion: *Store serves the fn-value placeholder scan.
var _ graph.FnValuePlaceholderScanner = (*Store)(nil)

// FnValuePlaceholderEdges implements graph.FnValuePlaceholderScanner: it yields
// only the fn-value gate's placeholder edges, the exact inverse of the
// fn-value exclusion EdgesWithUnresolvedTarget applies. The predicate is the
// SAME two-form filter the v2 migration's dedupeFnValuePlaceholderEdges uses:
// the bare `unresolved::fnvalue::` range rides the text index of symbol_ids (the
// ':;' range end is ':'+1, one past the marker); the multi-repo COPY-rewrite infix
// form rides symbol_ids_fnvalue. Full column set incl. meta — the gate reads Meta["via"] and the captured fn_value_name off each placeholder.
//
// The whole point is that the gate no longer has to scan the entire
// EdgeReferences kind (placeholders + every real reference) and Go-filter on
// every whole-graph synthesizer pass; it pulls the handful of placeholders
// straight off the index instead.
// The two forms are separate queries: inside an OR neither would find its
// targets through an index. The bare form starts at the marker and the infix form
// requires a repo prefix before it, so no edge matches both.
func (s *Store) FnValuePlaceholderEdges() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		bare := s.queryEdgesSQL(fnValueEdgesSQL(``, `target.text >= 'unresolved::fnvalue::' AND target.text < 'unresolved::fnvalue:;'`), s.viewGen)
		for _, e := range bare {
			if !yield(e) {
				return
			}
		}
		prefixed := s.queryEdgesSQL(fnValueEdgesSQL(` INDEXED BY `+symbolFnValueIndexName, `target.`+symbolFnValuePredicate), s.viewGen)
		for _, e := range prefixed {
			if !yield(e) {
				return
			}
		}
	}
}

func fnValueEdgesSQL(targetIndex, targets string) string {
	return `SELECT ` + lookupEdgeCols + `
FROM symbol_ids AS target` + targetIndex + ` CROSS JOIN edges INDEXED BY edges_by_to ON to_key = target.key
WHERE ` + targets + ` AND view_gen = ?`
}
