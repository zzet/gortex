//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestStructuralReplaceGateIsPerFile(t *testing.T) {
	var g structuralReplaceGate
	start, open, wake := g.openFor([]string{"a.go"})
	require.False(t, open)
	require.Nil(t, wake)

	endA := g.begin("a.go")
	_, open, _ = g.openFor([]string{"b.go"})
	require.False(t, open, "a window over a.go leaves b.go readable")
	_, open, wake = g.openFor([]string{"b.go", "a.go"})
	require.True(t, open)
	require.NotNil(t, wake)
	require.True(t, g.touchedSince(start, []string{"a.go"}))
	require.False(t, g.touchedSince(start, []string{"b.go"}), "a.go's window did not touch b.go")

	endA()
	select {
	case <-wake:
	default:
		t.Fatal("ending a window wakes its readers")
	}
	endA() // idempotent
	seq, open, _ := g.openFor([]string{"a.go"})
	require.False(t, open)
	require.Zero(t, g.inFlight)

	endAll := g.begin()
	_, open, _ = g.openFor([]string{"b.go"})
	require.True(t, open, "a window with no paths covers every file")
	endAll()
	require.True(t, g.touchedSince(seq, []string{"b.go"}))

	// A read spanning more events than the ring holds is answered true.
	seq, _, _ = g.openFor(nil)
	for range replaceEventRing {
		g.begin("c.go")()
	}
	require.True(t, g.touchedSince(seq, []string{"z.go"}), "past the ring, the answer is conservative")
	seq, _, _ = g.openFor(nil)
	g.begin("c.go")()
	require.False(t, g.touchedSince(seq, []string{"z.go"}))

	// safe_delete's whole-indexer view is unchanged.
	end := g.begin("d.go")
	_, idle := g.state()
	require.NotNil(t, idle)
	end()
	_, idle = g.state()
	require.Nil(t, idle)
}

func TestOutgoingEndpointFilesNameCallees(t *testing.T) {
	out := map[string][]*graph.Edge{
		"caller.go::Remote": {
			{From: "caller.go::Remote", To: "main.go::Target", Kind: graph.EdgeCalls},
			{From: "caller.go::Remote", To: "stub-target", Kind: graph.EdgeCalls},
			nil,
		},
	}
	files := outgoingEndpointFiles(out, map[string]*graph.Node{"stub-target": {ID: "stub-target", FilePath: "lib.go"}})
	require.ElementsMatch(t, []string{"main.go", "lib.go"}, files)
	require.Empty(t, outgoingEndpointFiles(nil, nil))
}
