package mcp

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search/rerank"
)

type quotedRecallCountingStore struct {
	*store_sqlite.Store
	hits         map[string][]graph.ContentHit
	searchLimits []int
	searchRows   []int
	graphLookups int
}

func (s *quotedRecallCountingStore) SearchContent(term, _ string, limit int) ([]graph.ContentHit, error) {
	hits := s.hits[term]
	if limit < len(hits) {
		hits = hits[:limit]
	}
	s.searchLimits = append(s.searchLimits, limit)
	s.searchRows = append(s.searchRows, len(hits))
	return append([]graph.ContentHit(nil), hits...), nil
}

func (s *quotedRecallCountingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.graphLookups++
	return s.Store.GetNodesByIDs(ids)
}

func candidateByID(candidates []*rerank.Candidate, id string) *rerank.Candidate {
	for _, candidate := range candidates {
		if candidate != nil && candidate.Node != nil && candidate.Node.ID == id {
			return candidate
		}
	}
	return nil
}
