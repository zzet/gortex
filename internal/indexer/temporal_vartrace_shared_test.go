package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// stubEdgeFrom returns the lone outbound temporal.stub edge of the named node.
func stubEdgeFrom(t *testing.T, g graph.Store, name string) *graph.Edge {
	t.Helper()
	ns := g.FindNodesByName(name)
	require.NotEmpty(t, ns, "node %s must exist", name)
	for _, e := range g.GetOutEdges(ns[0].ID) {
		if e != nil && e.Meta != nil && e.Meta["via"] == "temporal.stub" {
			return e
		}
	}
	require.FailNow(t, "no temporal.stub edge", "from %s", name)
	return nil
}
