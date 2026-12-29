//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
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
		}, 10*time.Second, 20*time.Millisecond, "cleanup runtime must retry failed abandoned-repo restore")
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
		}, 10*time.Second, 15*time.Millisecond, "failed restore must be queued for cleanup-runtime retry")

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

// TestDaemonRepublishesReopenedGraphWithoutRestart verifies that when an
// unpurged automatic cleanup is refused/abandoned and the dedicated graph is
// reopened in DedicatedGraphReady (active_generation_id=0), the running daemon's
// InitialBasePublisher automatically republishes a new committed base without
// a restart and without a manual PublishRepo call.
func TestDaemonRepublishesReopenedGraphWithoutRestart(t *testing.T) {
	t.Run("recovers_and_republishes_via_daemon_publisher", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("daemon-repub-recover")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))

		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Positive(t, dg.ActiveGenerationID)
		gen1 := dg.ActiveGenerationID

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_daemon_repub_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+reg.Prefix+`' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated interruption before base purge'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated interruption before base purge")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_daemon_repub_abort`)
		require.NoError(t, err)

		// Refuse cleanup -> reopens graph as Ready with ActiveGenerationID=0,
		// then ReconcileFamily recovers checkout Unavailable -> Ready.
		require.NoError(t, f.lc.rec.Resume(ctx))
		_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)

		// WITHOUT calling PublishRepo manually, the daemon publisher must
		// automatically republish and adopt a new committed base generation.
		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			return gErr == nil && ok && g.State == store_sqlite.DedicatedGraphReady && g.ActiveGenerationID > gen1
		}, 15*time.Second, 25*time.Millisecond,
			"running daemon must automatically republish reopened dedicated graph without manual PublishRepo or restart")

		dg, found, err = f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		pub, pubFound, err := f.catalog.DedicatedBasePublication(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, pubFound)
		assert.Equal(t, "adopted", pub.AttemptState)
		assert.Equal(t, dg.ActiveGenerationID, pub.Claim.GenerationID)
	})

	t.Run("runtime_resume_refusal_reconciles_and_republishes_without_manual_calls", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("daemon-repub-runtime")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))

		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Positive(t, dg.ActiveGenerationID)
		gen1 := dg.ActiveGenerationID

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

		// Signal the background cleanup runtime: NO manual Resume, NO manual
		// ReconcileFamily, NO manual PublishRepo.
		finish()

		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			if gErr != nil || !ok || g.State != store_sqlite.DedicatedGraphReady || g.ActiveGenerationID <= gen1 {
				return false
			}
			co, coOK, coErr := f.catalog.GetCheckout(ctx, checkout.CheckoutID)
			return coErr == nil && coOK && co.State == store_sqlite.CheckoutStateReady
		}, 15*time.Second, 25*time.Millisecond,
			"background cleanup runtime must automatically refuse, recover, and republish without manual calls or restart")
	})

	t.Run("reopen_while_checkout_already_ready_republishes_automatically", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("daemon-repub-ready")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))

		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Positive(t, dg.ActiveGenerationID)
		gen1 := dg.ActiveGenerationID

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

		// Cancel cleanup directly while owner checkout is still CheckoutStateReady
		// (no journal entry pending). Must reopen and republish automatically.
		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))

		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			return gErr == nil && ok && g.State == store_sqlite.DedicatedGraphReady && g.ActiveGenerationID > gen1
		}, 15*time.Second, 25*time.Millisecond,
			"reopening a graph whose owner checkout is already Ready must automatically republish")
	})

	t.Run("rewithdrawal_blocks_reopened_republish", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("daemon-repub-rewithdraw")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		// Publish initial base synchronously while publisher queue is still held
		// (not yet draining), so we can deterministically queue a reopen republish
		// request and then immediately withdraw before the worker runs it.
		publisher := startupPublisher(t, f)
		initial := publisher.PublishRepo(ctx, reg.Prefix)
		require.NoError(t, initial.Err)
		require.Positive(t, initial.GenerationID)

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

		// Reopen queues RequestBase onto publisher (still held before BeginDraining).
		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		require.Positive(t, publisher.Pending(), "reopen must have queued a republish request")

		// Immediately start a newer withdrawal (Untrack) while holding a reader pin
		// so the graph stays DedicatedGraphClosing when the publisher drains.
		pin := f.lc.ViewLeases().AcquireBaseCorpus(reg.Prefix)
		require.True(t, pin.OwnerPinned())
		out, err := f.lc.Untrack(ctx, root)
		if err != nil {
			require.ErrorIs(t, err, ErrRepositoryCleanupPending)
		}
		require.True(t, out.Pending)

		// Now release the publisher queue: the queued reopen republish MUST skip
		// and NEVER publish a generation for the newly withdrawn graph.
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))
		outcomes := publisher.Outcomes()
		require.NotEmpty(t, outcomes)
		last := outcomes[len(outcomes)-1]
		assert.Zero(t, last.GenerationID, "withdrawn graph must never publish a generation")
		assert.NotEmpty(t, last.Skipped, "queued reopen republish must skip once a newer withdrawal closed the graph")

		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, store_sqlite.DedicatedGraphClosing, dg.State)
		assert.Zero(t, dg.ActiveGenerationID)

		pin.Release()
		finishRepositoryCleanup(t, f.lc, reg.Prefix)
	})

	t.Run("advance_trigger_forgets_accepted_commit_across_reopen", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("daemon-repub-trigger")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		trigger := publisher.AdvanceTrigger()
		require.NotNil(t, trigger)

		checkout := f.checkoutOf(reg.Prefix)
		require.NotEmpty(t, checkout.HeadCommit)
		trigger.HeadChanged(reg.Prefix, root, checkout.HeadCommit)
		require.NoError(t, publisher.Wait(ctx))

		trigger.mu.Lock()
		acceptedBefore := trigger.accepted[reg.Prefix]
		trigger.mu.Unlock()
		require.Equal(t, checkout.HeadCommit, acceptedBefore)

		// Withdraw & reopen: trigger must clear accepted[prefix] so the same
		// commit is not later dropped as an already-published repeat.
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

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		trigger.mu.Lock()
		acceptedAfter := trigger.accepted[reg.Prefix]
		trigger.mu.Unlock()
		assert.Empty(t, acceptedAfter, "withdrawal/reopen must clear trigger's memoized accepted commit")
	})
}

