//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

func goProducerGraph(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	return producerGraph(t, languages.NewGoExtractor(), files)
}

func producerGraph(t *testing.T, ext parser.Extractor, files map[string]string) graph.Store {
	t.Helper()
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	g := graph.New()
	for _, path := range paths {
		res, err := ext.Extract(path, []byte(files[path]))
		require.NoError(t, err, "extract %s", path)
		g.AddBatch(res.Nodes, res.Edges)
		if res.Tree != nil {
			res.Tree.Release()
		}
	}
	resolver.New(g).ResolveAll()
	return g
}

func goValueProducerFiles(prodSource string) map[string]string {
	return map[string]string{
		"cmd/clean.go": prodSource,
		"cmd/clean_test.go": `package cmd

func TestClean() {
	runClean()
}
`,
	}
}

func assertGoValueUsageRows(t *testing.T, step string, resp map[string]any, testCallerID string) {
	t.Helper()
	edges := edgeRowsOf(t, resp)
	require.Len(t, edges, 2, step)
	foundProd, foundTest := false, false
	for _, e := range edges {
		if e["from"] == testCallerID {
			foundTest = true
			assert.Equal(t, graph.OriginASTResolved, e["origin"], "%s: direct call", step)
			continue
		}
		foundProd = true
		assert.EqualValues(t, true, e["origin_unstamped"], "%s: production registration", step)
		assert.Equal(t, graph.OriginTextMatched, e["origin"], "%s: production wire origin", step)
		assert.Equal(t, "heuristic", e["tier"], "%s: production tier", step)
	}
	assert.True(t, foundProd, "%s: production registration must stay visible", step)
	assert.True(t, foundTest, "%s: confirmed test call must stay visible", step)
	for _, key := range []string{"heuristic_suppressed", "text_matched_suppressed"} {
		if got, ok := resp[key]; ok {
			assert.Zero(t, got, "%s: %s must not hide the registration", step, key)
		}
	}
}

