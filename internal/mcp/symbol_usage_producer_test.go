package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

func rustProducerGraph(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	g := graph.New()
	ext := languages.NewRustExtractor()
	for path, src := range files {
		res, err := ext.Extract(path, []byte(src))
		require.NoError(t, err, "rust extract %s", path)
		g.AddBatch(res.Nodes, res.Edges)
	}
	return g
}

func findNodeByNameKind(g graph.Store, name string, kind graph.NodeKind) *graph.Node {
	for _, n := range g.AllNodes() {
		if n != nil && n.Name == name && n.Kind == kind {
			return n
		}
	}
	return nil
}

// The Rust scope pass stamps its own earned tiers: a receiver-resolved call
// is ast_resolved and a module-path call is ast_inferred. Inferred evidence
// is real type evidence and survives beside an LSP caller in the default
// answer.
func TestFindUsages_RustScopeEvidenceBesideLSPSite(t *testing.T) {
	g := rustProducerGraph(t, map[string]string{
		"lib.rs": `
struct Foo {}
impl Foo {
    fn target(&self) {}
}
fn helper() {}
fn receiver_caller(foo: &Foo) {
    foo.target();
}
fn module_caller() {
    crate::util::helper();
}
`,
	})
	resolver.ResolveRustScopeCalls(g)
	targetMethod := findNodeByNameKind(g, "target", graph.KindMethod)
	require.NotNil(t, targetMethod)
	helper := findNodeByNameKind(g, "helper", graph.KindFunction)
	require.NotNil(t, helper)

	// Verify the real scope pass produced both stamped tiers before adding
	// the LSP caller.
	var receiverOrigin string
	for _, e := range g.GetInEdges(targetMethod.ID) {
		if e.Kind == graph.EdgeCalls && e.From != targetMethod.ID {
			receiverOrigin = e.Origin
		}
	}
	require.Equal(t, graph.OriginASTResolved, receiverOrigin, "receiver call should be ast_resolved")
	var inferredOrigin string
	for _, e := range g.GetInEdges(helper.ID) {
		if e.Kind == graph.EdgeCalls {
			inferredOrigin = e.Origin
		}
	}
	require.Equal(t, graph.OriginASTInferred, inferredOrigin, "module-path call should be ast_inferred")

	g.AddNode(&graph.Node{ID: "lsp.rs::LspTarget", Kind: graph.KindFunction, Name: "LspTarget", FilePath: "lsp.rs", Language: "rust"})
	g.AddNode(&graph.Node{ID: "lsp.rs::LspHelper", Kind: graph.KindFunction, Name: "LspHelper", FilePath: "lsp.rs", Language: "rust"})
	g.AddBatch(nil, []*graph.Edge{
		{From: "lsp.rs::LspTarget", To: targetMethod.ID, Kind: graph.EdgeCalls, FilePath: "lsp.rs", Line: 3, Origin: graph.OriginLSPResolved, Confidence: 1},
		{From: "lsp.rs::LspHelper", To: helper.ID, Kind: graph.EdgeCalls, FilePath: "lsp.rs", Line: 7, Origin: graph.OriginLSPResolved, Confidence: 1},
	})
	srv := adaptiveServer(t, g)

	targetResp := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": targetMethod.ID}))
	targetEdges := edgeRowsOf(t, targetResp)
	require.Len(t, targetEdges, 2, "LSP + resolved receiver stay together")
	origins := map[string]bool{}
	for _, e := range targetEdges {
		origins[e["origin"].(string)] = true
	}
	assert.True(t, origins[graph.OriginLSPResolved])
	assert.True(t, origins[graph.OriginASTResolved], "the resolved receiver must survive the default answer")
	assert.Nil(t, targetResp["heuristic_suppressed"])

	helperResp := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": helper.ID}))
	helperEdges := edgeRowsOf(t, helperResp)
	require.Len(t, helperEdges, 2, "inferred module-path evidence survives beside LSP evidence")
	assert.Equal(t, "lsp.rs::LspHelper", helperEdges[0]["from"])
	assert.Equal(t, graph.OriginLSPResolved, helperEdges[0]["origin"])
	assert.Equal(t, graph.OriginASTInferred, helperEdges[1]["origin"])
	assert.Nil(t, helperEdges[1]["origin_unstamped"], "backfilled inferred evidence is not indeterminate")
	assert.Nil(t, helperResp["heuristic_suppressed"])
	assert.Nil(t, helperResp["text_matched_suppressed"])
	_, hasCaveat := helperResp["caveat"]
	assert.False(t, hasCaveat, "inferred-only evidence is not bare-name weakness")
}

