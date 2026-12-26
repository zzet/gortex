package store_sqlite

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertion: *Store serves the value-reference placeholder scan.
var _ graph.ValueRefPlaceholderScanner = (*Store)(nil)

// ValueRefPlaceholderEdges implements graph.ValueRefPlaceholderScanner. The
// extractor emits these reads into one bare target namespace; applyRepoPrefix
// has preserved unresolved targets since before value-ref extraction existed,
// so snapshots containing value-ref candidates use the same form. The range
// rides the text index of symbol_ids and keeps the full edge payload because the
// resolver revalidates Meta["via"] and reads Meta["name"].
func (s *Store) ValueRefPlaceholderEdges() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		edges := s.queryEdgesSQL(`SELECT `+lookupEdgeCols+`
FROM symbol_ids AS target CROSS JOIN edges INDEXED BY edges_by_to ON to_key = target.key
WHERE target.text >= 'unresolved::valueref::'
  AND target.text < 'unresolved::valueref:;'
  AND kind = 'reads'
  AND view_gen = ?`, s.viewGen)
		for _, edge := range edges {
			if !yield(edge) {
				return
			}
		}
	}
}
