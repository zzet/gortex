package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestExactImportCache_SetGraphFlushesImportEvidence(t *testing.T) {
	g1 := buildGraphFromSources(t, map[string]string{
		"lib/dep.ts":  "export function helper() {}\n",
		"app/page.ts": "import { helper } from '../lib/dep'\nexport function run() { helper() }\n",
	})
	g2 := buildGraphFromSources(t, map[string]string{
		"lib/other.ts": "export function helper() {}\n",
		"app/page.ts":  "import { helper } from '../lib/other'\nexport function run() { helper() }\n",
	})

	callEdge := func(g graph.Store) *graph.Edge {
		for _, e := range g.GetOutEdges("app/page.ts::run") {
			if e.Kind == graph.EdgeCalls {
				return e
			}
		}
		t.Fatal("missing call edge in app/page.ts::run")
		return nil
	}

	r := New(g1)
	e1 := callEdge(g1)
	var stats ResolveStats
	require.True(t, r.tryResolveExplicitImport(e1, "helper", &stats))
	require.Equal(t, "lib/dep.ts::helper", e1.To)

	r.SetGraph(g2)
	require.Nil(t, r.importsByCaller)
	require.Nil(t, r.importOutByFile)
	require.Nil(t, r.requireNodeByID)
	e2 := callEdge(g2)
	require.True(t, r.tryResolveExplicitImport(e2, "helper", &stats))
	require.Equal(t, "lib/other.ts::helper", e2.To)
}

func TestExactImportCache_BareSpecifierTransitionNotFrozen(t *testing.T) {
	t.Run("direct bare import transitions mid-pass", func(t *testing.T) {
		g := buildGraphFromSources(t, map[string]string{
			"pkg/index.ts": "export function greet() {}\n",
			"app/page.ts":  "import { greet } from 'acme'\nexport function run() { greet() }\n",
		})
		var impEdge *graph.Edge
		for _, e := range g.GetOutEdges("app/page.ts") {
			if e.Kind == graph.EdgeImports {
				impEdge = e
				break
			}
		}
		require.NotNil(t, impEdge)
		var callEdge *graph.Edge
		for _, e := range g.GetOutEdges("app/page.ts::run") {
			if e.Kind == graph.EdgeCalls {
				callEdge = e
				break
			}
		}
		require.NotNil(t, callEdge)

		r := New(g)
		var stats ResolveStats
		// First call while bare import is still unresolved parks without freezing.
		require.True(t, r.tryResolveExplicitImport(callEdge, "greet", &stats))
		require.Equal(t, graph.JSPendingImport, callEdge.Meta[graph.JSPendingBindingMeta])
		require.NotContains(t, callEdge.Meta, graph.JSBindingModuleMeta)

		// Simulate mid-pass resolveImport binding the bare import to pkg/index.ts.
		impEdge.To = "pkg/index.ts"
		secondCall := *callEdge
		secondCall.Meta = nil
		require.True(t, r.tryResolveExplicitImport(&secondCall, "greet", &stats))
		require.Equal(t, "pkg/index.ts::greet", secondCall.To)
		require.Equal(t, "import_binding", secondCall.Meta["resolution"])
		require.Equal(t, "pkg/index", secondCall.Meta[graph.JSBindingModuleMeta])
	})

	t.Run("bare import with mid-pass JSImportSourceMeta stamp", func(t *testing.T) {
		g := buildGraphFromSources(t, map[string]string{
			"src/util.ts": "export function ping() {}\n",
			"app/page.ts": "import { ping } from 'legacy-bare'\nexport function run() { ping() }\n",
		})
		var impEdge *graph.Edge
		for _, e := range g.GetOutEdges("app/page.ts") {
			if e.Kind == graph.EdgeImports {
				impEdge = e
				break
			}
		}
		require.NotNil(t, impEdge)
		delete(impEdge.Meta, graph.JSImportSourceMeta)
		var callEdge *graph.Edge
		for _, e := range g.GetOutEdges("app/page.ts::run") {
			if e.Kind == graph.EdgeCalls {
				callEdge = e
				break
			}
		}
		require.NotNil(t, callEdge)

		r := New(g)
		var stats ResolveStats
		require.True(t, r.tryResolveExplicitImport(callEdge, "ping", &stats))
		require.Equal(t, graph.JSPendingImport, callEdge.Meta[graph.JSPendingBindingMeta])

		// Simulate mid-pass resolveImport stamping JSImportSourceMeta to a relative path.
		impEdge.Meta[graph.JSImportSourceMeta] = "../src/util"
		secondCall := *callEdge
		secondCall.Meta = nil
		require.True(t, r.tryResolveExplicitImport(&secondCall, "ping", &stats))
		require.Equal(t, "src/util.ts::ping", secondCall.To)
		require.Equal(t, "src/util", secondCall.Meta[graph.JSBindingModuleMeta])
	})

	t.Run("barrel re-export over bare specifier is not frozen", func(t *testing.T) {
		g := buildGraphFromSources(t, map[string]string{
			"pkg/index.ts":  "export function work() {}\n",
			"lib/barrel.ts": "export { work } from 'acme'\n",
			"app/page.ts":   "import { work } from '../lib/barrel'\nexport function run() { work() }\n",
		})
		var reExportEdges []*graph.Edge
		for _, from := range []string{"lib/barrel.ts", "lib/barrel.ts::work"} {
			for _, e := range g.GetOutEdges(from) {
				if e.Kind == graph.EdgeReExports {
					reExportEdges = append(reExportEdges, e)
				}
			}
		}
		require.NotEmpty(t, reExportEdges)
		var callEdge *graph.Edge
		for _, e := range g.GetOutEdges("app/page.ts::run") {
			if e.Kind == graph.EdgeCalls {
				callEdge = e
				break
			}
		}
		require.NotNil(t, callEdge)

		r := New(g)
		var stats ResolveStats
		// First call traverses relative import -> bare EdgeReExports (unresolved) -> must NOT cache nil.
		require.True(t, r.tryResolveExplicitImport(callEdge, "work", &stats))
		require.Equal(t, graph.JSPendingImport, callEdge.Meta[graph.JSPendingBindingMeta])
		require.False(t, r.callerEvidence("app/page.ts").bindings["work"].cached)

		// Simulate mid-pass resolveImport resolving the bare re-export edge(s).
		for _, re := range reExportEdges {
			re.To = "pkg/index.ts"
		}
		secondCall := *callEdge
		secondCall.Meta = nil
		require.True(t, r.tryResolveExplicitImport(&secondCall, "work", &stats))
		require.Equal(t, "pkg/index.ts::work", secondCall.To)
		require.Equal(t, "import_binding", secondCall.Meta["resolution"])
	})
}

