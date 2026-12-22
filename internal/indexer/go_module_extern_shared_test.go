package indexer

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

type goModulePublishScanCountingStore struct {
	graph.Store
	scans int
}

func (s *goModulePublishScanCountingStore) ExternalCallCandidateEdgesSeq() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		s.scans++
		for e := range s.Store.(graph.ExternalCallCandidateIterator).ExternalCallCandidateEdgesSeq() {
			if !yield(e) {
				return
			}
		}
	}
}
