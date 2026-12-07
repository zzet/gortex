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

	// Lowercase binding is not Node Buffer evidence.
	_, ok = classifyBuiltinWithReceiver("from", "ts", "buffer")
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
		From: "src/app.ts::bytes", To: "unresolved::Buffer.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{"receiver_name": "Buffer", "receiver_builtin": "buffer"},
	}
	arrayCall := &graph.Edge{
		From: "src/app.ts::items", To: "unresolved::Array.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 3,
		Meta: map[string]any{"receiver_name": "Array", "receiver_builtin": "array"},
	}
	g.AddEdge(bufferCall)
	g.AddEdge(arrayCall)

	stats := New(g).ResolveAll()
	assert.Equal(t, 2, stats.External)
	assert.Equal(t, "builtin::ts::buffer.static::from", bufferCall.To)
	assert.Equal(t, "builtin::ts::array.static::from", arrayCall.To)
	assert.NotEqual(t, bufferCall.To, arrayCall.To)
}

func TestResolveAll_LowercaseBufferStaysUnresolved(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "src/app.ts", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app.ts::bytes", Kind: graph.KindFunction, Name: "bytes", FilePath: "src/app.ts", Language: "typescript"})

	call := &graph.Edge{
		From: "src/app.ts::bytes", To: "unresolved::*.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{"receiver_name": "buffer"},
	}
	g.AddEdge(call)

	New(g).ResolveAll()
	assert.True(t, graph.IsUnresolvedTarget(call.To),
		"lowercase buffer must not become Node Buffer builtin, got %s", call.To)
}

func TestResolveAll_ShadowedBufferStaysUnresolved(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "src/app.ts", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app.ts::bytes", Kind: graph.KindFunction, Name: "bytes", FilePath: "src/app.ts", Language: "typescript"})

	call := &graph.Edge{
		From: "src/app.ts::bytes", To: "unresolved::Buffer.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{
			"receiver_name":            "Buffer",
			graph.JSLexicalBindingMeta: graph.JSLexicalLocal,
		},
	}
	g.AddEdge(call)

	New(g).ResolveAll()
	assert.True(t, graph.IsUnresolvedTarget(call.To),
		"shadowed Buffer binding must stay unresolved, got %s", call.To)
}

func TestResolveAll_SameLineBufferAndArrayBothSurvive(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "src/app.ts", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app.ts::both", Kind: graph.KindFunction, Name: "both", FilePath: "src/app.ts", Language: "typescript"})

	bufferCall := &graph.Edge{
		From: "src/app.ts::both", To: "unresolved::Buffer.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{"receiver_name": "Buffer", "receiver_builtin": "buffer"},
	}
	arrayCall := &graph.Edge{
		From: "src/app.ts::both", To: "unresolved::Array.from",
		Kind: graph.EdgeCalls, FilePath: "src/app.ts", Line: 2,
		Meta: map[string]any{"receiver_name": "Array", "receiver_builtin": "array"},
	}
	g.AddEdge(bufferCall)
	g.AddEdge(arrayCall)

	// Staging identity includes To, so both same-line receivers survive.
	require.Equal(t, 2, len(g.GetOutEdges("src/app.ts::both")))

	New(g).ResolveAll()

	targets := map[string]bool{}
	for _, e := range g.GetOutEdges("src/app.ts::both") {
		if e.Kind == graph.EdgeCalls {
			targets[e.To] = true
		}
	}
	assert.True(t, targets["builtin::ts::buffer.static::from"], "Buffer.from missing: %#v", targets)
	assert.True(t, targets["builtin::ts::array.static::from"], "Array.from missing: %#v", targets)
}
