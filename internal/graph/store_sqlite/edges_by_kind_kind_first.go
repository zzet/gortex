package store_sqlite

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// EdgesByKindKindFirst is EdgesByKind driven by the kind index whatever the
// handle's generation. EdgesByKind reads a derived generation through its
// generation index because derived generations are usually sparse working-tree
// layers; a dedicated root generation is a whole corpus, and that path then
// reads every edge of it for one kind. A caller that knows the handle is the
// bottom of a composed view (a whole corpus) asks for the kind-first plan: the
// rows of one kind, filtered to the generation.
func (s *Store) EdgesByKindKindFirst(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if s.analysisPaged {
		return func(yield func(*graph.Edge) bool) {
			s.yieldEdgesOfKind(kind, true, yield)
		}
	}
	return func(yield func(*graph.Edge) bool) {
		if s.kindGenerationIndexPresent() {
			out, err := s.queryEdgesSQLChecked(kindGenerationEdgesByKindSQL, string(kind), s.viewGen)
			if isNoSuchIndexErr(err) {
				s.forgetKindGenerationIndex()
			} else if err != nil {
				panicOnFatal(err)
				return
			} else {
				for _, e := range out {
					if !yield(e) {
						return
					}
				}
				return
			}
		}
		out := s.queryEdgesSQL(baseEdgesByKindSQL, string(kind), s.viewGen)
		for _, e := range out {
			if !yield(e) {
				return
			}
		}
	}
}
