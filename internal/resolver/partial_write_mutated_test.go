package resolver

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// When flushing deferred placeholder repoints commits earlier batches before a
// later batch is refused, CrossRepoStats must report both Mutated and
// WriteRefused so callers invalidate reachability caches for the committed
// writes.
func TestDeferredRepointPartialBatchRefusalMarksMutatedAndRefused(t *testing.T) {
	base := graph.New()
	store := &refusingMemoryStore{Graph: base}

	const (
		file  = "consumer/main.go"
		total = placeholderSourceReindexBatchSize + 4
	)
	base.AddNode(&graph.Node{
		ID:         file + "::Sink",
		Kind:       graph.KindFunction,
		Name:       "Sink",
		FilePath:   file,
		RepoPrefix: "consumer",
	})
	repoints := make([]graph.PlaceholderRepoint, 0, total)
	for i := range total {
		oldFrom := fmt.Sprintf("unresolved::sym%d", i)
		newFrom := fmt.Sprintf("provider/lib.go::Sym%d", i)
		base.AddNode(&graph.Node{
			ID:         newFrom,
			Kind:       graph.KindFunction,
			Name:       fmt.Sprintf("Sym%d", i),
			FilePath:   "provider/lib.go",
			RepoPrefix: "provider",
		})
		base.AddEdge(&graph.Edge{
			From:     oldFrom,
			To:       file + "::Sink",
			Kind:     graph.EdgeValueFlow,
			FilePath: file,
			Line:     i + 1,
		})
		repoints = append(repoints, graph.PlaceholderRepoint{
			OldFrom:    oldFrom,
			FilePath:   file,
			Line:       i + 1,
			NewFrom:    newFrom,
			RepoPrefix: "consumer",
		})
	}

	cr := NewCrossRepo(store)
	cr.placeholderSrcIdx.retainRepoints(repoints)

	// Accept the first repoint batch (256 rows) and refuse the second batch (4 rows).
	store.refuseFunc = func(call int, batch []graph.EdgeReindex) bool {
		return call == 2
	}

	stats := cr.ResolveMutationFrontiers([]string{file}, []string{file}, []string{file})
	require.NotNil(t, stats)
	assert.True(t, stats.WriteRefused, "refusal on second batch must be reported")
	assert.True(t, stats.Mutated(), "committed first repoint batch must still mark stats mutated")
	assert.Equal(t, 1, store.refused)
	assert.Len(t, cr.placeholderSrcIdx.deferred, 4, "only the refused tail batch should remain queued for retry")

	// First batch's edge was committed; second batch's edge stayed on its placeholder.
	var movedFirst, unmovedSecond bool
	for _, e := range base.GetInEdges(file + "::Sink") {
		if e.From == "provider/lib.go::Sym0" && e.Kind == graph.EdgeValueFlow {
			movedFirst = true
		}
		if e.From == fmt.Sprintf("unresolved::sym%d", placeholderSourceReindexBatchSize) && e.Kind == graph.EdgeValueFlow {
			unmovedSecond = true
		}
	}
	assert.True(t, movedFirst, "first repoint batch must have committed")
	assert.True(t, unmovedSecond, "second repoint batch must remain unmoved after refusal")
}