// TestAbandonedRepoRestoreBackoffSchedule verifies the exponential backoff
// helper's exact doubling sequence, cap, overflow immunity, and workStatus
// separation between cleanup states and backed-off/paused restores.
func TestAbandonedRepoRestoreBackoffSchedule(t *testing.T) {
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for i, expected := range want {
		got := abandonedRepoRestoreBackoff(0, 0, i+1)
		assert.Equal(t, expected, got, "failure %d backoff mismatch", i+1)
	}
	assert.Equal(t, time.Second, abandonedRepoRestoreBackoff(0, 0, 0))
	assert.Equal(t, 60*time.Second, abandonedRepoRestoreBackoff(time.Second, 60*time.Second, 1_000_000))
	assert.Equal(t, 5*time.Second, abandonedRepoRestoreBackoff(5*time.Second, 2*time.Second, 3))

	now := time.Now()
	rt := &repositoryCleanupRuntime{
		pendingRestores: map[string]abandonedRepoRestore{
			"paused": {pausedMissingDir: true},
			"future": {failures: 2, nextRetry: now.Add(4 * time.Second)},
		},
	}
	notHeld := func(string) bool { return false }
	cleanupReady, restoreDue, reopenedReady, wait := rt.workStatus(notHeld, now)
	assert.False(t, cleanupReady, "restore-only runtime must not report cleanupReady (no unnecessary rec.Resume)")
	assert.False(t, restoreDue, "future backoff must not be due early")
	assert.False(t, reopenedReady, "no reopened families recorded")
	assert.Equal(t, 4*time.Second, wait)

	cleanupReady, restoreDue, reopenedReady, wait = rt.workStatus(notHeld, now.Add(4*time.Second))
	assert.False(t, cleanupReady)
	assert.True(t, restoreDue, "restore must become due once nextRetry is reached")
	assert.False(t, reopenedReady)
	assert.Zero(t, wait)

	delete(rt.pendingRestores, "future")
	cleanupReady, restoreDue, reopenedReady, wait = rt.workStatus(notHeld, now.Add(time.Hour))
	assert.False(t, cleanupReady)
	assert.False(t, restoreDue, "paused missing-dir restore must never become due on timer")
	assert.False(t, reopenedReady)
	assert.Zero(t, wait)

	rt.reopenedFamilies = map[string]struct{}{"fam-1": {}}
	cleanupReady, restoreDue, reopenedReady, wait = rt.workStatus(notHeld, now.Add(time.Hour))
	assert.False(t, cleanupReady)
	assert.False(t, restoreDue)
	assert.True(t, reopenedReady, "ready reopened family must wake cleanup loop even when no cleanup or restore is due")
	assert.Zero(t, wait)
}