func TestFindUsages_GoUniqueFunctionValuesStayIndeterminate(t *testing.T) {
	cases := []struct {
		name string
		prod string
	}{
		{
			name: "struct_field_value",
			prod: `package cmd

type Command struct {
	RunE func()
}

func runClean() {}

var cleanCmd = Command{
	RunE: runClean,
}
`,
		},
		{
			name: "argument_value",
			prod: `package cmd

func runClean() {}

func register(fn func()) {}

func registerClean() {
	register(runClean)
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := goProducerGraph(t, goValueProducerFiles(tc.prod))
			target := findNodeByNameKind(g, "runClean", graph.KindFunction)
			require.NotNil(t, target)
			testCaller := findNodeByNameKind(g, "TestClean", graph.KindFunction)
			require.NotNil(t, testCaller)
			srv := adaptiveServer(t, g)

			def := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
				"id": target.ID, "limit": 0, "max_bytes": 0,
			}))
			assertGoValueUsageRows(t, "find_usages default", def, testCaller.ID)

			callers := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{
				"id": target.ID, "limit": 0, "max_bytes": 0,
			}))
			assertGoValueUsageRows(t, "get_callers default", callers, testCaller.ID)

			excluded := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
				"id": target.ID, "exclude_tests": true, "limit": 0, "max_bytes": 0,
			}))
			excludedEdges := edgeRowsOf(t, excluded)
			require.Len(t, excludedEdges, 1)
			assert.NotEqual(t, testCaller.ID, excludedEdges[0]["from"])
			assert.EqualValues(t, true, excludedEdges[0]["origin_unstamped"])
			assert.Equal(t, graph.OriginTextMatched, excludedEdges[0]["origin"])

			confirmed := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
				"id": target.ID, "min_tier": graph.OriginASTResolved, "limit": 0, "max_bytes": 0,
			}))
			confirmedEdges := edgeRowsOf(t, confirmed)
			require.Len(t, confirmedEdges, 1)
			assert.Equal(t, testCaller.ID, confirmedEdges[0]["from"])
			assert.Equal(t, graph.OriginASTResolved, confirmedEdges[0]["origin"])
		})
	}
}

// A restubbed incoming function-value edge must re-resolve to the same
// unstamped provenance as a fresh extraction, even though
// graph.RestoreRestubProvenance preserves some previously stamped
// provenance on equal-rank rebinds.
func TestFindUsages_GoFunctionValueIncrementalRebindMatchesFresh(t *testing.T) {
	prodSources := []struct {
		name string
		src  string
	}{
		{
			name: "struct_field_value",
			src: `package cmd

type Command struct {
	RunE func()
}

func runClean() {}

var cleanCmd = Command{
	RunE: runClean,
}
`,
		},
		{
			name: "argument_value",
			src: `package cmd

func runClean() {}

func register(fn func()) {}

func registerClean() {
	register(runClean)
}
`,
		},
	}
	for _, tc := range prodSources {
		t.Run(tc.name, func(t *testing.T) {
			files := goValueProducerFiles(tc.src)
			fresh := goProducerGraph(t, files)
			freshTarget := findNodeByNameKind(fresh, "runClean", graph.KindFunction)
			require.NotNil(t, freshTarget)

			inc := goProducerGraph(t, files)
			incTarget := findNodeByNameKind(inc, "runClean", graph.KindFunction)
			require.NotNil(t, incTarget)
			testCaller := findNodeByNameKind(inc, "TestClean", graph.KindFunction)
			require.NotNil(t, testCaller)

			var prod *graph.Edge
			for _, e := range inc.GetInEdges(incTarget.ID) {
				if e != nil && e.Kind == graph.EdgeReferences && e.From != testCaller.ID {
					prod = e
					break
				}
			}
			require.NotNil(t, prod)
			prevTo := prod.To
			require.Equal(t, incTarget.ID, prevTo)
			require.Empty(t, prod.Origin)
			prodFrom := prod.From
			graph.StashRestubProvenance(prod)
			prod.To = "unresolved::runClean"
			inc.ReindexEdges([]graph.EdgeReindex{{Edge: prod, OldTo: prevTo}})

			resolver.New(inc).ResolveIncomingForFile("cmd/clean.go")
			var rebound *graph.Edge
			for _, e := range inc.GetInEdges(incTarget.ID) {
				if e != nil && e.From == prodFrom && e.Kind == graph.EdgeReferences {
					rebound = e
					break
				}
			}
			require.NotNil(t, rebound, "incremental incoming resolution must rebind the value")
			assert.Equal(t, incTarget.ID, rebound.To)
			assert.Equal(t, graph.EdgeReferences, rebound.Kind)
			assert.Empty(t, rebound.Origin, "incremental rebind must not restore stale provenance")
			assert.Zero(t, rebound.Confidence)
			assert.False(t, graph.HasRestubProvenance(rebound))

			freshSrv := adaptiveServer(t, fresh)
			incSrv := adaptiveServer(t, inc)
			freshResp := decodeJSONResult(t, callTool(t, freshSrv, "find_usages", map[string]any{
				"id": freshTarget.ID, "limit": 0, "max_bytes": 0,
			}))
			incResp := decodeJSONResult(t, callTool(t, incSrv, "find_usages", map[string]any{
				"id": incTarget.ID, "limit": 0, "max_bytes": 0,
			}))
			for _, resp := range []map[string]any{freshResp, incResp} {
				assertGoValueUsageRows(t, "incremental parity", resp, testCaller.ID)
			}
		})
	}
}

// A file or folder often has several functions with one name: a C declaration
// and its definition, overloads, versions for different builds, or a function
// and a method. A caller whose link leaves
// open which one is meant must stay in the default answers beside a confirmed
// one, whichever of the functions it was linked to.
func TestFindUsages_RepeatedNameStaysVisible(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ext            parser.Extractor
		files          map[string]string
		callee, caller string
	}{
		{"C, declared in the header and defined beside it", languages.NewCExtractor(), map[string]string{
			"src/text.h": `void release(char *s);
`,
			"src/text.c": `#include "text.h"

void release(char *s) { free(s); }
`,
			"src/use.c": `#include "text.h"

void run(char *s) { release(s); }
`,
		}, "release", "src/use.c::run"},
		{"C++, twice in one header", languages.NewCppExtractor(), map[string]string{
			"lib/base.h": `#ifdef USE_FAST
inline bool fast() { return true; }
#else
inline bool fast() { return false; }
#endif
`,
			"lib/format.cc": `#include "base.h"

int width() { return fast() ? 1 : 2; }
`,
		}, "fast", "lib/format.cc::width"},
		{"Python, a function and a method in the caller's file", languages.NewPythonExtractor(), map[string]string{
			"app/text.py": `class Text:
    def clean(self):
        return self


def clean(text):
    return text.strip()


def run(text):
    return clean(text)
`,
		}, "clean", "app/text.py::run"},
		{"JavaScript, a function and a method in the caller's file", languages.NewJavaScriptExtractor(), map[string]string{
			"app/text.js": `class Text {
  clean() { return this }
}

function clean(text) { return text.trim() }

function run(text) { return clean(text) }
`,
		}, "clean", "app/text.js::run"},
		{"Rust, once per build in the caller's file", languages.NewRustExtractor(), map[string]string{
			"src/search.rs": `#[cfg(unix)]
fn find(text: &str) -> usize { 1 }

#[cfg(not(unix))]
fn find(text: &str) -> usize { 2 }

fn run(text: &str) -> usize { find(text) }
`,
			"src/other.rs": "fn find(text: &str) -> usize { 3 }\n",
		}, "find", "src/search.rs::run"},
		{"JavaScript, in two other files", languages.NewJavaScriptExtractor(), map[string]string{
			"app/text.js":   "function clean(text) { return text.trim() }\n",
			"app/number.js": "function clean(number) { return number }\n",
			"app/use.js":    "function run(text) { return clean(text) }\n",
		}, "clean", "app/use.js::run"},
		{"Python, in two other files", languages.NewPythonExtractor(), map[string]string{
			"app/text.py":   "def clean(text):\n    return text.strip()\n",
			"app/number.py": "def clean(number):\n    return number\n",
			"app/use.py":    "def run(text):\n    return clean(text)\n",
		}, "clean", "app/use.py::run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := producerGraph(t, tc.ext, tc.files)
			target := ""
			for _, e := range g.GetOutEdges(tc.caller) {
				if n := g.GetNode(e.To); n != nil && n.Name == tc.callee && e.Kind == graph.EdgeCalls {
					target = e.To
				}
			}
			require.NotEmpty(t, target, "the call must be linked to one of the functions")
			confirmed := addCallerNode(g, "other/main::main", "other/main", 3)
			g.AddBatch(nil, []*graph.Edge{{
				From: confirmed.ID, To: target, Kind: graph.EdgeCalls, FilePath: confirmed.FilePath, Line: 4,
				Origin: graph.OriginASTResolved, Confidence: 0.9,
			}})
			srv := adaptiveServer(t, g)
			for _, tool := range []string{"find_usages", "get_callers"} {
				resp := decodeJSONResult(t, callTool(t, srv, tool, map[string]any{
					"id": target, "limit": 0, "max_bytes": 0,
				}))
				rows := edgeRowsOf(t, resp)
				assert.Equal(t, []string{confirmed.ID, tc.caller}, edgeFromOrder(rows), tool)
				if len(rows) == 2 {
					assert.EqualValues(t, true, rows[1]["origin_unstamped"], "%s: the other caller is marked as open", tool)
				}
				for _, key := range []string{"heuristic_suppressed", "text_matched_suppressed"} {
					assert.Zero(t, resp[key], "%s: %s", tool, key)
				}
			}
		})
	}
}

// A Go package and its external tests can each declare a function of one
// name in one folder. The package clause tells them apart, so a call in
// package p binds to p's function, not to the one in p_test, and is confirmed.
// Both callers stay in the default answers.
func TestFindUsages_GoCallBindsItsOwnPackageBesideExternalTests(t *testing.T) {
	g := producerGraph(t, languages.NewGoExtractor(), map[string]string{
		"p/common_test.go": `package p

func withLogger(f func()) { f() }
`,
		"p/stacktrace_ext_test.go": `package p_test

func withLogger(f func()) { f() }
`,
		"p/clock_test.go": `package p

func TestClock() {
	withLogger(func() {})
}
`,
	})
	const caller, want = "p/clock_test.go::TestClock", "p/common_test.go::withLogger"
	var calls []*graph.Edge
	for _, e := range g.GetOutEdges(caller) {
		if n := g.GetNode(e.To); n != nil && n.Name == "withLogger" && e.Kind == graph.EdgeCalls {
			calls = append(calls, e)
		}
	}
	require.Len(t, calls, 1, "one call, one link")
	require.Equal(t, want, calls[0].To, "the call binds to the function of its own package")

	confirmed := addCallerNode(g, "other/main::main", "other/main", 3)
	g.AddBatch(nil, []*graph.Edge{{
		From: confirmed.ID, To: want, Kind: graph.EdgeCalls, FilePath: confirmed.FilePath, Line: 4,
		Origin: graph.OriginASTResolved, Confidence: 0.9,
	}})
	srv := adaptiveServer(t, g)
	for _, tool := range []string{"find_usages", "get_callers"} {
		resp := decodeJSONResult(t, callTool(t, srv, tool, map[string]any{
			"id": want, "limit": 0, "max_bytes": 0,
		}))
		rows := edgeRowsOf(t, resp)
		assert.ElementsMatch(t, []string{confirmed.ID, caller}, edgeFromOrder(rows), tool)
		for _, row := range rows {
			assert.Nil(t, row["origin_unstamped"], "%s: %v is confirmed, not open", tool, row["from"])
		}
		for _, key := range []string{"heuristic_suppressed", "text_matched_suppressed"} {
			assert.Zero(t, resp[key], "%s: %s", tool, key)
		}
	}
}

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
mod util;
fn receiver_caller(foo: &Foo) {
    foo.target();
}
fn module_caller() {
    crate::util::helper();
}
`,
		"util.rs": "pub fn helper() {}\n",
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
