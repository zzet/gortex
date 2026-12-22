package indexer

import "github.com/zzet/gortex/internal/graph"

// recordedGraph wraps *graph.Graph with graph.RecordedEdgeReader so unit tests
// exercise editDeltaBelowRowsSource end to end.
type recordedGraph struct {
	*graph.Graph
}

func (r recordedGraph) RecordedEdgesAt(paths []string) []*graph.Edge {
	want := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		want[p] = struct{}{}
	}
	var out []*graph.Edge
	for _, e := range r.AllEdges() {
		if e == nil {
			continue
		}
		if _, ok := want[e.FilePath]; ok {
			out = append(out, e)
		}
	}
	return out
}

type chainGenLayer struct {
	*graph.OverlayLayer
	gen int64
}

func (l *chainGenLayer) GenerationID() int64 { return l.gen }
