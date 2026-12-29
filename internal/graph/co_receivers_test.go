package graph

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A row that leaves the open form drops its list in the store's reindex; one
// that moves between open forms keeps it.
func TestReindexDropsCoReceiversOnBind(t *testing.T) {
	list := []map[string]any{{"receiver_type": "B"}}
	bound := &Edge{From: "f.go::use", To: "unresolved::*.Size", Kind: EdgeCalls, FilePath: "f.go", Line: 3,
		Meta: map[string]any{"receiver_type": "A", CoReceiversMeta: list}}
	open := &Edge{From: "f.go::use", To: "unresolved::*.Len", Kind: EdgeCalls, FilePath: "f.go", Line: 4,
		Meta: map[string]any{"receiver_type": "A", CoReceiversMeta: list}}
	before := bound.Meta
	g := New()
	g.AddBatch([]*Node{{ID: "f.go::use", Kind: KindFunction, Name: "use", FilePath: "f.go"}}, []*Edge{bound, open})

	bound.To = "f.go::A.Size"
	open.To = "unresolved::A.Len"
	g.ReindexEdges([]EdgeReindex{{Edge: bound, OldTo: "unresolved::*.Size"}, {Edge: open, OldTo: "unresolved::*.Len"}})

	require.NotContains(t, bound.Meta, CoReceiversMeta)
	require.Equal(t, "A", bound.Meta["receiver_type"])
	require.Contains(t, before, CoReceiversMeta, "the Meta map is replaced, not mutated")
	require.Equal(t, list, CoReceivers(open))
}
