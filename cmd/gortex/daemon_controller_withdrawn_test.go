package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestRealControllerServingStoreHoistedAndExcludesWithdrawn(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "ctrl-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/a.go::WithdrawnFn", Name: "WithdrawnFn", Kind: graph.KindFunction, FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "live/b.go::LiveFn", Name: "LiveFn", Kind: graph.KindFunction, FilePath: "live/b.go", RepoPrefix: "live", Language: "go"},
	}, nil))

	// Construction-hoisted servingGraph returns the exact same pointer with zero per-call copies.
	hoisted := graph.WithWithdrawnRepoFilter(store)
	c := &realController{graph: store, servingGraph: hoisted}
	assert.Same(t, hoisted, c.servingStore())
	assert.Same(t, hoisted, c.servingStore())

	// Struct-literal controllers without servingGraph lazily initialize once and reuse the pointer.
	cLazy := &realController{graph: store}
	first := cLazy.servingStore()
	second := cLazy.servingStore()
	require.NotNil(t, first)
	assert.Same(t, first, second)
	assert.NotSame(t, store, first)

	release := store.WithdrawRepoPrefix("app")
	defer release()

	// SearchSymbols uses the hoisted serving handle and excludes withdrawn rows.
	res, err := c.SearchSymbols(context.Background(), daemon.SearchSymbolsParams{Query: "Fn", Limit: 10})
	require.NoError(t, err)
	for _, h := range res.Hits {
		assert.NotEqual(t, "WithdrawnFn", h.Name, "withdrawn symbol must not appear in hook probe SearchSymbols")
	}
	var foundLive bool
	for _, h := range res.Hits {
		if h.Name == "LiveFn" {
			foundLive = true
		}
	}
	assert.True(t, foundLive, "live sibling symbol must remain visible in SearchSymbols")
}
