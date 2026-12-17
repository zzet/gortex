package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// TestLifecycleUntrackContractBridgeCleanupWhileWithdrawn verifies that on the
// lifecycle untrack path (where the departing repo is withdrawn before
// CloseRepositoryRegistration), contractInvalidationPlanForRepo reads raw
// incoming EdgeBridges edges on mi.graph and populates ContractBridgeNodeIDs
// instead of returning an empty bridge list.
func TestLifecycleUntrackContractBridgeCleanupWhileWithdrawn(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	appRoot := f.gitRepo("app")
	peerRoot := f.gitRepo("peer")
	require.NoError(t, os.WriteFile(filepath.Join(appRoot, "main.go"), []byte("package app\nfunc Serve() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(peerRoot, "main.go"), []byte("package peer\nfunc Call() {}\n"), 0o644))

	regApp, err := f.lc.Register(ctx, config.RepoEntry{Path: appRoot, Name: "app"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, regApp.CatalogErr)
	regPeer, err := f.lc.Register(ctx, config.RepoEntry{Path: peerRoot, Name: "peer"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, regPeer.CatalogErr)

	// Wire a contract node owned by departing repo "app" and a cross-repo
	// bridge node connected via EdgeBridges -> contractNode.
	contractID := "contract::ws::proj::http::GET /orders"
	bridgeID := "bridge::ws::proj::http::GET /orders"
	idx := f.mi.GetIndexer("app")
	require.NotNil(t, idx)
	idx.ContractRegistry().Add(contracts.Contract{
		ID:          contractID,
		Type:        contracts.ContractHTTP,
		RepoPrefix:  "app",
		WorkspaceID: "ws",
		ProjectID:   "proj",
	})
	require.NoError(t, f.store.AddBatchChecked([]*graph.Node{
		{ID: contractID, Name: "GET /orders", Kind: graph.KindContract, FilePath: "app/routes.go", RepoPrefix: "app", WorkspaceID: "ws", ProjectID: "proj"},
		{ID: bridgeID, Name: "GET /orders", Kind: graph.KindContractBridge, FilePath: "peer/client.go", RepoPrefix: "peer", WorkspaceID: "ws", ProjectID: "proj"},
	}, []*graph.Edge{
		{From: bridgeID, To: contractID, Kind: graph.EdgeBridges, FilePath: "peer/client.go", Line: 12, CrossRepo: true},
	}))

	// Hold a pinned reader so Untrack withdraws "app" first on the lifecycle
	// path, then verify contractInvalidationPlanForRepo still sees the bridge.
	pin := f.lc.ViewLeases().AcquireBaseCorpus("app")
	require.True(t, pin.OwnerPinned())

	out, err := f.lc.Untrack(ctx, appRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending)

	// Confirm serving handle hides "app" and the contract node while raw
	// mi.graph still lets contractInvalidationPlanForRepo plan bridge cleanup.
	serving := f.store.WithWithdrawnFilter()
	assert.Nil(t, serving.GetNode(contractID))
	assert.Empty(t, serving.GetInEdgesByNodeIDs([]string{contractID})[contractID])

	plan := f.mi.contractInvalidationPlanForRepo(idx)
	assert.Contains(t, plan.ContractBridgeNodeIDs, bridgeID,
		"contractInvalidationPlanForRepo must read raw mi.graph so cross-repo contract bridges are planned while repo is withdrawn")

	pin.Release()
	finishRepositoryCleanup(t, f.lc, "app")
}

// TestMultiIndexerCloseDoesNotStallOnPendingUntrackStateLock verifies that
// MultiIndexer.Close releases any pending repository withdrawal without taking
// state.mu (which untrackRepoWithOwner holds across purgeRepositoryPayloadStorage).
func TestMultiIndexerCloseDoesNotStallOnPendingUntrackStateLock(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)

	st := &repositoryUntrackState{}
	st.setWithdrawalRelease(graph.WithdrawRepoPrefix(f.store, "stuck-repo"))
	require.True(t, f.store.IsRepoWithdrawn("stuck-repo"))

	f.mi.mu.Lock()
	if f.mi.pendingRepositoryUntracks == nil {
		f.mi.pendingRepositoryUntracks = make(map[string]*repositoryUntrackState)
	}
	f.mi.pendingRepositoryUntracks["stuck-repo"] = st
	f.mi.mu.Unlock()

	// Hold st.mu across Close to simulate a blocked purgeRepositoryPayloadStorage.
	st.mu.Lock()
	defer st.mu.Unlock()

	done := make(chan struct{})
	go func() {
		f.mi.Close(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("MultiIndexer.Close stalled waiting for pendingRepositoryUntracks state.mu")
	}
	assert.False(t, f.store.IsRepoWithdrawn("stuck-repo"), "Close must release withdrawal without acquiring state.mu")
}

// TestOwnerIncarnationWithdrawalIsolation verifies that lifecycle withdrawals
// are tied to the exact graphview.RepositoryOwner incarnation, so a late
// cleanup release for an earlier incarnation of the same prefix can never
// release a successor incarnation's withdrawal.
func TestOwnerIncarnationWithdrawalIsolation(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)

	owner1 := graphview.RepositoryOwner{
		GraphID:     "graph-app-1",
		CheckoutID:  "co-1",
		Incarnation: "inc-1",
		RepoPrefix:  "app",
	}
	owner2 := graphview.RepositoryOwner{
		GraphID:     "graph-app-2",
		CheckoutID:  "co-2",
		Incarnation: "inc-2",
		RepoPrefix:  "app",
	}

	// Incarnation 1 withdraws and releases normally.
	f.lc.ensureRepositoryWithdrawn(owner1)
	require.True(t, f.store.IsRepoWithdrawn("app"))
	f.lc.releaseRepositoryWithdrawn(owner1)
	require.False(t, f.store.IsRepoWithdrawn("app"))

	// Incarnation 2 takes over the same prefix and withdraws.
	f.lc.ensureRepositoryWithdrawn(owner2)
	require.True(t, f.store.IsRepoWithdrawn("app"))

	// A stale/late cleanup release for incarnation 1 MUST NOT touch incarnation 2.
	f.lc.releaseRepositoryWithdrawn(owner1)
	assert.True(t, f.store.IsRepoWithdrawn("app"), "late release for earlier incarnation must never clear successor withdrawal")

	// Even when both incarnations overlapped concurrently, releasing owner1 leaves owner2 withdrawn.
	f.lc.ensureRepositoryWithdrawn(owner1)
	f.lc.releaseRepositoryWithdrawn(owner1)
	assert.True(t, f.store.IsRepoWithdrawn("app"), "overlapping owner1 release must leave owner2's withdrawal active")

	// Releasing owner2 clears the prefix cleanly.
	f.lc.releaseRepositoryWithdrawn(owner2)
	assert.False(t, f.store.IsRepoWithdrawn("app"))
}
