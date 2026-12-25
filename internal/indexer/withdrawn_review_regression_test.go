//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

// TestConfirmedRollbackReleasesWithdrawalWhenCleanupRefused verifies the third
// part of the withdrawal rule: while a failed removal is still retryable the
// repository stays hidden, and once the cleanup is refused/cancelled with no
// retry pending and the repository stays tracked, the withdrawal hold is
// released and unscoped serving reads see the repository again.
func TestConfirmedRollbackReleasesWithdrawalWhenCleanupRefused(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	root := f.gitRepo("auto-refuse")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package autorefuse\nfunc KeptSymbol() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "auto-refuse"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)
	require.NotNil(t, f.store.GetNode("auto-refuse/main.go::KeptSymbol"))

	// Seed an automatic cleanup journal entry (CauseReconcileRemoval) for this
	// intended checkout, then abort deletes so the initial attempt rolls back.
	checkout, found, err := f.catalog.GetCheckout(ctx, reg.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	payload, err := json.Marshal(map[string]any{
		"kind":        "forget_checkout",
		"checkout_id": checkout.CheckoutID,
		"incarnation": checkout.Incarnation,
		"family_id":   checkout.FamilyID,
		"graph_id":    reg.GraphID,
		"cause":       reconcile.CauseReconcileRemoval,
	})
	require.NoError(t, err)
	cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
	require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
		CleanupID:       cleanupID,
		OpaqueTargetIDs: string(payload),
		Reason:          "forget_checkout",
		Phase:           store_sqlite.CleanupPhasePending,
	}))

	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_refuse_rollback
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'auto-refuse'
		BEGIN SELECT RAISE(ABORT, 'rollback before refusal'); END`)
	require.NoError(t, err)

	// Begin the automatic cleanup attempt and roll back the atomic purge.
	// Defer finish() so the background cleanup runtime cannot race ahead of
	// the retryable-hidden assertions below by running Resume early.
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

	err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
	require.ErrorContains(t, err, "rollback before refusal")

	// While the cleanup entry is still pending (retryable) — asserted BEFORE
	// finish() signals the runtime — unscoped serving reads and scoped admission
	// must keep hiding auto-refuse.
	serving := f.store.WithWithdrawnFilter()
	require.True(t, f.store.IsRepoWithdrawn("auto-refuse"))
	require.Empty(t, serving.GetRepoNodes("auto-refuse"), "retryable cleanup must keep repo hidden")
	require.True(t, f.lc.RepositoryAdmissionClosed("auto-refuse"))

	// Resume hits refuseAutomaticCleanup (checkout is intended/retained), runs
	// CancelGraphCleanup before deleting the journal entry, and restores both
	// visibility and tracking.
	require.NoError(t, f.lc.rec.Resume(ctx))

	_, exists, err := f.catalog.GetCleanupEntry(ctx, cleanupID)
	require.NoError(t, err)
	require.False(t, exists, "refuseAutomaticCleanup must clear the cleanup journal entry")

	// Confirmed rollback with no retry pending: withdrawal must be released,
	// scoped & unscoped admission must agree, and live tracking must be restored.
	assert.False(t, f.store.IsRepoWithdrawn("auto-refuse"),
		"confirmed rollback with no retry pending must release withdrawal")
	assert.False(t, f.lc.RepositoryAdmissionClosed("auto-refuse"),
		"scoped admission must reopen after confirmed cleanup refusal")
	lease, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err, "scoped reads must succeed after confirmed cleanup refusal")
	lease.Release()
	assert.NotNil(t, serving.GetNode("auto-refuse/main.go::KeptSymbol"),
		"unscoped serving reads must see repository again after cleanup refusal")
	assert.NotEmpty(t, serving.GetRepoNodes("auto-refuse"))
	assert.NotNil(t, f.mi.GetMetadata("auto-refuse"),
		"confirmed refusal must restore live MultiIndexer metadata")
	assert.NotNil(t, f.mi.GetIndexer("auto-refuse"),
		"confirmed refusal must restore live per-repo Indexer")
}

// TestUntrackDuringBareOwnerTransferHiddenWhilePendingVisibleWhenRefused
// verifies that when rejectBareOwnerPrefixRemoval refuses a purge while a
// bare-owner transfer is in progress, the repository stays hidden while the
// removal is pending and becomes visible again once the removal is refused or
// abandoned.
func TestUntrackDuringBareOwnerTransferHiddenWhilePendingVisibleWhenRefused(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := context.Background()

	// Stage a real bare-owner transfer for "src" (leaves bare_owner_transitions
	// row in BareOwnerDraining protecting repo_prefix="src").
	entries := f.cm.Global().ReposSnapshot()
	require.Len(t, entries, 1)
	transition, ok, err := f.lc.stageBareOwner(ctx, 0, entries[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, store_sqlite.BareOwnerDraining, transition.Phase)

	serving := f.store.WithWithdrawnFilter()
	require.NotNil(t, serving.GetNode("src:legacy"))

	// Seed an automatic cleanup journal entry against "src" and attempt a purge
	// while the bare-owner transfer protects the prefix.
	co, found, err := f.catalog.GetCheckout(ctx, transition.Source.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)

	// Confirm catalog-level BeginRepositoryCleanup itself refuses closing a graph
	// during transfer without withdrawing the prefix.
	_, _, beginErr := f.catalog.BeginRepositoryCleanup(ctx, f.graphID)
	require.ErrorIs(t, beginErr, store_sqlite.ErrCatalogStaleGuard)
	assert.False(t, f.store.IsRepoWithdrawn("src"), "refused BeginRepositoryCleanup must not leave prefix withdrawn")
	assert.NotNil(t, serving.GetNode("src:legacy"))

	// Direct MultiIndexer purge attempted during the bare-owner transfer hits
	// rejectBareOwnerPrefixRemoval (ErrCatalogStaleGuard), rolls back cleanly,
	// and keeps "src" hidden while the pending untrack state remains retryable.
	_, _, purgeErr := f.mi.purgeRepoChecked(ctx, "src", nil)
	require.ErrorIs(t, purgeErr, store_sqlite.ErrCatalogStaleGuard)
	require.True(t, f.store.IsRepoWithdrawn("src"), "pending untrack during transfer must hide repo while retryable")
	require.Nil(t, serving.GetNode("src:legacy"))

	// Confirm the production reconciler refusal path (refuseAutomaticCleanup ->
	// CancelGraphCleanup) releases the withdrawal hold when no retry remains.
	payload, err := json.Marshal(map[string]any{
		"kind":        "forget_checkout",
		"checkout_id": co.CheckoutID,
		"incarnation": co.Incarnation,
		"family_id":   co.FamilyID,
		"graph_id":    f.graphID,
		"cause":       reconcile.CauseReconcileRemoval,
	})
	require.NoError(t, err)
	require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
		CleanupID:       "forget-checkout:" + co.CheckoutID + ":" + co.Incarnation,
		OpaqueTargetIDs: string(payload),
		Reason:          "forget_checkout",
		Phase:           store_sqlite.CleanupPhasePending,
	}))
	require.NoError(t, f.lc.rec.Resume(ctx))

	assert.False(t, f.store.IsRepoWithdrawn("src"),
		"abandoning/refusing untrack after bare-owner rejection must release withdrawal")
	assert.NotNil(t, serving.GetNode("src:legacy"),
		"unscoped serving reads must see src again once removal is given up")
}

// TestConfirmedRollbackAfterRestartRefusalReleasesWithdrawal verifies that if
// an automatic cleanup left a graph in DedicatedGraphClosing before restart and
// restoreRepositoryAdmissions re-withdrew it on startup, refuseAutomaticCleanup
// during Seed/Resume releases the restored withdrawal hold so unscoped serving
// reads see the intact repository again.
func TestConfirmedRollbackAfterRestartRefusalReleasesWithdrawal(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	root := f.gitRepo("auto-restart")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package autorestart\nfunc RestartKept() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "auto-restart"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	checkout, found, err := f.catalog.GetCheckout(ctx, reg.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)

	// Mark the graph closing and seed an automatic cleanup journal entry, then
	// restart the lifecycle so restoreRepositoryAdmissions withdraws auto-restart
	// without any runtime.states entry.
	_, found, err = f.catalog.BeginRepositoryCleanup(ctx, reg.GraphID)
	require.NoError(t, err)
	require.True(t, found)
	payload, err := json.Marshal(map[string]any{
		"kind":        "forget_checkout",
		"checkout_id": checkout.CheckoutID,
		"incarnation": checkout.Incarnation,
		"family_id":   checkout.FamilyID,
		"graph_id":    reg.GraphID,
		"cause":       reconcile.CauseReconcileRemoval,
	})
	require.NoError(t, err)
	cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
	require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
		CleanupID:       cleanupID,
		OpaqueTargetIDs: string(payload),
		Reason:          "forget_checkout",
		Phase:           store_sqlite.CleanupPhasePending,
	}))

	f.lc.StopRepositoryCleanupForTest()
	f.restart()

	// Restore admissions first: auto-restart must be withdrawn while pending.
	require.NoError(t, f.lc.restoreRepositoryAdmissions(ctx))
	serving := f.store.WithWithdrawnFilter()
	require.True(t, f.store.IsRepoWithdrawn("auto-restart"))
	require.Nil(t, serving.GetNode("auto-restart/main.go::RestartKept"))

	// Resume hits refuseAutomaticCleanup -> CancelGraphCleanup -> durably reopens
	// the graph and releases the restored withdrawal even with no runtime.states entry.
	require.NoError(t, f.lc.rec.Resume(ctx))
	_, exists, err := f.catalog.GetCleanupEntry(ctx, cleanupID)
	require.NoError(t, err)
	require.False(t, exists)
	dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, store_sqlite.DedicatedGraphReady, dg.State)
	assert.False(t, f.store.IsRepoWithdrawn("auto-restart"),
		"restart refusal must release withdrawal restored by restoreRepositoryAdmissions")
	assert.False(t, f.lc.RepositoryAdmissionClosed("auto-restart"),
		"restart refusal must reopen scoped/Track admission")
	lease, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err, "scoped reads must succeed after restart refusal")
	lease.Release()
	assert.NotNil(t, serving.GetNode("auto-restart/main.go::RestartKept"),
		"unscoped serving reads must see auto-restart again after restart refusal")

	// A second restart after refusal must NOT re-withdraw auto-restart, and
	// Register/Track must restore live tracking cleanly.
	f.lc.StopRepositoryCleanupForTest()
	f.restart()
	require.NoError(t, f.lc.restoreRepositoryAdmissions(ctx))
	assert.False(t, f.store.IsRepoWithdrawn("auto-restart"),
		"subsequent restart after refusal must not re-withdraw")
	assert.False(t, f.lc.RepositoryAdmissionClosed("auto-restart"))
	reg2, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "auto-restart"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg2.CatalogErr)
	assert.NotNil(t, f.mi.GetMetadata("auto-restart"))
}

// TestConfirmedUntrackRollbackRestoresVisibility verifies that on the
// reversible confirmed-untrack path (ApplyConfirmedUntrack), a rolled-back
// purge releases its withdrawal immediately with no retry pending and leaves
// the repository tracked and visible on unscoped serving reads.
func TestConfirmedUntrackRollbackRestoresVisibility(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	root := filepath.Join(f.dir, "confirmed-notes")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "notes.go"), []byte("package notes\nfunc ConfirmedKept() {}\n"), 0o644))
	entry := config.RepoEntry{Path: root, Name: "confirmed-notes"}
	reg, err := f.lc.Register(ctx, entry, TrackSourceMCP)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)
	require.Empty(t, reg.CheckoutID)

	preview, err := f.lc.PreviewUntrack(ctx, root)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanEvict, preview.Plan)

	// Abort the SQLite delete so ApplyConfirmedUntrack rolls back with no retry pending.
	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_confirmed_untrack_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'confirmed-notes'
		BEGIN SELECT RAISE(ABORT, 'confirmed untrack rollback'); END`)
	require.NoError(t, err)

	_, err = f.lc.ApplyConfirmedUntrack(ctx, preview)
	require.ErrorContains(t, err, "confirmed untrack rollback")

	serving := f.store.WithWithdrawnFilter()
	assert.False(t, f.store.IsRepoWithdrawn("confirmed-notes"),
		"rolled-back ApplyConfirmedUntrack must immediately release withdrawal")
	assert.NotNil(t, serving.GetNode("confirmed-notes/notes.go::ConfirmedKept"),
		"unscoped serving reads must see confirmed-notes immediately after confirmed rollback")
	assert.NotNil(t, f.mi.GetMetadata("confirmed-notes"),
		"rolled-back ApplyConfirmedUntrack must keep repository tracked")
}

