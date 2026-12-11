package lsp

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestLSP_Provider_RecoversCppOverridesFromStoredTypeHierarchy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		origin        string
		source        string
		wantOverrides bool
	}{
		{name: "clangd hierarchy", origin: graph.OriginLSPResolved, source: "lsp-clangd", wantOverrides: true},
		{name: "inferred hierarchy", origin: graph.OriginASTInferred},
		{name: "different provider hierarchy", origin: graph.OriginLSPResolved, source: "lsp-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SweepEnv, "demand")
			fixture := newCppOverrideFixture(t)
			var base *graph.Node
			var derived []*graph.Node
			for _, node := range fixture.nodes {
				if node.Kind != graph.KindType {
					continue
				}
				node.Meta["semantic_type"] = "class " + node.Name
				node.Meta["semantic_source"] = "lsp-clangd"
				if node.Name == fixture.baseType.Name {
					base = node
				} else {
					derived = append(derived, node)
				}
			}
			require.NotNil(t, base)
			require.Len(t, derived, 10)
			hierarchy := make([]*graph.Edge, 0, len(derived))
			var typePairs []string
			for _, child := range derived {
				hierarchy = append(hierarchy, newLSPResolvedEdge(child.ID, base.ID, graph.EdgeExtends,
					child.FilePath, child.StartLine, tc.source, tc.origin))
				typePairs = append(typePairs, child.ID+" -> "+base.ID)
			}

			// Simulate data written by a provider that completed type hierarchy
			// before method override enrichment was available. No cold sweep is
			// run by this test, so every retained type stamp comes from SQLite.
			database := filepath.Join(t.TempDir(), "old.sqlite")
			old, err := store_sqlite.Open(database)
			require.NoError(t, err)
			old.AddBatch(fixture.nodes, hierarchy)
			require.NoError(t, old.Close())
			store, err := store_sqlite.Open(database)
			require.NoError(t, err)
			defer store.Close()
			require.ElementsMatch(t, typePairs, storedHierarchyEndpoints(store, graph.EdgeExtends))
			require.Empty(t, storedHierarchyEndpoints(store, graph.EdgeOverrides))
			for _, node := range fixture.nodes {
				stored := store.GetNode(node.ID)
				require.NotNil(t, stored)
				require.Equal(t, node.Kind == graph.KindType, nodeAlreadyStamped(stored), node.ID)
			}

			var implementationCalls atomic.Int64
			provider, cleanup := providerWithFakeServer(t, fixture.server(t, &implementationCalls, false), []string{"cpp"})
			defer cleanup()
			provider.command, provider.spec = "clangd", SpecByName("clangd")
			provider.caps.CallHierarchyProvider = nil
			provider.caps.ImplementationProvider = true

			result, err := provider.EnrichRepoContext(t.Context(), store, cppOverrideRepo, fixture.root, nil)
			require.NoError(t, err)
			require.False(t, result.Partial)
			assert.Zero(t, provider.reqStats.prepareTypeHierarchy.Load(), "stamped type nodes must retain the warm fast path")
			assert.ElementsMatch(t, typePairs, storedHierarchyEndpoints(store, graph.EdgeExtends))
			if !tc.wantOverrides {
				assert.Zero(t, implementationCalls.Load(), "untrusted stored type edges do not nominate native method work")
				assert.Empty(t, storedHierarchyEndpoints(store, graph.EdgeOverrides))
				return
			}
			assert.EqualValues(t, 1, implementationCalls.Load(), "persisted clangd type edges should nominate the exact base method once")
			assert.ElementsMatch(t, fixture.wantEdges, storedHierarchyEndpoints(store, graph.EdgeOverrides))
			assertCppOverrideAdjacency(t, store, fixture)
		})
	}
}
