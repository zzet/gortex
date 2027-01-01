package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestResolveEdgeKeepsSemanticReadKindOnRebind(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "caller.go", Kind: graph.KindFile, Name: "caller.go", FilePath: "caller.go", Language: "go"},
		{ID: "target.go", Kind: graph.KindFile, Name: "target.go", FilePath: "target.go", Language: "go"},
		{ID: "target.go::target", Kind: graph.KindFunction, Name: "target", FilePath: "target.go", StartLine: 3, EndLine: 3, Language: "go"},
	}, nil)

	r := New(g)

	semanticRead := &graph.Edge{
		From:     "caller.go",
		To:       graph.UnresolvedMarker + "target",
		Kind:     graph.EdgeReads,
		FilePath: "caller.go",
		Line:     5,
		Meta:     map[string]any{"semantic_source": "go-types"},
	}
	_, changed := r.resolveEdge(semanticRead, &ResolveStats{})
	require.True(t, changed)
	assert.Equal(t, "target.go::target", semanticRead.To)
	assert.Equal(t, graph.EdgeReads, semanticRead.Kind, "semantic EdgeReads must stay reads on re-resolution")

	astRead := &graph.Edge{
		From:     "caller.go",
		To:       graph.UnresolvedMarker + "target",
		Kind:     graph.EdgeReads,
		FilePath: "caller.go",
		Line:     6,
	}
	_, changed = r.resolveEdge(astRead, &ResolveStats{})
	require.True(t, changed)
	assert.Equal(t, "target.go::target", astRead.To)
	assert.Equal(t, graph.EdgeReferences, astRead.Kind, "heuristic EdgeReads still promotes to references")
}

func TestKeepsSemanticReadKind(t *testing.T) {
	assert.False(t, keepsSemanticReadKind(nil))
	assert.False(t, keepsSemanticReadKind(&graph.Edge{}))
	assert.False(t, keepsSemanticReadKind(&graph.Edge{Meta: map[string]any{}}))
	assert.False(t, keepsSemanticReadKind(&graph.Edge{Meta: map[string]any{"semantic_source": ""}}))
	assert.True(t, keepsSemanticReadKind(&graph.Edge{Meta: map[string]any{"semantic_source": "go-types"}}))
}
