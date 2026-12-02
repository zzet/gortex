package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRefineStaticBuiltin_BufferFromNotArray(t *testing.T) {
	got, ok := classifyBuiltinWithReceiver("from", "ts", "Buffer")
	require.True(t, ok)
	assert.Equal(t, "buffer.static", got)

	got, ok = classifyBuiltinWithReceiver("from", "ts", "Array")
	require.True(t, ok)
	assert.Equal(t, "array.static", got)

	got, ok = classifyBuiltinWithReceiver("from", "ts", "Uint8Array")
	require.True(t, ok)
	assert.Equal(t, "uint8array.static", got)

	// Unknown constructor spelling: refuse rather than guess Array.
	_, ok = classifyBuiltinWithReceiver("from", "ts", "MyCollection")
	assert.False(t, ok)

	// No receiver evidence: keep the historical name-only Array guess.
	got, ok = classifyBuiltinWithReceiver("from", "ts", "")
	require.True(t, ok)
	assert.Equal(t, "array.static", got)
}

func TestResolveAll_BufferFromNotArrayBuiltin(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "src/app.ts", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app.ts::bytes", Kind: graph.KindFunction, Name: "bytes", FilePath: "src/app.ts", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app.ts::items", Kind: graph.KindFunction, Name: "items", FilePath: "src/app.ts", Language: "typescript"})

	bufferCall := &graph.Edge{
		From: "src/app.ts::bytes", To: "unresolved::*.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{"receiver_name": "Buffer"},
	}
	arrayCall := &graph.Edge{
		From: "src/app.ts::items", To: "unresolved::*.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 3,
		Meta: map[string]any{"receiver_name": "Array"},
	}
	g.AddEdge(bufferCall)
	g.AddEdge(arrayCall)

	stats := New(g).ResolveAll()
	assert.Equal(t, 2, stats.External)
	assert.Equal(t, "builtin::ts::buffer.static::from", bufferCall.To)
	assert.Equal(t, "builtin::ts::array.static::from", arrayCall.To)
	assert.NotEqual(t, bufferCall.To, arrayCall.To)
}