func TestExactImportCache_RenamedDefaultCJSBarrelConsumerMode(t *testing.T) {
	// Barrel has .cts (compiled) vs .mts (native) forwarding a renamed default
	// from an __esModule CJS module where native vs compiled defaults disagree.
	cjsSrc := "function nativeFn() {}\nfunction compiledFn() {}\nmodule.exports = nativeFn\nmodule.exports.__esModule = true\nmodule.exports.default = compiledFn\n"
	g := buildGraphFromSources(t, map[string]string{
		"lib/mod.cjs":        cjsSrc,
		"lib/barrel_cts.cts": "export { default as run } from './mod.cjs'\n",
		"lib/barrel_mts.mts": "export { default as run } from './mod.cjs'\n",
		"lib/barrel_ts.ts":   "export { default as run } from './mod.cjs'\n",
		"app/a.ts":           "import { run } from '../lib/barrel_cts.cts'\nexport function goA() { run() }\n",
		"app/b.ts":           "import { run } from '../lib/barrel_mts.mts'\nexport function goB() { run() }\n",
		"app/c.ts":           "import { run } from '../lib/barrel_ts.ts'\nexport function goC() { run() }\n",
	})
	New(g).ResolveAll()

	callTarget := func(fnID string) string {
		for _, e := range g.GetOutEdges(fnID) {
			if e.Kind == graph.EdgeCalls {
				return e.To
			}
		}
		return ""
	}
	require.Equal(t, "lib/mod.cjs::compiledFn", callTarget("app/a.ts::goA"), ".cts barrel forwarding default must pick compiled .default")
	require.Equal(t, "lib/mod.cjs::nativeFn", callTarget("app/b.ts::goB"), ".mts barrel forwarding default must pick native module.exports")
	require.NotEqual(t, "lib/mod.cjs::compiledFn", callTarget("app/c.ts::goC"), ".ts barrel with conflicting __esModule default must stay unresolved")
	require.NotEqual(t, "lib/mod.cjs::nativeFn", callTarget("app/c.ts::goC"))
}
