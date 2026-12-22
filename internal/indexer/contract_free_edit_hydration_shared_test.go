package indexer

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// contractHydrationProbe preserves the graph's projection capabilities while
// observing the two repository-wide projections used to restore a registry.
type contractHydrationProbe struct {
	*graph.Graph
	ownerReads, ownerRows, scalarReads, scalarRows int
}

func (p *contractHydrationProbe) RepoEdgesByKinds(repos []string, kinds []graph.EdgeKind) []graph.RepoEdgeRow {
	rows := p.Graph.RepoEdgesByKinds(repos, kinds)
	if len(kinds) == 2 && ((kinds[0] == graph.EdgeProvides && kinds[1] == graph.EdgeConsumes) ||
		(kinds[1] == graph.EdgeProvides && kinds[0] == graph.EdgeConsumes)) {
		p.ownerReads++
		p.ownerRows += len(rows)
	}
	return rows
}

func (p *contractHydrationProbe) NodesInScopeSeq(repos, files []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	inner := graph.NodesInScopeSeq(p.Graph, repos, files, kinds...)
	if len(files) != 0 || len(kinds) != 1 || kinds[0] != graph.KindContract {
		return inner
	}
	p.scalarReads++
	return func(yield func(*graph.Node) bool) {
		for node := range inner {
			p.scalarRows++
			if !yield(node) {
				return
			}
		}
	}
}

func (p *contractHydrationProbe) NodesLightInScopeSeq(repos, files []string) iter.Seq[*graph.Node] {
	return graph.NodesLightInScopeSeq(p.Graph, repos, files)
}

func (p *contractHydrationProbe) EdgesInScopeSeq(repos, files []string, kinds ...graph.EdgeKind) iter.Seq[graph.ScopedEdgeRow] {
	return graph.EdgesInScopeSeq(p.Graph, repos, files, kinds...)
}
