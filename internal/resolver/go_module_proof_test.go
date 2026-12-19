package resolver

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func openSQLiteForProofTest(path string) (*store_sqlite.Store, error) {
	return store_sqlite.Open(path)
}

func firstStoredCall(t *testing.T, g graph.Store, from string) *graph.Edge {
	t.Helper()
	var found *graph.Edge
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			require.Nilf(t, found, "expected one call edge from %s", from)
			found = e
		}
	}
	require.NotNilf(t, found, "no call edge from %s", from)
	return found
}

// An unambiguous exact own-module package selector to a package-level
// function is the one Go module path that earns ast_resolved. A competing
// receiver method with the same name in the same package must not steal it.
func TestGoModulePreciseSelectorEarnsASTResolved(t *testing.T) {
	g := graph.New()
	caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
	target := &graph.Node{ID: "app/pkg/util.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/pkg/util.go", RepoPrefix: "app", Language: "go"}
	method := &graph.Node{ID: "app/pkg/impl.go::T.Use", Kind: graph.KindMethod, Name: "Use", FilePath: "app/pkg/impl.go", RepoPrefix: "app", Language: "go"}
	g.AddBatch([]*graph.Node{caller, target, method}, []*graph.Edge{
		{From: caller.ID, To: "unresolved::extern::example.org/app/pkg::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
	})
	r := New(g)
	r.SetGoModules(map[string]string{"app": "example.org/app"})
	r.ResolveAll()
	got := firstStoredCall(t, g, caller.ID)
	assert.Equal(t, target.ID, got.To, "the package-level function wins over the competing method")
	assert.Equal(t, graph.OriginASTResolved, got.Origin)
	assert.Equal(t, 0.9, got.Confidence)
}

// A selector whose only same-package name is a receiver method must never be
// promoted to confirmed evidence; a duplicate package-level declaration is
// ambiguous and likewise stays below ast_resolved.
func TestGoModuleAmbiguousSelectorsNeverConfirm(t *testing.T) {
	t.Run("method_only", func(t *testing.T) {
		g := graph.New()
		caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
		method := &graph.Node{ID: "app/pkg/impl.go::T.Use", Kind: graph.KindMethod, Name: "Use", FilePath: "app/pkg/impl.go", RepoPrefix: "app", Language: "go"}
		g.AddBatch([]*graph.Node{caller, method}, []*graph.Edge{
			{From: caller.ID, To: "unresolved::extern::example.org/app/pkg::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
		})
		r := New(g)
		r.SetGoModules(map[string]string{"app": "example.org/app"})
		r.ResolveAll()
		got := firstStoredCall(t, g, caller.ID)
		assert.NotEqual(t, graph.OriginASTResolved, got.EffectiveOrigin(),
			"a package selector cannot prove a receiver method: %+v", got)
	})
	t.Run("duplicate_package_decls", func(t *testing.T) {
		g := graph.New()
		caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
		one := &graph.Node{ID: "app/pkg/a.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/pkg/a.go", RepoPrefix: "app", Language: "go"}
		two := &graph.Node{ID: "app/pkg/b.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/pkg/b.go", RepoPrefix: "app", Language: "go"}
		g.AddBatch([]*graph.Node{caller, one, two}, []*graph.Edge{
			{From: caller.ID, To: "unresolved::extern::example.org/app/pkg::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
		})
		r := New(g)
		r.SetGoModules(map[string]string{"app": "example.org/app"})
		r.ResolveAll()
		got := firstStoredCall(t, g, caller.ID)
		assert.Contains(t, []string{one.ID, two.ID}, got.To, "a deterministic candidate may still bind")
		assert.NotEqual(t, graph.OriginASTResolved, got.EffectiveOrigin(),
			"duplicate declarations are ambiguous and must not be confirmed")
	})
}

// Suffix and replacement-directory matches bind for backward compatibility
// but carry only their earned weak tier.
func TestGoModuleFallbackAndReplacementStayWeak(t *testing.T) {
	t.Run("suffix", func(t *testing.T) {
		g := graph.New()
		caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
		target := &graph.Node{ID: "app/vendor/example.org/lib/lib.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/vendor/example.org/lib/lib.go", RepoPrefix: "app", Language: "go"}
		g.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{
			{From: caller.ID, To: "unresolved::extern::example.org/lib::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
		})
		r := New(g)
		r.SetGoModules(map[string]string{"app": "example.org/app"})
		r.ResolveAll()
		got := firstStoredCall(t, g, caller.ID)
		assert.Equal(t, target.ID, got.To, "legacy directory fallback still binds")
		assert.Equal(t, graph.OriginTextMatched, got.EffectiveOrigin(),
			"a suffix directory hint is not package identity proof")
	})
	t.Run("replacement", func(t *testing.T) {
		g := graph.New()
		caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
		target := &graph.Node{ID: "app/third_party/lib/lib.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/third_party/lib/lib.go", RepoPrefix: "app", Language: "go"}
		g.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{
			{From: caller.ID, To: "unresolved::extern::example.org/lib::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
		})
		r := New(g)
		r.SetGoModules(map[string]string{"app": "example.org/app"})
		r.SetGoModuleReplacementLookup(func() map[string][]GoModuleReplacement {
			return map[string][]GoModuleReplacement{"app": {{Module: "example.org/lib", Directory: "app/third_party/lib"}}}
		})
		r.ResolveAll()
		got := firstStoredCall(t, g, caller.ID)
		assert.Equal(t, target.ID, got.To)
		assert.Equal(t, graph.OriginTextMatched, got.EffectiveOrigin(),
			"a replacement directory is configured evidence, not an exact own-module selector")
	})
}

func TestBindGoModuleEdge_RestubAndLiveProvenance(t *testing.T) {
	targetA := &graph.Node{ID: "app/pkg/a.go::Use", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/pkg/a.go", Language: "go"}
	targetB := &graph.Node{ID: "app/pkg/b.go::Use", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/pkg/b.go", Language: "go"}

	t.Run("stashed LSP restored on same target", func(t *testing.T) {
		e := &graph.Edge{From: "app/main.go::C", To: targetA.ID, Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved, Confidence: 1}
		graph.StashRestubProvenance(e)
		e.To = "unresolved::Use"
		bindGoModuleEdge(e, targetA, true, "app", "example.org/app", nil)
		assert.Equal(t, targetA.ID, e.To)
		assert.Equal(t, graph.OriginLSPResolved, e.Origin, "stronger LSP evidence must survive an idempotent rebind")
		assert.Equal(t, 1.0, e.Confidence)
		assert.False(t, graph.HasRestubProvenance(e))
	})
	t.Run("stashed LSP not transferred to new target", func(t *testing.T) {
		e := &graph.Edge{From: "app/main.go::C", To: targetA.ID, Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved, Confidence: 1}
		graph.StashRestubProvenance(e)
		e.To = "unresolved::Use"
		bindGoModuleEdge(e, targetB, true, "app", "example.org/app", nil)
		assert.Equal(t, targetB.ID, e.To)
		assert.Equal(t, graph.OriginASTResolved, e.Origin, "a changed target earns only the fresh proof")
		assert.Equal(t, 0.9, e.Confidence)
		assert.NotEqual(t, graph.OriginLSPResolved, e.Origin)
		assert.False(t, graph.HasRestubProvenance(e))
	})
	t.Run("stashed weak evidence yields to fresh proof", func(t *testing.T) {
		e := &graph.Edge{From: "app/main.go::C", To: targetA.ID, Kind: graph.EdgeCalls}
		graph.StashRestubProvenance(e)
		e.To = "unresolved::Use"
		bindGoModuleEdge(e, targetA, true, "app", "example.org/app", nil)
		assert.Equal(t, graph.OriginASTResolved, e.Origin, "fresh package proof is stronger than stashed text evidence")
	})
	t.Run("live LSP preserved same target", func(t *testing.T) {
		e := &graph.Edge{From: "app/main.go::C", To: targetA.ID, Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved, Confidence: 1}
		bindGoModuleEdge(e, targetA, true, "app", "example.org/app", nil)
		assert.Equal(t, graph.OriginLSPResolved, e.Origin, "re-resolution must not erase stronger live LSP evidence")
	})
	t.Run("live LSP not transferred on changed target", func(t *testing.T) {
		e := &graph.Edge{From: "app/main.go::C", To: targetA.ID, Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved, Confidence: 1}
		bindGoModuleEdge(e, targetB, true, "app", "example.org/app", nil)
		assert.Equal(t, graph.OriginASTResolved, e.Origin, "stale LSP evidence cannot ride a changed target")
	})
}

// Reloading a persisted SQLite graph keeps the ast_resolved origin produced
// by a real resolver pass.
func TestGoModulePreciseSelectorPersistsAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	store, err := openSQLiteForProofTest(path)
	require.NoError(t, err)
	caller := &graph.Node{ID: "app/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "app/main.go", RepoPrefix: "app", Language: "go"}
	target := &graph.Node{ID: "app/pkg/util.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/pkg/util.go", RepoPrefix: "app", Language: "go"}
	store.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{
		{From: caller.ID, To: "unresolved::extern::example.org/app/pkg::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4},
	})
	r := New(store)
	r.SetGoModules(map[string]string{"app": "example.org/app"})
	r.ResolveAll()
	got := firstStoredCall(t, store, caller.ID)
	require.Equal(t, target.ID, got.To)
	require.Equal(t, graph.OriginASTResolved, got.Origin)
	require.NoError(t, store.Close())

	reopened, err := openSQLiteForProofTest(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	got = firstStoredCall(t, reopened, caller.ID)
	assert.Equal(t, target.ID, got.To)
	assert.Equal(t, graph.OriginASTResolved, got.Origin)
	assert.Equal(t, 0.9, got.Confidence)
	// Re-running resolution after reload must preserve the proven binding.
	r2 := New(reopened)
	r2.SetGoModules(map[string]string{"app": "example.org/app"})
	r2.ResolveAll()
	got = firstStoredCall(t, reopened, caller.ID)
	assert.Equal(t, target.ID, got.To)
	assert.Equal(t, graph.OriginASTResolved, got.Origin)
}
