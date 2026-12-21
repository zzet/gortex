package mcp

import "github.com/zzet/gortex/internal/graph"

type kindAdjacencySpy struct {
	graph.Reader
	rows, queries, allNodes, allEdges int
}

func (r *kindAdjacencySpy) GetOutEdges(id string) []*graph.Edge {
	r.queries++
	edges := r.Reader.GetOutEdges(id)
	r.rows += len(edges)
	return edges
}
func (r *kindAdjacencySpy) GetInEdges(id string) []*graph.Edge {
	r.queries++
	edges := r.Reader.GetInEdges(id)
	r.rows += len(edges)
	return edges
}
func (r *kindAdjacencySpy) AllNodes() []*graph.Node {
	r.allNodes++
	return r.Reader.AllNodes()
}
func (r *kindAdjacencySpy) AllEdges() []*graph.Edge {
	r.allEdges++
	return r.Reader.AllEdges()
}
