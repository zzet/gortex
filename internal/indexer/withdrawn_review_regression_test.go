package indexer

import (
	"context"
	"database/sql"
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
	"github.com/zzet/gortex/internal/reconcile"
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
		_ = f.mi.Close(context.Background())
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

// TestRollbackRetriesKeepRepoWithdrawnWithoutEpochFlapping verifies that
// rollback failures during teardown retry loops (both MultiIndexer and
// CheckoutLifecycle) keep the departing repo continuously withdrawn without
// flapping visibility back open or bumping WithdrawnRepoEpoch twice per retry.
func TestRollbackRetriesKeepRepoWithdrawnWithoutEpochFlapping(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	appRoot := f.gitRepo("flap-repo")
	require.NoError(t, os.WriteFile(filepath.Join(appRoot, "main.go"), []byte("package flap\nfunc StayHidden() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: appRoot, Name: "flap-repo"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	// Abort deletes on flap-repo so the atomic purge rolls back twice before succeeding.
	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_flap_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'flap-repo'
		BEGIN SELECT RAISE(ABORT, 'transient purge rollback'); END`)
	require.NoError(t, err)

	// Use automatic cleanup cause (no pre-drain) so rollback path in
	// releaseRepositoryGraph + untrackRepoWithOwner is exercised.
	finish, err := cleanupHooks{l: f.lc}.BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
	require.NoError(t, err)
	defer finish()

	f.lc.repositoryCleanupMu.Lock()
	rt := f.lc.repositoryCleanup
	f.lc.repositoryCleanupMu.Unlock()
	require.NotNil(t, rt)
	rt.mu.Lock()
	st := rt.states[reg.GraphID]
	rt.mu.Unlock()
	require.NotNil(t, st)
	select {
	case <-st.waitReady:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup producers never drained")
	}

	require.True(t, f.store.IsRepoWithdrawn("flap-repo"))
	epochAfterBegin := f.store.WithdrawnRepoEpoch()
	serving := f.store.WithWithdrawnFilter()

	// Attempt 1 rolls back: repo must remain hidden and epoch must not flap.
	err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
	require.ErrorContains(t, err, "transient purge rollback")
	assert.True(t, f.store.IsRepoWithdrawn("flap-repo"), "rollback retry 1 must keep repo withdrawn")
	assert.Empty(t, serving.GetRepoNodes("flap-repo"), "serving reads must not see visibility flap after rollback 1")
	assert.Equal(t, epochAfterBegin, f.store.WithdrawnRepoEpoch(), "rollback retry 1 must not bump WithdrawnRepoEpoch")

	// Attempt 2 rolls back again: still hidden, still same epoch.
	err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
	require.ErrorContains(t, err, "transient purge rollback")
	assert.True(t, f.store.IsRepoWithdrawn("flap-repo"), "rollback retry 2 must keep repo withdrawn")
	assert.Empty(t, serving.GetRepoNodes("flap-repo"), "serving reads must not see visibility flap after rollback 2")
	assert.Equal(t, epochAfterBegin, f.store.WithdrawnRepoEpoch(), "rollback retry 2 must not bump WithdrawnRepoEpoch")

	// Drop the abort trigger: retry 3 succeeds cleanly.
	_, err = db.ExecContext(ctx, `DROP TRIGGER test_flap_abort`)
	require.NoError(t, err)
	require.NoError(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID))
}

// TestPurgeRetryAfterMultiIndexerCloseCannotLeaveDanglingWithdrawal verifies
// that a purge retry (or racing withdrawal acquisition) after MultiIndexer.Close
// cannot re-withdraw a prefix with nothing left to release it.
func TestPurgeRetryAfterMultiIndexerCloseCannotLeaveDanglingWithdrawal(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	appRoot := f.gitRepo("post-close-repo")
	require.NoError(t, os.WriteFile(filepath.Join(appRoot, "main.go"), []byte("package postclose\nfunc Fn() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: appRoot, Name: "post-close-repo"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	// Inject a rollback failure so untrack leaves a pending state in MultiIndexer.
	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_post_close_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'post-close-repo'
		BEGIN SELECT RAISE(ABORT, 'abort before close'); END`)
	require.NoError(t, err)

	_, _, err = f.mi.UntrackRepoChecked(ctx, "post-close-repo")
	require.ErrorContains(t, err, "abort before close")

	// Grab the pending state before Close.
	f.mi.mu.RLock()
	pending := f.mi.pendingRepositoryUntracks["post-close-repo"]
	f.mi.mu.RUnlock()
	require.NotNil(t, pending)

	// Close MultiIndexer — must release the withdrawal.
	require.NoError(t, f.mi.Close(ctx))
	require.False(t, f.store.IsRepoWithdrawn("post-close-repo"))

	// A late/racing setWithdrawalRelease on the closed pending state must NOT
	// leave a dangling withdrawal behind.
	pending.setWithdrawalRelease(graph.WithdrawRepoPrefix(f.store, "post-close-repo"))
	assert.False(t, f.store.IsRepoWithdrawn("post-close-repo"),
		"post-Close withdrawal acquisition on pending untrack state must immediately release and never dangle")

	// A retry call after Close must fail closed without withdrawing.
	_, _, err = f.mi.UntrackRepoChecked(ctx, "post-close-repo")
	require.ErrorIs(t, err, errMultiIndexerClosed)
	assert.False(t, f.store.IsRepoWithdrawn("post-close-repo"))
}