// When npm import retargeting commits caller restubs and the subsequent import
// edge write is refused, CrossRepoStats must report both Mutated and
// WriteRefused. If the very first write is refused before anything commits,
// Mutated must stay false.
func TestNpmRestubCommitFollowedByImportRefusalMarksMutatedAndRefused(t *testing.T) {
	setup := func(t *testing.T) (*graph.Graph, *refusingMemoryStore, *CrossRepoResolver) {
		t.Helper()
		base := graph.New()
		store := &refusingMemoryStore{Graph: base}

		base.AddNode(&graph.Node{ID: "oldlib/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "oldlib/index.ts", RepoPrefix: "oldlib", WorkspaceID: "shared"})
		base.AddNode(&graph.Node{ID: "oldlib/index.ts::f", Kind: graph.KindFunction, Name: "f", FilePath: "oldlib/index.ts", RepoPrefix: "oldlib", WorkspaceID: "shared"})
		base.AddNode(&graph.Node{ID: "newlib/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "newlib/index.ts", RepoPrefix: "newlib", WorkspaceID: "shared"})
		base.AddNode(&graph.Node{ID: "newlib/index.ts::f", Kind: graph.KindFunction, Name: "f", FilePath: "newlib/index.ts", RepoPrefix: "newlib", WorkspaceID: "shared"})
		base.AddNode(&graph.Node{ID: "app/app.ts", Kind: graph.KindFile, Name: "app.ts", FilePath: "app/app.ts", RepoPrefix: "app", WorkspaceID: "shared"})
		base.AddNode(&graph.Node{ID: "app/app.ts::run", Kind: graph.KindFunction, Name: "run", FilePath: "app/app.ts", RepoPrefix: "app", WorkspaceID: "shared"})

		base.AddEdge(&graph.Edge{
			From:      "app/app.ts",
			To:        "oldlib/index.ts::f",
			Kind:      graph.EdgeImports,
			FilePath:  "app/app.ts",
			Line:      1,
			CrossRepo: true,
			Meta:      map[string]any{NpmImportSpecifierMeta: "p::f"},
		})
		base.AddEdge(&graph.Edge{
			From:      "app/app.ts::run",
			To:        "oldlib/index.ts::f",
			Kind:      graph.EdgeCalls,
			FilePath:  "app/app.ts",
			Line:      2,
			CrossRepo: true,
		})
		base.AddEdge(&graph.Edge{
			From:      "app/app.ts::run",
			To:        "oldlib/index.ts::f",
			Kind:      graph.EdgeCrossRepoCalls,
			FilePath:  "app/app.ts",
			Line:      2,
			CrossRepo: true,
		})

		cr := NewCrossRepo(store)
		cr.SetNpmPackageLookup(func(module string) map[string]NpmPackageTarget {
			if module != "p" {
				return nil
			}
			return map[string]NpmPackageTarget{
				"newlib": {
					WorkspaceID: "shared",
					Entries:     []string{"newlib/index.ts"},
				},
			}
		})
		return base, store, cr
	}

	t.Run("restub commits then import write refused", func(t *testing.T) {
		base, store, cr := setup(t)
		// Call 1: restub app/app.ts::run -> unresolved::f (commit).
		// Call 2: retarget app/app.ts EdgeImports -> newlib/index.ts::f (refuse).
		store.refuseFunc = func(call int, batch []graph.EdgeReindex) bool {
			return call == 2
		}

		stats := cr.ResolveMutationFrontiers([]string{"app/app.ts"}, []string{"app/app.ts"}, []string{"app/app.ts"})
		require.NotNil(t, stats)
		assert.True(t, stats.WriteRefused, "refused import update must set WriteRefused")
		assert.True(t, stats.Mutated(), "committed caller restub must mark stats mutated despite later refusal")
		assert.Equal(t, 1, store.refused)

		var callRestubbed, importKeptOld bool
		for _, e := range base.GetOutEdges("app/app.ts::run") {
			if e.Kind == graph.EdgeCalls && e.To == graph.UnresolvedMarker+"f" {
				callRestubbed = true
			}
		}
		for _, e := range base.GetOutEdges("app/app.ts") {
			if e.Kind == graph.EdgeImports && e.To == "oldlib/index.ts::f" {
				importKeptOld = true
			}
		}
		assert.True(t, callRestubbed, "caller call edge must have committed as restubbed")
		assert.True(t, importKeptOld, "refused import edge must stay on oldlib for retry")
	})

	t.Run("first write refused before anything commits", func(t *testing.T) {
		_, store, cr := setup(t)
		store.refuseFunc = func(call int, batch []graph.EdgeReindex) bool {
			return call == 1
		}

		stats := cr.ResolveMutationFrontiers([]string{"app/app.ts"}, []string{"app/app.ts"}, []string{"app/app.ts"})
		require.NotNil(t, stats)
		assert.True(t, stats.WriteRefused)
		assert.False(t, stats.Mutated(), "zero committed writes must not report mutated")
		assert.Equal(t, 1, store.refused)
	})
}
