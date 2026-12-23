package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func TestStatusStoredCopies(t *testing.T) {
	cost := func(nodes, edges int64) *store_sqlite.BaseCorpusCost {
		return &store_sqlite.BaseCorpusCost{Nodes: nodes, Edges: edges,
			IndexedBytesEstimate: store_sqlite.EstimateIndexedPayloadBytes(nodes, edges)}
	}
	views := viewsStatusFromHealth(indexer.ViewsHealth{LiveCorpus: cost(1005, 4105), StoredCopies: []indexer.RepositoryStoredCopies{
		{Repo: "app", GraphID: "graph-app", LiveCorpus: cost(1000, 4000), Layers: 2, LayersCost: *cost(10, 40),
			Copies: []indexer.StoredCopy{
				{GenerationID: 40, State: "ready", Reason: indexer.StoredCopyActive, Cost: cost(1000, 4000)},
				{GenerationID: 30, State: "superseded", Reason: indexer.StoredCopyRetention, Cost: cost(990, 3960)},
				{GenerationID: 20, State: "superseded", Reason: indexer.StoredCopyWorktree, Cost: cost(980, 3920),
					Worktrees: []indexer.StoredCopyWorktreeHolder{{CheckoutID: "checkout-1", RootPath: "/src/app-fix", Dormant: true}}},
				{GenerationID: 10, State: "retiring", Reason: indexer.StoredCopyRetired, Cost: cost(500, 100)},
				{GenerationID: 5, State: "superseded", Reason: indexer.StoredCopyRetired},
			}},
		{Repo: "lib", GraphID: "graph-lib", LiveCorpus: cost(5, 5)},
		{GraphID: "contract_analysis", Layers: 3, LayersCost: *cost(2, 5)},
		{GraphID: "graph-gone", Copies: []indexer.StoredCopy{{GenerationID: 3, State: "superseded",
			Reason: indexer.StoredCopyRetired, Cost: cost(1, 1)}}},
	}})

	st := daemon.StatusResponse{Storage: &daemon.StorageStatus{StoredCopies: views.StoredCopies, LiveCorpus: views.LiveCorpus}}
	body, err := json.Marshal(st)
	require.NoError(t, err)
	for _, want := range []string{
		`"repo":"app","graph_id":"graph-app","full_copies":6,"live_corpus":{"nodes":1000,"edges":4000,`,
		`"generation_id":20,"state":"superseded","reason":"worktree","worktrees":[{"checkout_id":"checkout-1","root_path":"/src/app-fix","dormant":true}]`,
		`{"generation_id":5,"state":"superseded","reason":"retired"}`,
		`"layers":2,"layer_rows":{"nodes":10,`,
	} {
		require.Contains(t, string(body), want)
	}

	var text bytes.Buffer
	require.NoError(t, renderDaemonStatusTo(&text, st, "text"))
	for _, want := range []string{
		"app: full copies=6  total rows=20500  est=",
		"(partial, unknown=1)",
		"generation 0: live corpus as last indexed  rows=5000",
		"generation 40: active  rows=5000",
		"generation 30: retention window  rows=4950",
		"generation 20: held by worktree /src/app-fix (dormant)  rows=4900",
		"generation 10: retired, cleanup under way  rows=600",
		"generation 5: retired, waiting for cleanup  rows=unknown",
		"other generations: 2 (changes and analysis, not full copies)  rows=50",
		"(removed repository graph-gone): full copies=1",
		"repositories with only a live corpus: 1  rows=10",
		"contract analysis results: 3  rows=7",
		"generation 0, all repositories: rows=5110",
		"(100 rows added after indexing, in no repository's share)",
	} {
		require.Contains(t, text.String(), want)
	}
}
