package mcp

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// Hide only the new summary capability, retaining the existing scoped fallback.
type findFilesFullProjectionStore struct {
	graph.Store
	selected graph.ScopedNodeProjectionSequencer
}

func (s findFilesFullProjectionStore) NodesInScopeSeq(repos, files []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	return s.selected.NodesInScopeSeq(repos, files, kinds...)
}
func (s findFilesFullProjectionStore) NodesLightInScopeSeq(repos, files []string) iter.Seq[*graph.Node] {
	return s.selected.NodesLightInScopeSeq(repos, files)
}
