package mcp

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/rerank"
)

func sourcePreservationCandidate(id string, textRank int, sourceSignal float64) *rerank.Candidate {
	candidate := &rerank.Candidate{
		Node:       &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: id + ".go"},
		TextRank:   textRank,
		VectorRank: -1,
	}
	if sourceSignal > 0 {
		candidate.Signals = map[string]float64{exploreSourceLiteralSignal: sourceSignal}
	}
	return candidate
}