// TestRound4ConfirmedRollbackRefusalAgreesAcrossScopedUnscopedAndRestart
// verifies that after an automatic cleanup is refused:
//  1. Durable dedicated_graphs state is reopened (DedicatedGraphReady),
//  2. Scoped reads (AcquireRepositoryRead), Track/Register admission
//     (RepositoryAdmissionClosed == false), live MultiIndexer tracking
//     (GetMetadata / GetIndexer), and unscoped serving reads all agree, and
//  3. A subsequent restart does NOT re-withdraw the repository.
func TestRound4ConfirmedRollbackRefusalAgreesAcrossScopedUnscopedAndRestart(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	root := f.gitRepo("refuse-restart")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package refuserestart\nfunc KeptAcrossRestart() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "refuse-restart"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	checkout, found, err := f.catalog.GetCheckout(ctx, reg.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	payload, err := json.Marshal(map[string]any{
		"kind":        "forget_checkout",
		"checkout_id": checkout.CheckoutID,
		"incarnation": checkout.Incarnation,
		"family_id":   checkout.FamilyID,
		"graph_id":    reg.GraphID,
		"cause":       reconcile.CauseReconcileRemoval,
	})
	require.NoError(t, err)
	cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
	require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
		CleanupID:       cleanupID,
		OpaqueTargetIDs: string(payload),
		Reason:          "forget_checkout",
		Phase:           store_sqlite.CleanupPhasePending,
	}))

	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_refuse_restart_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'refuse-restart'
		BEGIN SELECT RAISE(ABORT, 'rollback before restart refusal'); END`)
	require.NoError(t, err)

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

	err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
	require.ErrorContains(t, err, "rollback before restart refusal")

	// Before Resume (and before finish wakes the runtime), the retryable cleanup
	// keeps both unscoped and scoped reads closed.
	serving := f.store.WithWithdrawnFilter()
	require.True(t, f.store.IsRepoWithdrawn("refuse-restart"))
	require.Empty(t, serving.GetRepoNodes("refuse-restart"))
	require.True(t, f.lc.RepositoryAdmissionClosed("refuse-restart"))
	_, scopedErr := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.Error(t, scopedErr)

	// Resume hits refuseAutomaticCleanup -> CancelGraphCleanup -> reopens catalog,
	// admission, tracking, and releases withdrawal.
	require.NoError(t, f.lc.rec.Resume(ctx))

	dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, store_sqlite.DedicatedGraphReady, dg.State,
		"confirmed refusal must durably reopen dedicated_graphs state")
	assert.False(t, f.store.IsRepoWithdrawn("refuse-restart"))
	assert.False(t, f.lc.RepositoryAdmissionClosed("refuse-restart"),
		"Track / admission must agree with unscoped visibility after refusal")
	readLease, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err, "scoped reads must succeed after confirmed refusal")
	readLease.Release()
	assert.NotNil(t, serving.GetNode("refuse-restart/main.go::KeptAcrossRestart"))
	assert.NotNil(t, f.mi.GetMetadata("refuse-restart"),
		"confirmed refusal must restore live MultiIndexer metadata")
	assert.NotNil(t, f.mi.GetIndexer("refuse-restart"),
		"confirmed refusal must restore live per-repo Indexer")

	// Drop the injected delete-abort trigger before restart/Register re-index.
	_, err = db.ExecContext(ctx, `DROP TRIGGER test_refuse_restart_abort`)
	require.NoError(t, err)

	// Restart AFTER refusal: restoreRepositoryAdmissions + Seed must NOT
	// re-withdraw the repository, and both scoped and unscoped reads + Track
	// must agree.
	f.lc.StopRepositoryCleanupForTest()
	f.restart()

	require.NoError(t, f.lc.restoreRepositoryAdmissions(ctx))
	servingAfter := f.store.WithWithdrawnFilter()
	assert.False(t, f.store.IsRepoWithdrawn("refuse-restart"),
		"restart after refused cleanup must NOT re-withdraw the repository")
	assert.False(t, f.lc.RepositoryAdmissionClosed("refuse-restart"))
	assert.NotNil(t, servingAfter.GetNode("refuse-restart/main.go::KeptAcrossRestart"),
		"unscoped serving reads must still see repository after restart")

	require.NoError(t, f.lc.Seed(ctx))
	assert.False(t, f.store.IsRepoWithdrawn("refuse-restart"))
	assert.False(t, f.lc.RepositoryAdmissionClosed("refuse-restart"))
	postRestartLease, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err, "scoped reads must succeed after restart following refusal")
	postRestartLease.Release()
	assert.NotNil(t, servingAfter.GetNode("refuse-restart/main.go::KeptAcrossRestart"))
	regAgain, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "refuse-restart"}, TrackSourceCLI)
	require.NoError(t, err, "Register/Track must succeed after restart following refusal")
	require.NoError(t, regAgain.CatalogErr)
	assert.NotNil(t, f.mi.GetMetadata("refuse-restart"))
}

// TestRound4RefusalWhileReaderLeaseActiveReopensCleanly verifies that refusing
// an automatic cleanup while a pre-admitted reader still holds a
// RepositoryReadLease reopens durable catalog state, LeaseManager admission,
// and withdrawal cleanly without deadlocking waitRepositoryCleanup, and keeps
// reader refcounts accurate for a subsequent real untrack.
func TestRound4RefusalWhileReaderLeaseActiveReopensCleanly(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	root := f.gitRepo("refuse-pinned")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package refusepinned\nfunc PinnedKept() {}\n"), 0o644))
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "refuse-pinned"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	// Hold an active scoped reader lease across BeginGraphCleanupAttempt + refusal.
	activeReader, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err)
	defer activeReader.Release()

	checkout, found, err := f.catalog.GetCheckout(ctx, reg.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	payload, err := json.Marshal(map[string]any{
		"kind":        "forget_checkout",
		"checkout_id": checkout.CheckoutID,
		"incarnation": checkout.Incarnation,
		"family_id":   checkout.FamilyID,
		"graph_id":    reg.GraphID,
		"cause":       reconcile.CauseReconcileRemoval,
	})
	require.NoError(t, err)
	cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
	require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
		CleanupID:       cleanupID,
		OpaqueTargetIDs: string(payload),
		Reason:          "forget_checkout",
		Phase:           store_sqlite.CleanupPhasePending,
	}))

	finish, err := cleanupHooks{l: f.lc}.BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
	require.NoError(t, err)
	defer finish()

	require.True(t, f.store.IsRepoWithdrawn("refuse-pinned"))
	require.True(t, f.lc.RepositoryAdmissionClosed("refuse-pinned"))

	// Refuse while activeReader is STILL held.
	require.NoError(t, f.lc.rec.Resume(ctx))

	assert.False(t, f.store.IsRepoWithdrawn("refuse-pinned"))
	assert.False(t, f.lc.RepositoryAdmissionClosed("refuse-pinned"))
	newReader, err := f.lc.AcquireRepositoryRead(reg.GraphID)
	require.NoError(t, err, "new scoped read must succeed even while pre-refusal reader is still open")
	newReader.Release()

	// Release the pre-refusal reader cleanly and verify a subsequent real Untrack
	// drains and completes without negative/stuck refcounts.
	activeReader.Release()
	out, err := f.lc.Untrack(ctx, root)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	if out.Pending {
		finishRepositoryCleanup(t, f.lc, "refuse-pinned")
	}
	assert.False(t, f.store.IsRepoWithdrawn("refuse-pinned"))
	assert.Nil(t, f.store.WithWithdrawnFilter().GetNode("refuse-pinned/main.go::PinnedKept"))
}

// TestRound4AbandonUnpurgedUntrackChecksLaneIncarnationAndSealsOldState
// verifies that abandonUnpurgedRepositoryUntrack checks the coordinator lane
// identity before releasing a pending untrack continuation, and marks the
// abandoned state so a stale caller still holding it cannot re-withdraw.
func TestRound4AbandonUnpurgedUntrackChecksLaneIncarnationAndSealsOldState(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)

	oldCoord := newRepositoryMutationCoordinator(nil)
	newCoord := newRepositoryMutationCoordinator(nil)
	oldRes := new(byte)
	newRes := new(byte)
	oldCoord.cleanupReservation = oldRes
	newCoord.cleanupReservation = newRes

	successorState := &repositoryUntrackState{coordinator: newCoord}
	successorState.setWithdrawalRelease(graph.WithdrawRepoPrefix(f.store, "inc-repo"))
	require.True(t, f.store.IsRepoWithdrawn("inc-repo"))

	f.mi.mu.Lock()
	f.mi.repositoryMutationMu.Lock()
	if f.mi.pendingRepositoryUntracks == nil {
		f.mi.pendingRepositoryUntracks = make(map[string]*repositoryUntrackState)
	}
	if f.mi.repositoryMutations == nil {
		f.mi.repositoryMutations = make(map[string]*repositoryMutationCoordinator)
	}
	f.mi.pendingRepositoryUntracks["inc-repo"] = successorState
	f.mi.repositoryMutations["inc-repo"] = newCoord
	f.mi.repositoryMutationMu.Unlock()
	f.mi.mu.Unlock()

	// Stale lane from an earlier incarnation MUST NOT release successorState.
	staleLane := &repositoryCleanupLane{
		owner:       f.mi,
		prefix:      "inc-repo",
		coordinator: oldCoord,
		reservation: oldRes,
	}
	f.mi.abandonUnpurgedRepositoryUntrack("inc-repo", staleLane)
	assert.True(t, f.store.IsRepoWithdrawn("inc-repo"),
		"stale cleanup lane must never release successor continuation's withdrawal")
	f.mi.mu.RLock()
	stillPending := f.mi.pendingRepositoryUntracks["inc-repo"] == successorState
	f.mi.mu.RUnlock()
	assert.True(t, stillPending, "stale cleanup lane must never delete successor continuation")

	// Matching lane releases successorState and seals it against re-withdrawal.
	matchingLane := &repositoryCleanupLane{
		owner:       f.mi,
		prefix:      "inc-repo",
		coordinator: newCoord,
		reservation: newRes,
	}
	f.mi.abandonUnpurgedRepositoryUntrack("inc-repo", matchingLane)
	assert.False(t, f.store.IsRepoWithdrawn("inc-repo"),
		"matching cleanup lane must release continuation withdrawal")

	// A stale caller still holding successorState must NOT be able to re-withdraw.
	successorState.setWithdrawalRelease(graph.WithdrawRepoPrefix(f.store, "inc-repo"))
	assert.False(t, f.store.IsRepoWithdrawn("inc-repo"),
		"abandoned untrack state must seal withdrawals so stale callers cannot re-withdraw")
}

// TestReopenRepositoryCleanupRepublishesPositiveGeneration verifies that a
// generation-backed dedicated checkout with one positive generation republishes
// cleanly after an automatic cleanup is refused and ReopenRepositoryCleanup
// restores DedicatedGraphReady — both when refusal happens after
// releaseRepositoryGraph deleted the publication row and retired the positive
// generation, and when refusal happens right after BeginRepositoryCleanup
// cleared active_generation_id while the old publication row still remained.
func TestReopenRepositoryCleanupRepublishesPositiveGeneration(t *testing.T) {
	for _, tc := range []struct {
		name               string
		runReleaseAndAbort bool
	}{
		{name: "after_release_retired_generation", runReleaseAndAbort: true},
		{name: "before_release_stale_publication_row", runReleaseAndAbort: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			t.Cleanup(f.close)
			installStartupPublisherRuntime(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			root := f.gitRepoWithDependent("reopen-" + tc.name)
			reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
			require.NoError(t, err)
			require.NoError(t, reg.CatalogErr)

			publisher := startupPublisher(t, f)
			initial := publisher.PublishRepo(ctx, reg.Prefix)
			require.NoError(t, initial.Err)
			require.Empty(t, initial.Skipped)
			require.Positive(t, initial.GenerationID)
			gen1 := initial.GenerationID

			dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, gen1, dg.ActiveGenerationID)
			_, pubFound, err := f.catalog.DedicatedBasePublication(ctx, reg.GraphID)
			require.NoError(t, err)
			require.True(t, pubFound)

			checkout := f.checkoutOf(reg.Prefix)
			payload, err := json.Marshal(map[string]any{
				"kind":        "forget_checkout",
				"checkout_id": checkout.CheckoutID,
				"incarnation": checkout.Incarnation,
				"family_id":   checkout.FamilyID,
				"graph_id":    reg.GraphID,
				"cause":       reconcile.CauseReconcileRemoval,
			})
			require.NoError(t, err)
			cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
			require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
				CleanupID:       cleanupID,
				OpaqueTargetIDs: string(payload),
				Reason:          "forget_checkout",
				Phase:           store_sqlite.CleanupPhasePending,
			}))

			finish, err := cleanupHooks{l: f.lc}.BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
			require.NoError(t, err)
			defer finish()

			// Wait for producers to drain so releaseRepositoryGraph can proceed.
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

			if tc.runReleaseAndAbort {
				// Abort the atomic base node delete after ReleaseRepositoryCleanupPublication
				// deleted the publication row and RetirePayloadGeneration retired gen1.
				db, err := sql.Open("sqlite", f.store.Path())
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				_, err = db.ExecContext(ctx, `CREATE TRIGGER test_reopen_gen_abort
					BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+reg.Prefix+`' AND OLD.view_gen = 0
					BEGIN SELECT RAISE(ABORT, 'simulated interruption before base purge'); END`)
				require.NoError(t, err)

				err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
				require.ErrorContains(t, err, "simulated interruption before base purge")

				_, err = db.ExecContext(ctx, `DROP TRIGGER test_reopen_gen_abort`)
				require.NoError(t, err)

				_, pubFound, err = f.catalog.DedicatedBasePublication(ctx, reg.GraphID)
				require.NoError(t, err)
				require.False(t, pubFound, "releaseRepositoryGraph must have deleted the publication row")
				_, gen1Present, err := f.catalog.GetViewGeneration(ctx, gen1)
				require.NoError(t, err)
				require.False(t, gen1Present, "releaseRepositoryGraph must have retired the positive generation")
			}

			// Refuse the automatic cleanup (active tracking intent retains the checkout)
			// and verify admission + graph state are reopened.
			require.NoError(t, f.lc.rec.Resume(ctx))

			dg, found, err = f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, store_sqlite.DedicatedGraphReady, dg.State)
			require.Zero(t, dg.ActiveGenerationID)
			require.False(t, f.store.IsRepoWithdrawn(reg.Prefix))
			require.False(t, f.lc.RepositoryAdmissionClosed(reg.Prefix))
			require.NotNil(t, f.mi.GetMetadata(reg.Prefix), "refusal must restore MultiIndexer metadata")
			require.NotNil(t, f.mi.GetIndexer(reg.Prefix), "refusal must restore repo indexer")

			// Reconcile the retained checkout back from Unavailable to Ready now that
			// its working directory is present on disk, then republish in-process.
			_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
			require.NoError(t, err)
			repub := publisher.PublishRepo(ctx, reg.Prefix)
			require.NoError(t, repub.Err, "generation-backed checkout must republish cleanly after ReopenRepositoryCleanup")
			require.Empty(t, repub.Skipped)
			require.Greater(t, repub.GenerationID, gen1)
			require.False(t, repub.AlreadyAdopted)

			dg, found, err = f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, repub.GenerationID, dg.ActiveGenerationID)
			pub, pubFound, err := f.catalog.DedicatedBasePublication(ctx, reg.GraphID)
			require.NoError(t, err)
			require.True(t, pubFound)
			require.Equal(t, "adopted", pub.AttemptState)
			require.Equal(t, repub.GenerationID, pub.Claim.GenerationID)

			// Verify warm restart also cleanly re-adopts the republished generation.
			warmRestart(t, f, root)
			publisher2 := startupPublisher(t, f)
			warm := publisher2.PublishRepo(ctx, reg.Prefix)
			require.NoError(t, warm.Err)
			require.Empty(t, warm.Skipped)
			require.Equal(t, repub.GenerationID, warm.GenerationID)
			require.True(t, warm.AlreadyAdopted)
		})
	}
}

