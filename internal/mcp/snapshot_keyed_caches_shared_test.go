package mcp

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// walkTestGraph is a two-package call chain with enough structure for a
// seeded walk to spread mass beyond the seed.
func walkTestGraph(t *testing.T) *graph.Graph {
	t.Helper()
	g := graph.New()
	for _, n := range []struct{ id, name, file string }{
		{"a.go::A", "A", "a.go"},
		{"b.go::B", "B", "b.go"},
		{"c.go::C", "C", "c.go"},
	} {
		g.AddNode(&graph.Node{ID: n.id, Kind: graph.KindFunction, Name: n.name, FilePath: n.file, Language: "go"})
	}
	g.AddEdge(&graph.Edge{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2})
	g.AddEdge(&graph.Edge{From: "b.go::B", To: "c.go::C", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 2})
	return g
}

func chainViewContext(checkout, fingerprint, root string, reader graph.Reader) context.Context {
	return withRequestView(context.Background(), &requestView{
		reader:   reader,
		viewRoot: root,
		rider: &graphview.ViewRider{
			GraphID: "g1", CheckoutID: checkout, ViewFingerprint: fingerprint,
		},
	})
}
