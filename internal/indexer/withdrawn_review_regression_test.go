//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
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
	finish, err := cleanupHooks{l: f.lc}.BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
	require.NoError(t, err)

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
	finish()

	// While the cleanup entry is still pending (retryable), unscoped serving
	// reads must keep hiding auto-refuse.
	serving := f.store.WithWithdrawnFilter()
	require.True(t, f.store.IsRepoWithdrawn("auto-refuse"))
	require.Empty(t, serving.GetRepoNodes("auto-refuse"), "retryable cleanup must keep repo hidden")

	// Resume hits refuseAutomaticCleanup (checkout is intended/retained), deletes
	// the cleanup journal entry, and confirms the rollback with no retry pending.
	require.NoError(t, f.lc.rec.Resume(ctx))

	_, exists, err := f.catalog.GetCleanupEntry(ctx, cleanupID)
	require.NoError(t, err)
	require.False(t, exists, "refuseAutomaticCleanup must clear the cleanup journal entry")

	// Confirmed rollback with no retry pending: withdrawal must be released and
	// unscoped serving reads must see the intact repository again.
	assert.False(t, f.store.IsRepoWithdrawn("auto-refuse"),
		"confirmed rollback with no retry pending must release withdrawal")
	assert.NotNil(t, serving.GetNode("auto-refuse/main.go::KeptSymbol"),
		"unscoped serving reads must see repository again after cleanup refusal")
	assert.NotEmpty(t, serving.GetRepoNodes("auto-refuse"))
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

	// Subcase 1: AbandonPendingUntrack directly releases the unpurged hold when
	// the removal is given up with no retry pending.
	require.True(t, f.mi.AbandonPendingUntrack("src"))
	assert.False(t, f.store.IsRepoWithdrawn("src"),
		"AbandonPendingUntrack after bare-owner rejection must release withdrawal")
	assert.NotNil(t, serving.GetNode("src:legacy"),
		"unscoped serving reads must see src again after AbandonPendingUntrack")

	// Subcase 2: Re-attempt purge during the same bare-owner transfer, then
	// confirm reconciler refusal (refuseAutomaticCleanup -> CancelGraphCleanup)
	// also releases the withdrawal hold when no retry remains.
	_, _, purgeErr = f.mi.purgeRepoChecked(ctx, "src", nil)
	require.ErrorIs(t, purgeErr, store_sqlite.ErrCatalogStaleGuard)
	require.True(t, f.store.IsRepoWithdrawn("src"), "retried pending untrack during transfer must hide repo while retryable")
	require.Nil(t, serving.GetNode("src:legacy"))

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

	// Resume hits refuseAutomaticCleanup -> CancelGraphCleanup -> releases the
	// restored withdrawal even with no runtime.states entry.
	require.NoError(t, f.lc.rec.Resume(ctx))
	_, exists, err := f.catalog.GetCleanupEntry(ctx, cleanupID)
	require.NoError(t, err)
	require.False(t, exists)
	assert.False(t, f.store.IsRepoWithdrawn("auto-restart"),
		"restart refusal must release withdrawal restored by restoreRepositoryAdmissions")
	assert.NotNil(t, serving.GetNode("auto-restart/main.go::RestartKept"),
		"unscoped serving reads must see auto-restart again after restart refusal")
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