// TestRefusalRestoreExponentialBackoffAndMissingDir verifies that:
//  1. Transient ReconcileRepoCtx errors back off exponentially instead of
//     spinning every 1s (and log at most one warning per attempt without
//     running unrelated journal resumes),
//  2. A missing checkout directory pauses retries instead of looping forever,
//     and recovers cleanly once the directory returns and becomes Ready again,
//  3. Shutdown cleanly interrupts any pending backoff timer without blocking.
func TestRefusalRestoreExponentialBackoffAndMissingDir(t *testing.T) {
	t.Run("exponential_backoff_and_single_warning_per_attempt", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		f := newLifecycleFixture(t, zap.New(core))
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 30 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("backoff-restore")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "backoff-restore"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("backoff-restore")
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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_backoff_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'backoff-restore' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_backoff_abort`)
		require.NoError(t, err)

		var (
			tsMu       sync.Mutex
			timestamps []time.Time
		)
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			tsMu.Lock()
			timestamps = append(timestamps, time.Now())
			n := len(timestamps)
			tsMu.Unlock()
			if n <= 4 {
				return context.DeadlineExceeded
			}
			return next()
		}

		require.NoError(t, f.lc.rec.Resume(ctx))

		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("backoff-restore") != nil && f.mi.GetIndexer("backoff-restore") != nil
		}, 10*time.Second, 20*time.Millisecond, "backed-off restore must eventually succeed")

		tsMu.Lock()
		ts := append([]time.Time(nil), timestamps...)
		tsMu.Unlock()
		require.GreaterOrEqual(t, len(ts), 5)
		// Expected gaps with 30ms base: 30ms, 60ms, 120ms, 240ms.
		// Verify backoff reflects exponential doubling using deterministic lower bounds.
		gap0 := ts[1].Sub(ts[0])
		gap2 := ts[3].Sub(ts[2])
		gap3 := ts[4].Sub(ts[3])
		assert.GreaterOrEqual(t, gap0, 20*time.Millisecond, "first retry must wait at least base backoff")
		assert.GreaterOrEqual(t, gap2, 80*time.Millisecond, "third retry backoff must reflect exponential doubling")
		assert.GreaterOrEqual(t, gap3, 150*time.Millisecond, "fourth retry backoff must reflect exponential doubling")
		assert.Empty(t, logs.FilterMessage("repository cleanup remains pending").All(),
			"restore retry failures must not log duplicate 'repository cleanup remains pending' warnings")
	})

	t.Run("missing_checkout_directory_pauses_retries_and_recovers_when_ready", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		f := newLifecycleFixture(t, zap.New(core))
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("missing-dir-restore")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))
		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		gen1 := dg.ActiveGenerationID
		require.Positive(t, gen1)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_missing_dir_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+reg.Prefix+`' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_missing_dir_abort`)
		require.NoError(t, err)

		// Move the checkout directory aside so real ReconcileRepoCtx hits fs.ErrNotExist.
		backupRoot := root + ".gone"
		require.NoError(t, os.Rename(root, backupRoot))
		t.Cleanup(func() {
			if _, err := os.Stat(backupRoot); err == nil {
				_ = os.Rename(backupRoot, root)
			}
		})

		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			attempts.Add(1)
			return next()
		}

		restoreWarnCount := func() int {
			return logs.FilterMessage("checkout lifecycle: restore repository tracking after cleanup refusal failed").Len() +
				logs.FilterMessage("checkout lifecycle: deferring repository tracking restore while checkout directory is absent").Len()
		}

		require.NoError(t, f.lc.rec.Resume(ctx))
		require.Equal(t, int32(1), attempts.Load(), "initial restore attempt must observe missing directory")
		warnCountAfterInitial := restoreWarnCount()
		require.Equal(t, 1, warnCountAfterInitial, "missing checkout directory must emit exactly one deferring warning")

		// Wait multiple retry intervals (250ms >> 20ms) and prove no retry spin occurs.
		time.Sleep(250 * time.Millisecond)
		assert.Equal(t, int32(1), attempts.Load(), "missing checkout directory must pause retries instead of spinning")
		assert.Equal(t, warnCountAfterInitial, restoreWarnCount(), "missing checkout directory must not keep emitting warnings")

		// Restore the directory on disk and run ReconcileFamily: checkout recovers
		// to Ready, restores MultiIndexer tracking, and republishes the base.
		require.NoError(t, os.Rename(backupRoot, root))
		_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)

		assert.NotNil(t, f.mi.GetMetadata(reg.Prefix), "recovering checkout must restore MultiIndexer metadata")
		assert.NotNil(t, f.mi.GetIndexer(reg.Prefix), "recovering checkout must restore per-repo Indexer")
		assert.True(t, f.watcher.isAttached(reg.Prefix), "recovering checkout must reattach watcher")
		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			return gErr == nil && ok && g.State == store_sqlite.DedicatedGraphReady && g.ActiveGenerationID > gen1
		}, 15*time.Second, 25*time.Millisecond,
			"recovering checkout after missing directory must also republish committed base")
	})

	t.Run("backoff_caps_at_max_interval", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		f.lc.abandonedRepoRestoreMaxBackoff = 60 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("backoff-cap")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "backoff-cap"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("backoff-cap")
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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_cap_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'backoff-cap' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_cap_abort`)
		require.NoError(t, err)

		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			if attempts.Add(1) <= 5 {
				return context.DeadlineExceeded
			}
			return next()
		}

		start := time.Now()
		require.NoError(t, f.lc.rec.Resume(ctx))
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("backoff-cap") != nil && f.mi.GetIndexer("backoff-cap") != nil
		}, 10*time.Second, 20*time.Millisecond)
		elapsed := time.Since(start)
		// Expected total backoff for 5 failures (20+40+60+60+60 = 240ms), whereas
		// uncapped doubling would be 20+40+80+160+320 = 620ms.
		assert.GreaterOrEqual(t, elapsed, 180*time.Millisecond, "backoff must respect capped schedule")
		assert.Equal(t, int32(6), attempts.Load())
	})

	t.Run("missing_dir_mid_backoff_pauses_and_recovers_when_returned", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		f := newLifecycleFixture(t, zap.New(core))
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("mid-backoff-missing")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "mid-backoff-missing"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("mid-backoff-missing")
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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_mid_missing_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'mid-backoff-missing' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_mid_missing_abort`)
		require.NoError(t, err)

		backupRoot := root + ".gone"
		t.Cleanup(func() {
			if _, err := os.Stat(backupRoot); err == nil {
				_ = os.Rename(backupRoot, root)
			}
		})

		// Attempt 1 fails transiently; then the directory actually vanishes on
		// disk before attempt 2, so real ReconcileRepoCtx returns fs.ErrNotExist
		// mid-backoff and transitions the entry to pausedMissingDir.
		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			if attempts.Add(1) == 1 {
				if err := os.Rename(root, backupRoot); err != nil {
					return err
				}
				return context.DeadlineExceeded
			}
			return next()
		}

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))

		require.Eventually(t, func() bool {
			rt.mu.Lock()
			item, ok := rt.pendingRestores["mid-backoff-missing"]
			rt.mu.Unlock()
			return ok && item.pausedMissingDir
		}, 10*time.Second, 15*time.Millisecond, "mid-backoff real ErrNotExist must transition restore entry to pausedMissingDir")

		restoreWarnCount := func() int {
			return logs.FilterMessage("checkout lifecycle: restore repository tracking after cleanup refusal failed").Len() +
				logs.FilterMessage("checkout lifecycle: deferring repository tracking restore while checkout directory is absent").Len()
		}
		warnsAtPause := restoreWarnCount()
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, int32(2), attempts.Load(), "paused entry must not spin after mid-backoff ErrNotExist")
		assert.Equal(t, warnsAtPause, restoreWarnCount(), "paused entry must not emit further warnings")

		// Restore directory on disk and reconcile: tracking recovers cleanly.
		require.NoError(t, os.Rename(backupRoot, root))
		_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("mid-backoff-missing") != nil && f.mi.GetIndexer("mid-backoff-missing") != nil
		}, 10*time.Second, 20*time.Millisecond, "ReconcileFamily after directory returns must restore tracking")
	})

	t.Run("paused_missing_dir_resumes_on_ready_confirmed_reconcile", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("ready-confirmed-resume")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "ready-confirmed-resume"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("ready-confirmed-resume")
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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_ready_resume_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'ready-confirmed-resume' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_ready_resume_abort`)
		require.NoError(t, err)

		backupRoot := root + ".gone"
		require.NoError(t, os.Rename(root, backupRoot))
		t.Cleanup(func() {
			if _, statErr := os.Stat(backupRoot); statErr == nil {
				_ = os.Rename(backupRoot, root)
			}
		})

		// Attempt 1 hits real fs.ErrNotExist on the absent checkout root, parking
		// the restore with pausedMissingDir=true (no timer armed). Restore root
		// immediately afterwards and exercise applyCoordinators with an
		// ActionReadyConfirmed Ready report (checkout stays CheckoutStateReady).
		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			attempts.Add(1)
			return next()
		}
		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		require.Equal(t, int32(1), attempts.Load())
		require.True(t, f.lc.hasPausedAbandonedRepoRestore(), "paused restore counter must reflect parked entry")
		time.Sleep(150 * time.Millisecond)
		assert.Equal(t, int32(1), attempts.Load(), "paused missing-dir restore must stay idle")

		require.NoError(t, os.Rename(backupRoot, root))
		f.lc.applyCoordinators(ctx, reconcile.FamilyReport{
			FamilyID:       checkout.FamilyID,
			PrimaryGraphID: reg.GraphID,
			Checkouts: []reconcile.CheckoutReport{{
				CheckoutID: checkout.CheckoutID,
				Durable:    true,
				State:      store_sqlite.CheckoutStateReady,
				Action:     reconcile.ActionReadyConfirmed,
			}},
		})
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("ready-confirmed-resume") != nil && f.mi.GetIndexer("ready-confirmed-resume") != nil
		}, 10*time.Second, 20*time.Millisecond, "ActionReadyConfirmed must resume paused missing-dir restore")
		assert.Equal(t, int32(2), attempts.Load())
		assert.False(t, f.lc.hasPausedAbandonedRepoRestore(), "paused restore counter must return to zero once resumed")
	})

	t.Run("shutdown_interrupts_pending_backoff_cleanly", func(t *testing.T) {
		f := newLifecycleFixture(t)
		f.lc.repositoryCleanupRetryInterval = 30 * time.Second
		ctx := context.Background()

		root := f.gitRepo("backoff-shutdown")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "backoff-shutdown"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_shutdown_backoff_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'backoff-shutdown' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_shutdown_backoff_abort`)
		require.NoError(t, err)

		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, _ func() error) error {
			return context.DeadlineExceeded
		}
		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))

		rt.mu.Lock()
		_, queued := rt.pendingRestores["backoff-shutdown"]
		rt.mu.Unlock()
		require.True(t, queued, "restore must be queued on 30s backoff timer")

		// Close must interrupt the 30s timer immediately and join cleanly.
		done := make(chan struct{})
		go func() {
			f.close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("lifecycle Close stalled waiting on 30s pending restore backoff timer")
		}
		select {
		case <-rt.done:
		default:
			t.Fatal("cleanup runtime goroutine must have exited on Close")
		}
	})
}