// TestRefusalRestoreRetriesWhenReconcileFails verifies that when
// restoreAbandonedRepoTracking encounters a transient ReconcileRepoCtx failure
// after an unpurged automatic cleanup is refused (once the withdrawal hold has
// already been released), the cleanup runtime retries the restore until the
// repository regains its MultiIndexer metadata and indexer — and that a newer
// cleanup supersedes and cancels any pending retry without resurrecting the
// departing repository.
func TestRefusalRestoreRetriesWhenReconcileFails(t *testing.T) {
	t.Run("retries_transient_failure_until_restored", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("retry-restore")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "retry-restore"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("retry-restore")
		payload, err := json.Marshal(map[string]any{
			"kind":        "forget_checkout",
			"checkout_id": checkout.CheckoutID,
			"incarnation": checkout.Incarnation,
			"family_id":   checkout.FamilyID,
			"graph_id":    reg.GraphID,
			"cause":       reconcile.CauseReconcileRemoval,
		})
		require.NoError(t, err)
		cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
		require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
			CleanupID:       cleanupID,
			OpaqueTargetIDs: string(payload),
			Reason:          "forget_checkout",
			Phase:           store_sqlite.CleanupPhasePending,
		}))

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

		// Abort purgeRepoForCleanup after MultiIndexer evicts repo metadata so
		// refusal must restore tracking through restoreAbandonedRepoTracking.
		db, err := sql.Open("sqlite", f.store.Path())
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_retry_restore_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'retry-restore' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_retry_restore_abort`)
		require.NoError(t, err)
		require.Nil(t, f.mi.GetMetadata("retry-restore"), "failed purge must have evicted MultiIndexer metadata")

		// Fail the first two restore attempts, then let the third succeed.
		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			if attempts.Add(1) <= 2 {
				return context.DeadlineExceeded
			}
			return next()
		}

		require.NoError(t, f.lc.rec.Resume(ctx))
		require.False(t, f.store.IsRepoWithdrawn("retry-restore"), "withdrawal hold is already released")

		// Cleanup runtime must retry until the third attempt restores metadata & indexer.
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("retry-restore") != nil && f.mi.GetIndexer("retry-restore") != nil
		}, 2*time.Second, 20*time.Millisecond, "cleanup runtime must retry failed abandoned-repo restore")
		require.GreaterOrEqual(t, attempts.Load(), int32(3))
	})

	t.Run("new_cleanup_cancels_pending_restore_retry", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 25 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("retry-superseded")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "retry-superseded"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("retry-superseded")
		payload, err := json.Marshal(map[string]any{
			"kind":        "forget_checkout",
			"checkout_id": checkout.CheckoutID,
			"incarnation": checkout.Incarnation,
			"family_id":   checkout.FamilyID,
			"graph_id":    reg.GraphID,
			"cause":       reconcile.CauseReconcileRemoval,
		})
		require.NoError(t, err)
		cleanupID := "forget-checkout:" + checkout.CheckoutID + ":" + checkout.Incarnation
		require.NoError(t, f.catalog.UpsertCleanupEntry(ctx, store_sqlite.CleanupEntry{
			CleanupID:       cleanupID,
			OpaqueTargetIDs: string(payload),
			Reason:          "forget_checkout",
			Phase:           store_sqlite.CleanupPhasePending,
		}))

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

		db, err := sql.Open("sqlite", f.store.Path())
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_retry_superseded_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'retry-superseded' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_retry_superseded_abort`)
		require.NoError(t, err)

		// Keep restore failing until an explicit Untrack supersedes it.
		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, _ func() error) error {
			attempts.Add(1)
			return context.DeadlineExceeded
		}

		require.NoError(t, f.lc.rec.Resume(ctx))
		require.Eventually(t, func() bool {
			rt.mu.Lock()
			_, queued := rt.pendingRestores["retry-superseded"]
			rt.mu.Unlock()
			return queued && attempts.Load() >= 2
		}, 2*time.Second, 15*time.Millisecond, "failed restore must be queued for cleanup-runtime retry")

		// Explicit Untrack closes the graph again and purges the repository; the
		// pending restore retry must see the closing/deleted graph and drop out
		// instead of resurrecting metadata.
		out, err := f.lc.Untrack(ctx, root)
		if err != nil {
			require.ErrorIs(t, err, ErrRepositoryCleanupPending)
		}
		if out.Pending {
			finishRepositoryCleanup(t, f.lc, "retry-superseded")
		}
		assert.Nil(t, f.mi.GetMetadata("retry-superseded"))
		assert.Nil(t, f.mi.GetIndexer("retry-superseded"))
		rt.mu.Lock()
		_, stillQueued := rt.pendingRestores["retry-superseded"]
		rt.mu.Unlock()
		assert.False(t, stillQueued, "superseded restore retry must be cleared once graph is untracked")
	})
}
