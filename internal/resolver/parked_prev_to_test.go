package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Given a JS/TS exact call a re-index parked (it records the target it held,
// graph.RecordParkedPrevTo), when the LSP binds it, inline on a file resolve
// or in the deferred batch of a whole pass, then the bound edge keeps no
// parked record: a later safe delete must not count it as still parked.
func TestLSPBindDropsTheParkedRecord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resolve func(r *Resolver, path string)
	}{
		{"inline", func(r *Resolver, path string) { r.ResolveFile(path) }},
		{"deferred batch", func(r *Resolver, _ string) { r.ResolveAll() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			const defPath, callerPath = "lib.ts", "page.ts"
			const target = defPath + "::f"
			g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "f", Language: "typescript",
				FilePath: defPath, StartLine: 1, EndLine: 1})
			g.AddNode(&graph.Node{ID: callerPath, Kind: graph.KindFile, Name: callerPath, Language: "typescript", FilePath: callerPath})
			g.AddNode(&graph.Node{ID: callerPath + "::g", Kind: graph.KindFunction, Name: "g", Language: "typescript",
				FilePath: callerPath, StartLine: 1, EndLine: 3})
			parked := &graph.Edge{From: callerPath + "::g", To: target, Kind: graph.EdgeCalls, FilePath: callerPath, Line: 2,
				Meta: map[string]any{graph.JSBindingNameMeta: "k"}}
			graph.RecordParkedPrevTo(parked)
			parked.To = graph.UnresolvedMarker + "k"
			g.AddEdge(parked)
			r := New(g)
			r.SetLSPHelper(&fakeLSPHelper{defs: map[lspKey]lspAnswer{{path: callerPath, line: 2, name: "k"}: {defPath: defPath, defLine: 1}}})

			tc.resolve(r, callerPath)

			out := g.GetOutEdges(callerPath + "::g")
			require.Len(t, out, 1)
			require.Equal(t, target, out[0].To, "the LSP bound the call")
			assert.Equal(t, "lsp", out[0].Meta["resolved_by"])
			assert.Empty(t, graph.RestubPrevTo(out[0]), "the bound edge keeps no parked record: %v", out[0].Meta)
		})
	}
}