// TestRound7ReviewRegressions covers the Round-7 review findings:
//  1. Failed and missing-dir restores triggered from finalizeRepositoryCleanupState
//     are queued even while the finalized cleanup state is still in runtime.states.
//  2. Cancelling the caller's request context during refusal/Untrack restore still
//     hands off the restore to the cleanup runtime (while shutdown stops it).
//  3. An inner fs.ErrNotExist when the checkout root directory still exists retries
//     with backoff instead of parking as a missing checkout directory.
//  4. A dedicated linked worktree in a family without a primary graph resumes its
//     paused missing-dir restore on Ready reconciliation.
//  5. recordReopenedFamily wakes the cleanup loop so refusals triggered outside
//     runRepositoryCleanup recover and republish without an external reconcile.
//  6. With the janitor disabled, a parked missing-dir restore still recovers once
//     the directory returns via CheckoutLifecycle's own family retry timer.
func TestRound7ReviewRegressions(t *testing.T) {
	t.Run("finalize_path_queues_failed_and_missing_dir_restore", func(t *testing.T) {
		for _, missingDir := range []bool{false, true} {
			name := "transient_failure"
			if missingDir {
				name = "missing_dir"
			}
			t.Run(name, func(t *testing.T) {
				f := newLifecycleFixture(t)
				t.Cleanup(f.close)
				f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
				ctx := context.Background()

				prefix := "finalize-" + name
				root := f.gitRepo(prefix)
				reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: prefix}, TrackSourceCLI)
				require.NoError(t, err)
				require.NoError(t, reg.CatalogErr)

				checkout := f.checkoutOf(prefix)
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

				// Abort purge after MultiIndexer evicts repo metadata so abandonment
				// must restore tracking through restoreAbandonedRepoTracking.
				db, err := sql.Open("sqlite", f.store.Path())
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				_, err = db.ExecContext(ctx, `CREATE TRIGGER test_finalize_restore_abort
					BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+prefix+`' AND OLD.view_gen = 0
					BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
				require.NoError(t, err)
				require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
				_, err = db.ExecContext(ctx, `DROP TRIGGER test_finalize_restore_abort`)
				require.NoError(t, err)
				require.Nil(t, f.mi.GetMetadata(prefix))

				// Clear the journal entry so finalizeRepositoryCleanupState takes its
				// abandonUnpurgedCleanupStateLocked branch while st is still in rt.states.
				require.NoError(t, f.catalog.DeleteCleanupEntry(ctx, cleanupID))

				backupRoot := root + ".gone"
				if missingDir {
					require.NoError(t, os.Rename(root, backupRoot))
					t.Cleanup(func() {
						if _, statErr := os.Stat(backupRoot); statErr == nil {
							_ = os.Rename(backupRoot, root)
						}
					})
				}

				var attempts atomic.Int32
				f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
					n := attempts.Add(1)
					if !missingDir && n == 1 {
						return context.DeadlineExceeded
					}
					return next()
				}

				// Close attemptDone without waking the background worker, then invoke
				// finalizeRepositoryCleanups directly to exercise the exact finalize path.
				st.attemptOnce.Do(func() { close(st.attemptDone) })
				pending, err := f.lc.finalizeRepositoryCleanups(ctx, prefix)
				require.NoError(t, err)
				require.False(t, pending)

				if missingDir {
					rt.mu.Lock()
					item, queued := rt.pendingRestores[prefix]
					rt.mu.Unlock()
					require.True(t, queued, "finalize path must queue missing-dir restore even while finalized state is still in runtime.states")
					assert.True(t, item.pausedMissingDir)

					require.NoError(t, os.Rename(backupRoot, root))
					_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
					require.NoError(t, err)
					require.Eventually(t, func() bool {
						return f.mi.GetMetadata(prefix) != nil && f.mi.GetIndexer(prefix) != nil
					}, 10*time.Second, 20*time.Millisecond)
					return
				}

				require.Eventually(t, func() bool {
					return f.mi.GetMetadata(prefix) != nil && f.mi.GetIndexer(prefix) != nil
				}, 10*time.Second, 20*time.Millisecond,
					"finalize path must queue failed restore for retry even while finalized state is still in runtime.states")
				assert.GreaterOrEqual(t, attempts.Load(), int32(2))
			})
		}
	})

	t.Run("cancelled_caller_context_still_queues_restore_on_runtime", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("cancelled-caller-ctx")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "cancelled-caller-ctx"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_cancelled_ctx_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'cancelled-caller-ctx' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_cancelled_ctx_abort`)
		require.NoError(t, err)
		require.Nil(t, f.mi.GetMetadata("cancelled-caller-ctx"))

		reqCtx, cancelReq := context.WithCancel(ctx)
		var attempts atomic.Int32
		var retryCtxErr atomic.Pointer[error]
		f.lc.restoreAbandonedRepoHook = func(hCtx context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			if attempts.Add(1) == 1 {
				cancelReq()
				return hCtx.Err()
			}
			if err := hCtx.Err(); err != nil {
				retryCtxErr.CompareAndSwap(nil, &err)
			}
			return next()
		}

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(reqCtx, reg.GraphID))
		require.ErrorIs(t, reqCtx.Err(), context.Canceled)

		require.Eventually(t, func() bool {
			if retryCtxErr.Load() != nil {
				return true
			}
			return f.mi.GetMetadata("cancelled-caller-ctx") != nil && f.mi.GetIndexer("cancelled-caller-ctx") != nil
		}, 10*time.Second, 20*time.Millisecond,
			"cancelled caller context must still hand off restore to the cleanup runtime")
		if gotErr := retryCtxErr.Load(); gotErr != nil {
			require.NoError(t, *gotErr, "runtime retry must run on runtime's context, not cancelled caller context")
		}
		require.NotNil(t, f.mi.GetMetadata("cancelled-caller-ctx"))
		require.NotNil(t, f.mi.GetIndexer("cancelled-caller-ctx"))
		assert.GreaterOrEqual(t, attempts.Load(), int32(2))

		// Verify shutdown still prevents queueing after Close.
		f.lc.cancelRepositoryCleanup()
		scheduled := f.lc.scheduleAbandonedRepoRestore(store_sqlite.RepositoryCleanupIdentity{
			GraphID:    reg.GraphID,
			RepoPrefix: "cancelled-caller-ctx",
			RootPath:   root,
		}, &RepoMetadata{RootPath: root}, 0, false)
		assert.False(t, scheduled, "runtime.closed must prevent queueing restores during shutdown")
	})

	t.Run("inner_not_exist_error_does_not_park_when_checkout_root_exists", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		root := f.gitRepo("inner-enoent")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "inner-enoent"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_inner_enoent_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'inner-enoent' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_inner_enoent_abort`)
		require.NoError(t, err)

		// Checkout root STILL exists on disk, while attempt 1 returns a wrapped
		// fs.ErrNotExist (e.g. a concurrently deleted inner file). It must retry
		// with backoff rather than parking as a missing checkout directory.
		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			if attempts.Add(1) == 1 {
				return fmt.Errorf("inner file vanished mid-walk: %w", fs.ErrNotExist)
			}
			return next()
		}

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("inner-enoent") != nil && f.mi.GetIndexer("inner-enoent") != nil
		}, 10*time.Second, 20*time.Millisecond,
			"wrapped fs.ErrNotExist with existing checkout root must retry instead of parking")
		assert.GreaterOrEqual(t, attempts.Load(), int32(2))
		assert.False(t, f.lc.hasPausedAbandonedRepoRestore())
	})

	t.Run("dedicated_worktree_without_primary_graph_resumes_paused_restore", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		mainRoot := f.gitRepo("no-primary-main")
		wtRoot := f.worktreeOf(mainRoot, "no-primary-wt")
		// Register main first (primary), then linked worktree as a dedicated
		// non-primary checkout, then untrack main so the family has no primary
		// dedicated graph (report.PrimaryGraphID == "") while wt remains dedicated.
		mainReg, err := f.lc.Register(ctx, config.RepoEntry{Path: mainRoot, Name: "no-primary-main"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, mainReg.CatalogErr)
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: wtRoot, Name: "no-primary-wt"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		untrackOut, err := f.lc.Untrack(ctx, mainRoot)
		if err != nil {
			require.ErrorIs(t, err, ErrRepositoryCleanupPending)
		}
		if untrackOut.Pending {
			finishRepositoryCleanup(t, f.lc, "no-primary-main")
		}

		dg := f.familyOf("no-primary-wt")
		require.False(t, dg.IsPrimaryBase, "dedicated linked worktree must remain non-primary after primary is untracked")
		checkout := f.checkoutOf("no-primary-wt")
		require.Equal(t, store_sqlite.CheckoutStateReady, checkout.State)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_no_primary_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'no-primary-wt' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_no_primary_abort`)
		require.NoError(t, err)

		// Move wtRoot aside during attempt 1 so real os.Stat sees fs.ErrNotExist
		// and parks the restore as pausedMissingDir.
		backupWT := wtRoot + ".gone"
		require.NoError(t, os.Rename(wtRoot, backupWT))
		t.Cleanup(func() {
			if _, statErr := os.Stat(backupWT); statErr == nil {
				_ = os.Rename(backupWT, wtRoot)
			}
		})

		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			attempts.Add(1)
			return next()
		}
		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		require.Equal(t, int32(1), attempts.Load())

		// Restore wtRoot on disk and first verify ReconcileFamily confirms
		// report.PrimaryGraphID == "" for this dedicated-worktree-only family.
		require.NoError(t, os.Rename(backupWT, wtRoot))
		// Pin the exact applyCoordinators ActionReadyConfirmed branch (without
		// going through recoverCheckout) by ensuring the paused entry is present
		// and invoking applyCoordinators with PrimaryGraphID == "" and State == Ready.
		require.True(t, f.lc.hasPausedAbandonedRepoRestore(), "paused restore counter must be non-zero while parked")
		f.lc.applyCoordinators(ctx, reconcile.FamilyReport{
			FamilyID:       checkout.FamilyID,
			PrimaryGraphID: "",
			Checkouts: []reconcile.CheckoutReport{{
				CheckoutID: checkout.CheckoutID,
				Durable:    true,
				State:      store_sqlite.CheckoutStateReady,
				Action:     reconcile.ActionReadyConfirmed,
			}},
		})

		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("no-primary-wt") != nil && f.mi.GetIndexer("no-primary-wt") != nil
		}, 10*time.Second, 20*time.Millisecond,
			"dedicated worktree in a family without a primary graph must resume paused restore on Ready reconcile")
		assert.False(t, f.lc.hasPausedAbandonedRepoRestore(), "paused restore counter must drop to zero once resumed")

		report, err := f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)
		require.Empty(t, report.PrimaryGraphID, "family must have no primary graph")
	})

	t.Run("out_of_loop_refusal_wakes_cleanup_loop_to_reconcile_and_republish", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("out-of-loop-wake")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))
		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		gen1 := dg.ActiveGenerationID
		require.Positive(t, gen1)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_out_of_loop_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+reg.Prefix+`' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_out_of_loop_abort`)
		require.NoError(t, err)

		// Trigger refusal OUTSIDE runRepositoryCleanup via rec.Resume without
		// calling ReconcileFamily or PublishRepo manually.
		require.NoError(t, f.lc.rec.Resume(ctx))

		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			if gErr != nil || !ok || g.State != store_sqlite.DedicatedGraphReady || g.ActiveGenerationID <= gen1 {
				return false
			}
			co, coOK, coErr := f.catalog.GetCheckout(ctx, checkout.CheckoutID)
			return coErr == nil && coOK && co.State == store_sqlite.CheckoutStateReady
		}, 15*time.Second, 25*time.Millisecond,
			"out-of-loop refusal must wake cleanup loop to reconcile and republish without an external reconcile")
	})

	t.Run("missing_dir_recovers_without_janitor_via_family_retry", func(t *testing.T) {
		dir := t.TempDir()
		store, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		cfgPath := filepath.Join(dir, "config.yaml")
		gc := &config.GlobalConfig{}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { _ = mi.Close(context.Background()) })

		watcher := newFakeWatcher()
		lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{
			MultiIndexer:  mi,
			ConfigManager: cm,
			Graph:         store,
			Logger:        zap.NewNop(),
			Reconcile: reconcile.Config{
				AvailabilityGrace: time.Second,
				RemovalGrace:      time.Second,
			},
			Clock: time.Now,
		})
		require.NoError(t, err)
		lc.SetWatcherSource(func() RepoWatcher { return watcher })
		lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		t.Cleanup(func() { _ = lc.Close() })

		ctx := context.Background()
		root := filepath.Join(dir, "no-janitor-missing")
		require.NoError(t, os.MkdirAll(root, 0o755))
		runGit(t, root, "init", "-q", "-b", "main")
		runGit(t, root, "config", "user.email", "test@example.com")
		runGit(t, root, "config", "user.name", "Test")
		runGit(t, root, "config", "commit.gpgsign", "false")
		writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc Main() {}\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-q", "-m", "init")

		reg, err := lc.Register(ctx, config.RepoEntry{Path: root, Name: "no-janitor-missing"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		dg, found, err := store.Catalog().GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		checkout, found, err := store.Catalog().GetCheckout(ctx, dg.OwnerCheckoutID)
		require.NoError(t, err)
		require.True(t, found)

		finish, err := cleanupHooks{l: lc}.BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
		require.NoError(t, err)
		defer finish()

		lc.repositoryCleanupMu.Lock()
		rt := lc.repositoryCleanup
		lc.repositoryCleanupMu.Unlock()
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

		db, err := sql.Open("sqlite", store.Path())
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_no_janitor_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'no-janitor-missing' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_no_janitor_abort`)
		require.NoError(t, err)

		backupRoot := root + ".gone"
		require.NoError(t, os.Rename(root, backupRoot))
		t.Cleanup(func() {
			if _, statErr := os.Stat(backupRoot); statErr == nil {
				_ = os.Rename(backupRoot, root)
			}
		})

		// Refuse out of loop with no janitor running: parked restore must still
		// trigger family reconciliation, which arms CheckoutLifecycle's familyRetry timer.
		require.NoError(t, cleanupHooks{l: lc}.CancelGraphCleanup(ctx, reg.GraphID))

		require.Eventually(t, func() bool {
			lc.retryMu.Lock()
			_, armed := lc.familyRetries[checkout.FamilyID]
			lc.retryMu.Unlock()
			return armed
		}, 10*time.Second, 20*time.Millisecond,
			"parked missing-dir restore must arm CheckoutLifecycle's own family retry timer even with janitor disabled")

		// Bring directory back on disk; WITHOUT calling ReconcileFamily or Sweep,
		// CheckoutLifecycle's family retry timer must recover checkout & tracking.
		require.NoError(t, os.Rename(backupRoot, root))
		require.Eventually(t, func() bool {
			return mi.GetMetadata("no-janitor-missing") != nil &&
				mi.GetIndexer("no-janitor-missing") != nil &&
				watcher.isAttached("no-janitor-missing")
		}, 10*time.Second, 25*time.Millisecond,
			"family retry timer must recover parked missing-dir restore automatically when directory returns")
	})

	t.Run("cancelled_caller_context_after_reconcile_still_republishes_base", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		installStartupPublisherRuntime(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		root := f.gitRepoWithDependent("cancelled-tail-repub")
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		publisher := startupPublisher(t, f)
		publisher.Schedule(reg.Prefix)
		publisher.BeginDraining()
		require.NoError(t, publisher.Wait(ctx))

		dg, found, err := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
		require.NoError(t, err)
		require.True(t, found)
		gen1 := dg.ActiveGenerationID
		require.Positive(t, gen1)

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_cancelled_tail_repub_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = '`+reg.Prefix+`' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_cancelled_tail_repub_abort`)
		require.NoError(t, err)
		require.Nil(t, f.mi.GetMetadata(reg.Prefix))

		reqCtx, cancelReq := context.WithCancel(ctx)
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			runErr := next()
			cancelReq()
			return runErr
		}

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(reqCtx, reg.GraphID))
		require.ErrorIs(t, reqCtx.Err(), context.Canceled)
		require.NotNil(t, f.mi.GetMetadata(reg.Prefix))
		require.NotNil(t, f.mi.GetIndexer(reg.Prefix))

		require.Eventually(t, func() bool {
			g, ok, gErr := f.catalog.GetDedicatedGraph(ctx, reg.GraphID)
			return gErr == nil && ok && g.State == store_sqlite.DedicatedGraphReady && g.ActiveGenerationID > gen1
		}, 3*time.Second, 25*time.Millisecond,
			"post-reconcile republish tail must fall back to cleanup runtime context when caller context ends")
	})

	t.Run("disjoint_missing_restore_root_stays_parked_when_catalog_root_ready", func(t *testing.T) {
		f := newLifecycleFixture(t)
		t.Cleanup(f.close)
		f.lc.repositoryCleanupRetryInterval = 20 * time.Millisecond
		ctx := context.Background()

		catalogRoot := f.gitRepo("disjoint-catalog-root")
		altRoot := filepath.Join(t.TempDir(), "disjoint-symlink-root")
		require.NoError(t, os.Symlink(catalogRoot, altRoot))
		reg, err := f.lc.Register(ctx, config.RepoEntry{Path: catalogRoot, Name: "disjoint-root"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, reg.CatalogErr)

		checkout := f.checkoutOf("disjoint-root")
		require.Equal(t, store_sqlite.CheckoutStateReady, checkout.State)

		// Point the live RepoMetadata root at altRoot so restoreRootPath prefers
		// meta.RootPath over the catalog checkout's RootPath when the two disagree.
		f.mi.mu.Lock()
		require.NotNil(t, f.mi.repos["disjoint-root"])
		f.mi.repos["disjoint-root"].RootPath = altRoot
		f.mi.mu.Unlock()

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
		_, err = db.ExecContext(ctx, `CREATE TRIGGER test_disjoint_root_abort
			BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'disjoint-root' AND OLD.view_gen = 0
			BEGIN SELECT RAISE(ABORT, 'simulated purge abort'); END`)
		require.NoError(t, err)
		require.ErrorContains(t, f.lc.releaseRepositoryGraph(ctx, reg.GraphID), "simulated purge abort")
		_, err = db.ExecContext(ctx, `DROP TRIGGER test_disjoint_root_abort`)
		require.NoError(t, err)
		require.Nil(t, f.mi.GetMetadata("disjoint-root"))

		// Remove altRoot while catalogRoot stays present and Ready on disk.
		backupAlt := altRoot + ".gone"
		require.NoError(t, os.Rename(altRoot, backupAlt))
		t.Cleanup(func() {
			if _, statErr := os.Stat(backupAlt); statErr == nil {
				_ = os.Rename(backupAlt, altRoot)
			}
		})

		var attempts atomic.Int32
		f.lc.restoreAbandonedRepoHook = func(_ context.Context, _ config.RepoEntry, _ map[string]int64, next func() error) error {
			attempts.Add(1)
			return next()
		}

		require.NoError(t, cleanupHooks{l: f.lc}.CancelGraphCleanup(ctx, reg.GraphID))
		require.True(t, f.lc.hasPausedAbandonedRepoRestore(), "missing meta.RootPath must park the restore")

		// Wait long enough for runRepositoryCleanup's reopenedFamilies pass and
		// run an explicit ReconcileFamily + prefix-lookup fallback check: while
		// altRoot is still missing, Ready catalogRoot must NOT unpark or spin.
		time.Sleep(150 * time.Millisecond)
		_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)
		f.lc.resumePausedAbandonedRepoRestore("disjoint-root")

		// Also exercise the item.identity.CheckoutID == "" prefix-lookup branch.
		rt.mu.Lock()
		if cur, ok := rt.pendingRestores["disjoint-root"]; ok {
			savedID := cur.identity.CheckoutID
			cur.identity.CheckoutID = ""
			rt.pendingRestores["disjoint-root"] = cur
			rt.mu.Unlock()
			f.lc.resumePausedAbandonedRepoRestoreForCheckout(ctx, checkout.CheckoutID)
			rt.mu.Lock()
			if cur2, ok2 := rt.pendingRestores["disjoint-root"]; ok2 {
				cur2.identity.CheckoutID = savedID
				rt.pendingRestores["disjoint-root"] = cur2
			}
		}
		rt.mu.Unlock()
		time.Sleep(80 * time.Millisecond)

		assert.True(t, f.lc.hasPausedAbandonedRepoRestore(),
			"restore must remain parked while restoreRootPath is still missing")
		assert.Equal(t, int32(1), attempts.Load(),
			"Ready catalog root must not tight-loop resume/park when meta.RootPath disagrees and is still missing")

		// Once altRoot returns on disk, reconciling the Ready checkout resumes
		// and completes the restore cleanly.
		require.NoError(t, os.Rename(backupAlt, altRoot))
		_, err = f.lc.ReconcileFamily(ctx, checkout.FamilyID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return f.mi.GetMetadata("disjoint-root") != nil && f.mi.GetIndexer("disjoint-root") != nil
		}, 10*time.Second, 20*time.Millisecond,
			"parked restore must resume once meta.RootPath exists again")
		assert.False(t, f.lc.hasPausedAbandonedRepoRestore())
		assert.Equal(t, int32(2), attempts.Load())
	})
}
