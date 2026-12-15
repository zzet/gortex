package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// countingUntrackStore counts the incoming edges the removal planner pulls
// out of SQLite. Planning runs under the whole-graph topology writer, so
// every row it reads is time another repository's patch waits.
type countingUntrackStore struct {
	*store_sqlite.Store
	inEdgesRead int
}

func (c *countingUntrackStore) GetInEdgesByNodeIDsWithMetaContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	edges, truncated, err := c.Store.GetInEdgesByNodeIDsWithMetaContext(ctx, ids, limit)
	for _, incoming := range edges {
		c.inEdgesRead += len(incoming)
	}
	return edges, truncated, err
}

func (c *countingUntrackStore) GetInEdgeIdentitiesByNodeIDsContext(ctx context.Context, ids []string) (map[string][]graph.EdgeIdentity, error) {
	identities, err := c.Store.GetInEdgeIdentitiesByNodeIDsContext(ctx, ids)
	for _, incoming := range identities {
		c.inEdgesRead += len(incoming)
	}
	return identities, err
}

func (c *countingUntrackStore) GetCrossRepoGoInEdgesByNodeIDsContext(ctx context.Context, ids []string) (map[string][]*graph.Edge, error) {
	edges, err := c.Store.GetCrossRepoGoInEdgesByNodeIDsContext(ctx, ids)
	for _, incoming := range edges {
		c.inEdgesRead += len(incoming)
	}
	return edges, err
}

// The Go removal plan keeps only cross-repository Go references that carry
// an import path. A provider's own callers are deleted with it, so the plan
// must not read them: on a large repository that read is most of the planning.
func TestUntrackGoPlanReadsOnlyCrossRepoInEdges(t *testing.T) {
	mi, g, repos := goModuleLifecycleFixture(t, "sqlite")
	store := g.(*store_sqlite.Store)
	const internalCallers = 200
	var lib strings.Builder
	lib.WriteString("package library\nfunc Hello() {}\n")
	for i := range internalCallers {
		fmt.Fprintf(&lib, "func c%d() { Hello() }\n", i)
	}
	writeFile(t, filepath.Join(repos[1].Path, "lib.go"), lib.String())
	for _, entry := range []int{1, 0} {
		_, err := mi.TrackRepoCtx(t.Context(), repos[entry])
		require.NoError(t, err)
	}
	const provider = "b/lib.go::Hello"
	call := goModuleLifecycleCall(t, store)
	require.Equal(t, provider, call.To)
	require.True(t, call.CrossRepo)
	require.NotEmpty(t, call.Meta["go_import"])
	internal := 0
	for _, e := range store.GetInEdges(provider) {
		if graph.RepoPrefixOfID(e.From) == "b" {
			internal++
		}
	}
	require.GreaterOrEqual(t, internal, internalCallers, "fixture must give the provider its own callers")

	counting := &countingUntrackStore{Store: store}
	var planned [][]graph.EdgeReindex
	_, committed, err := replaceSQLiteRepositoryPayload(t.Context(), counting, "b",
		func(_ context.Context, _ string, _ store_sqlite.PayloadInputRevision, batches [][]graph.EdgeReindex) (bool, error) {
			planned = batches
			return false, nil // plan only; the store stays as it was
		})
	require.NoError(t, err)
	require.False(t, committed)

	// An uncommitted plan returns no parked identities; its reindex batches
	// are what the commit would have applied.
	var reindexed []graph.EdgeReindex
	for _, batch := range planned {
		reindexed = append(reindexed, batch...)
	}
	require.Len(t, reindexed, 1, "the surviving caller's import-bound call must be parked")
	assert.Equal(t, "a/main.go::Caller", reindexed[0].Edge.From)
	assert.Equal(t, provider, reindexed[0].OldTo)
	assert.LessOrEqual(t, counting.inEdgesRead, 2,
		"planning read %d incoming edges; only the cross-repository ones can be parked", counting.inEdgesRead)
	assert.Equal(t, provider, goModuleLifecycleCall(t, store).To, "a plan without a commit changes nothing")
}