// A real cross-directory Go exact-receiver field binding resolves as
// ast_inferred at confidence 0.85 and must survive beside an LSP caller in
// the default find_usages answer.
func TestFindUsages_GoCrossDirectoryFieldBindingSurvivesBesideLSP(t *testing.T) {
	g := graph.New()
	field := &graph.Node{
		ID: "other/defs.go::Config.Lane", Kind: graph.KindField, Name: "Lane",
		FilePath: "other/defs.go", Language: "go", Meta: map[string]any{"receiver": "Config"},
	}
	caller := &graph.Node{
		ID: "app/main.go::run", Kind: graph.KindFunction, Name: "run",
		FilePath: "app/main.go", Language: "go",
	}
	lspCaller := &graph.Node{
		ID: "lsp/use.go::LspUse", Kind: graph.KindFunction, Name: "LspUse",
		FilePath: "lsp/use.go", Language: "go",
	}
	g.AddBatch([]*graph.Node{field, caller, lspCaller}, []*graph.Edge{
		{
			From: caller.ID, To: "unresolved::*.Lane", Kind: graph.EdgeReads,
			FilePath: "app/main.go", Line: 4, Meta: map[string]any{"receiver_type": "Config"},
		},
	})
	resolver.New(g).ResolveAll()
	var fieldEdge *graph.Edge
	for _, e := range g.GetOutEdges(caller.ID) {
		if e.Kind == graph.EdgeReads {
			fieldEdge = e
		}
	}
	require.NotNil(t, fieldEdge)
	require.Equal(t, field.ID, fieldEdge.To, "exact receiver type must bind the cross-directory field")
	require.Equal(t, 0.85, fieldEdge.Confidence)
	require.Empty(t, fieldEdge.Origin, "the resolver leaves origin unstamped and relies on confidence backfill")
	g.AddEdge(&graph.Edge{
		From: lspCaller.ID, To: field.ID, Kind: graph.EdgeReads,
		FilePath: lspCaller.FilePath, Line: 2, Origin: graph.OriginLSPResolved, Confidence: 1,
	})

	resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{"id": field.ID}))
	edges := edgeRowsOf(t, resp)
	require.Len(t, edges, 2)
	assert.Equal(t, []string{lspCaller.ID, caller.ID}, edgeFromOrder(edges))
	assert.Equal(t, graph.OriginLSPResolved, edges[0]["origin"])
	assert.Equal(t, graph.OriginASTInferred, edges[1]["origin"])
	assert.Nil(t, edges[1]["origin_unstamped"])
	assert.Nil(t, resp["heuristic_suppressed"])
}

// A real Go exact-selector resolution survives SQLite persistence and a
// reload, and the query layer reports it as confirmed without suppression.
func TestFindUsages_GoModulePreciseResolvedSurvivesPersistedReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	const (
		callerID = "app/main.go::Caller"
		targetID = "app/pkg/util.go::Use"
		methodID = "app/pkg/impl.go::T.Use"
	)
	caller := &graph.Node{ID: callerID, Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
	target := &graph.Node{ID: targetID, Kind: graph.KindFunction, Name: "Use", FilePath: "app/pkg/util.go", RepoPrefix: "app", Language: "go"}
	method := &graph.Node{ID: methodID, Kind: graph.KindMethod, Name: "Use", FilePath: "app/pkg/impl.go", RepoPrefix: "app", Language: "go"}
	require.NoError(t, store.AddBatchChecked([]*graph.Node{caller, target, method}, []*graph.Edge{
		{From: callerID, To: "unresolved::extern::example.org/app/pkg::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
	}))
	r := resolver.New(store)
	r.SetGoModules(map[string]string{"app": "example.org/app"})
	r.ResolveAll()
	require.NoError(t, store.Close())

	reopened, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	// Re-running resolution after reload must keep the proven binding.
	r2 := resolver.New(reopened)
	r2.SetGoModules(map[string]string{"app": "example.org/app"})
	r2.ResolveAll()

	direct := query.NewEngine(reopened).FindUsagesScoped(targetID, query.QueryOptions{})
	require.Len(t, direct.Edges, 1)
	assert.Equal(t, callerID, direct.Edges[0].From)
	assert.Equal(t, graph.OriginASTResolved, direct.Edges[0].Origin, "guessed method must not become confirmed")
	assert.NotEqual(t, methodID, direct.Edges[0].To)

	resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, reopened), "find_usages", map[string]any{"id": targetID}))
	edges := edgeRowsOf(t, resp)
	require.Len(t, edges, 1)
	assert.Equal(t, callerID, edges[0]["from"])
	assert.Equal(t, graph.OriginASTResolved, edges[0]["origin"])
	assert.Nil(t, resp["heuristic_suppressed"])
}
