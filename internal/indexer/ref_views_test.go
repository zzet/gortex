//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/resolver"
)

// The ref-view fixture: one repository whose main branch is the base corpus,
// plus branches nobody has ever checked out.
//
// Everything under it is real. The repository is a real git repository, the
// corpus is a real index of its main branch, the catalog rows are written
// through the catalog's own API, and the builds are the production builder.
// What the tests drive is the manager's own decisions, so nothing between the
// selector and the adopted generation is stubbed.
//
// The concurrency tests are deterministic without a clock and therefore
// without synctest: what has to interleave is a build against another
// selection, and the manager's build barrier parks the first exactly where the
// second has to overtake it. A synctest bubble would virtualise time that no
// assertion here depends on, around real git subprocesses and a real SQLite
// writer that it cannot virtualise at all.
//
// The few tests that DO depend on a window narrow the manager's own windows
// instead, for the same reason: the pass under them is real, and last_progress
// is unix seconds, so a virtual clock would have to advance a stamp the
// database writes for itself.

// --- the ordinary path --------------------------------------------------

func TestRefViewAliasColdClaimAndIndependentAdoption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		branchOwn bool
		move      string
	}{
		{"branch and exact commit", true, ""},
		{"claimant deleted", true, "delete"},
		{"claimant moved", true, "move"},
		{"follower deleted", false, "delete"},
		{"follower moved", false, "move"},
		{"follower same tree", false, "recommit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefViewFixture(t)
			publishCommittedBase(t, f)
			commit, tree := f.commitTree(builderTreeB(), "target")
			const ref = "refs/heads/feature"
			f.setRef(ref, commit)
			branch, exact := f.request(ref), f.commitRequest(commit)
			first, second := branch, exact
			if !tc.branchOwn {
				first, second = second, first
			}

			// Force both requests through the real claim path before either
			// selector can adopt. Let the grace expire, then cancel the follower.
			parked, release := make(chan struct{}), make(chan struct{})
			unpark := sync.OnceFunc(func() { close(release) })
			var passes atomic.Int64
			barrier := func() {
				if passes.Add(1) == 1 {
					close(parked)
					<-release
				}
			}
			short := func(cfg *RefViewManagerConfig) { cfg.buildGrace = time.Millisecond }
			leader := f.certifiedManager(barrier, short)
			follower := f.certifiedManager(barrier, short)
			t.Cleanup(func() {
				require.NoError(t, follower.Close())
				require.NoError(t, leader.Close())
			})
			defer unpark()
			a, err := leader.EnsureRefView(t.Context(), first)
			require.NoError(t, err)
			require.Equal(t, store_sqlite.RefViewBuilding, a.State)
			select {
			case <-parked:
			case <-time.After(15 * time.Second):
				t.Fatal("builder never reached publication")
			}
			if tc.branchOwn && tc.move == "move" {
				// Simulate a previous deferred commit selection. Its saved desire
				// gets a read-pool hit but no worker remains to publish for it.
				second.EnrichmentProfile = defaultEnrichmentProfile
				row, err := follower.row(t.Context(), refViewID(second), second)
				require.NoError(t, err)
				_, err = follower.desire(t.Context(), row, gitstate.ResolvedSelector{CommitOID: commit, TreeOID: tree}, f.view(a.RefViewID).DesiredBuildFingerprint, false)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			b, err := follower.EnsureRefView(ctx, second)
			cancel()
			require.NoError(t, err)
			require.Equal(t, store_sqlite.RefViewBuilding, b.State)
			require.NotEmpty(t, a.BuildToken)
			require.Equal(t, a.BuildToken, b.BuildToken)
			require.NotEqual(t, a.RefViewID, b.RefViewID)
			require.Empty(t, f.builds(b.RefViewID))
			require.Len(t, f.generations(), 1)
			branchID, exactID := a.RefViewID, b.RefViewID
			if !tc.branchOwn {
				branchID, exactID = exactID, branchID
			}
			branchCommit := commit
			switch tc.move {
			case "move":
				f.setRef(ref, builderGit(t, f.repo, "rev-parse", "main"))
			case "delete":
				builderGit(t, f.repo, "update-ref", "-d", ref)
			case "recommit":
				branchCommit = f.recommit(commit)
				f.setRef(ref, branchCommit)
			}
			unpark()
			// Building is also the pre-publication state. Wait for both workers
			// to finish naturally; Close would cancel the revalidation under test.
			waitRefViewIdle(t, leader)
			waitRefViewIdle(t, follower)
			exactView, branchView := f.view(exactID), f.view(branchID)
			require.Equal(t, store_sqlite.RefViewReady, exactView.State)
			switch tc.move {
			case "delete":
				require.Equal(t, store_sqlite.RefViewFailed, branchView.State)
			case "move":
				require.Equal(t, store_sqlite.RefViewBuilding, branchView.State)
			default:
				require.Equal(t, store_sqlite.RefViewReady, branchView.State)
			}
			require.Equal(t, commit, exactView.ActiveCommit)
			require.Equal(t, tree, exactView.ActiveTree)
			require.Empty(t, exactView.ActiveRef)
			id := exactView.ActiveGenerationID
			require.Equal(t, store_sqlite.ViewGenerationReady, f.generation(id).State)
			require.NotEmpty(t, f.store.AtGeneration(id).GetFileNodes(builderRepoPrefix+"/added.go"))
			require.EqualValues(t, 1, passes.Load())
			if tc.move == "delete" || tc.move == "move" {
				require.Zero(t, branchView.ActiveGenerationID)
			} else {
				require.Equal(t, ref, branchView.ActiveRef)
				require.Equal(t, branchCommit, branchView.ActiveCommit)
				require.Equal(t, id, branchView.ActiveGenerationID)
			}
		})
	}
}

func waitRefViewIdle(t *testing.T, m *RefViewManager) {
	t.Helper()
	require.Eventually(t, func() bool {
		m.lifetime.mu.Lock()
		defer m.lifetime.mu.Unlock()
		return m.lifetime.active == 0
	}, 15*time.Second, 5*time.Millisecond)
}

func TestRefViewAliasQueuedClaimHasOneOwner(t *testing.T) {
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	commit, _ := f.commitTree(builderTreeB(), "target")
	f.setRef("refs/heads/feature", commit)
	gate := NewViewBuildGate()
	tune := func(cfg *RefViewManagerConfig) { cfg.Gate = gate }
	owner := f.certifiedManager(nil, tune)
	follower := f.certifiedManager(nil, tune)
	t.Cleanup(func() {
		require.NoError(t, follower.Close())
		require.NoError(t, owner.Close())
	})
	ctx := t.Context()
	branch, exact := f.request("refs/heads/feature"), f.commitRequest(commit)
	waiting, err := owner.EnsureRefView(ctx, branch)
	require.NoError(t, err)
	require.NotNil(t, waiting.Progress)
	require.Equal(t, RefViewBuildWarmup, waiting.Progress.Phase)
	claim := f.builds(waiting.RefViewID)[0]
	// A queued owner writes no heartbeats. Age its stamp past the window
	// before the alias first claims (writer), then polls (read pool).
	require.NoError(t, f.catalog.TouchRefViewBuild(ctx, claim.BuildID, claim.BuildToken, 1))
	joined, err := follower.EnsureRefView(ctx, exact)
	require.NoError(t, err)
	require.Equal(t, waiting.BuildToken, joined.BuildToken)
	require.Equal(t, waiting.Progress, joined.Progress)
	written := f.store.WALWriteMark()
	poll, err := owner.EnsureRefView(ctx, exact)
	require.NoError(t, err)
	require.Equal(t, waiting.BuildToken, poll.BuildToken)
	require.Equal(t, waiting.Progress, poll.Progress)
	require.Equal(t, written, f.store.WALWriteMark())

	// Cancelling the follower must not close the claim or lose the run.
	require.NoError(t, follower.Close())
	again, err := owner.EnsureRefView(ctx, exact)
	require.NoError(t, err)
	require.Equal(t, waiting.BuildToken, again.BuildToken)
	require.Equal(t, waiting.Progress, again.Progress)
	require.Equal(t, store_sqlite.ViewGenerationBuilding, f.builds(waiting.RefViewID)[0].State)
	gate.Open()
	waitRefViewIdle(t, owner)
	ready := f.view(waiting.RefViewID)
	require.Equal(t, store_sqlite.RefViewReady, ready.State)
	require.Positive(t, ready.ActiveGenerationID)
	require.Equal(t, ready.ActiveGenerationID, f.view(joined.RefViewID).ActiveGenerationID)
	require.Len(t, f.generations(), 1)
}

func TestRefViewAliasTakesOverAfterQueuedOwnerCancellation(t *testing.T) {
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	commit, _ := f.commitTree(builderTreeB(), "target")
	f.setRef("refs/heads/feature", commit)
	ctx := t.Context()

	// Hold the open lane so the owner cannot build, but the alias still
	// waits for its result rather than immediately returning for warmup.
	gate := NewViewBuildGate()
	gate.Open()
	release, err := gate.Acquire(ctx, ViewBuildInteractive)
	require.NoError(t, err)
	release = sync.OnceFunc(release)
	defer release()
	owner := f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
		cfg.Gate, cfg.buildGrace = gate, time.Millisecond
	})
	alias := f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
		cfg.Gate, cfg.buildGrace = gate, time.Minute
	})
	defer func() { _ = owner.Close() }()
	defer func() { _ = alias.Close() }()
	queued, err := owner.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.NotEmpty(t, queued.BuildToken)

	exact := f.commitRequest(commit)
	var waited RefViewResult
	var waitErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		waited, waitErr = alias.EnsureRefView(ctx, exact)
	}()
	// The selection and its detached waiter are both admitted only after
	// the alias joins the flight. A poll must name the same claim.
	require.Eventually(t, func() bool {
		alias.lifetime.mu.Lock()
		defer alias.lifetime.mu.Unlock()
		return alias.lifetime.active == 2
	}, 15*time.Second, 5*time.Millisecond)
	poll, err := owner.EnsureRefView(ctx, exact)
	require.NoError(t, err)
	require.Equal(t, queued.BuildToken, poll.BuildToken)
	require.NoError(t, owner.Close())
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("alias kept waiting on the cancelled claim")
	}
	// Superseded means retry without a token, not a physical build failure.
	require.NoError(t, waitErr)
	require.Equal(t, store_sqlite.RefViewBuilding, waited.State)
	require.Empty(t, waited.BuildToken)
	require.False(t, waited.Built)
	require.Zero(t, waited.GenerationID)
	require.Empty(t, f.generations())

	release()
	ready := f.selectReady(alias, exact)
	require.True(t, ready.Built)
	require.Equal(t, waited.RefViewID, ready.RefViewID)
	require.Equal(t, commit, ready.Resolved.CommitOID)
	claims := f.builds(ready.RefViewID)
	require.Len(t, claims, 1)
	require.NotEqual(t, queued.BuildToken, claims[0].BuildToken)
	require.Equal(t, ready.GenerationID, claims[0].GenerationID)
}

func TestRefViewAliasClaimEndsWhenAdoptionFails(t *testing.T) {
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	commit, _ := f.commitTree(builderTreeB(), "target")
	f.setRef("refs/heads/feature", commit)
	graph, found, err := f.catalog.GetDedicatedGraph(t.Context(), f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	graph.State = store_sqlite.DedicatedGraphClosing
	gate := NewViewBuildGate()
	m := f.certifiedManager(func() {
		// Close after the physical build, before either selector can adopt.
		if err := f.catalog.UpsertDedicatedGraph(t.Context(), graph); err != nil {
			t.Errorf("close graph: %v", err)
		}
	}, func(cfg *RefViewManagerConfig) { cfg.Gate = gate })
	t.Cleanup(func() { require.NoError(t, m.Close()) })
	owner, err := m.EnsureRefView(t.Context(), f.request("refs/heads/feature"))
	require.NoError(t, err)
	follower, err := m.EnsureRefView(t.Context(), f.commitRequest(commit))
	require.NoError(t, err)
	require.Equal(t, owner.BuildToken, follower.BuildToken)
	require.Equal(t, owner.Progress, follower.Progress)
	gate.Open()
	waitRefViewIdle(t, m)
	for _, id := range []string{owner.RefViewID, follower.RefViewID} {
		view := f.view(id)
		require.Equal(t, store_sqlite.RefViewFailed, view.State)
		require.NotEmpty(t, view.LastError)
		require.Zero(t, view.ActiveGenerationID)
	}
	require.Equal(t, store_sqlite.ViewGenerationFailed, f.builds(owner.RefViewID)[0].State)
	require.Empty(t, f.builds(follower.RefViewID))
	generations := f.generations()
	require.Len(t, generations, 1)
	require.Equal(t, store_sqlite.ViewGenerationSuperseded, generations[0].State)
}

func TestRefViewAliasFailedBuildReachesFollower(t *testing.T) {
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	commit, _ := f.commitTree(builderTreeB(), "target")
	f.setRef("refs/heads/feature", commit)
	blob := builderGit(t, f.repo, "rev-parse", commit+":added.go")
	require.NoError(t, os.Remove(filepath.Join(f.repo, ".git", "objects", blob[:2], blob[2:])))
	parked, release := make(chan struct{}), make(chan struct{})
	unpark := sync.OnceFunc(func() { close(release) })
	defer unpark()
	m := f.certifiedManager(func() { close(parked); <-release }, func(cfg *RefViewManagerConfig) {
		cfg.buildGrace = time.Millisecond
	})
	t.Cleanup(func() { require.NoError(t, m.Close()) })
	owner, err := m.EnsureRefView(t.Context(), f.request("refs/heads/feature"))
	require.NoError(t, err)
	select {
	case <-parked:
	case <-time.After(15 * time.Second):
		t.Fatal("missing-object build did not complete")
	}
	alias, err := m.EnsureRefView(t.Context(), f.commitRequest(commit))
	require.NoError(t, err)
	require.NotEmpty(t, owner.BuildToken)
	require.Equal(t, owner.BuildToken, alias.BuildToken)
	unpark()
	waitRefViewIdle(t, m)
	for _, id := range []string{owner.RefViewID, alias.RefViewID} {
		row := f.view(id)
		require.Equal(t, store_sqlite.RefViewFailed, row.State)
		require.Contains(t, row.LastError, gitstate.ErrRefNotAvailableLocally.Error())
	}
}

func TestRefViewAliasCacheHitBoundsAdoptionWrite(t *testing.T) {
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	commit, _ := f.commitTree(builderTreeB(), "target")
	f.setRef("refs/heads/feature", commit)
	m := f.certifiedManager(nil, nil)
	first := f.selectReady(m, f.request("refs/heads/feature"))
	req := f.commitRequest(commit)
	req.EnrichmentProfile = defaultEnrichmentProfile
	base, _, err := m.base(t.Context(), req.GraphID)
	require.NoError(t, err)
	view, err := m.row(t.Context(), refViewID(req), req)
	require.NoError(t, err)
	view, err = m.desire(t.Context(), view, first.Resolved, f.view(first.RefViewID).ActiveBuildFingerprint, false)
	require.NoError(t, err)
	cached, err := m.catalog.ClaimRefViewBuild(t.Context(), store_sqlite.RefViewBuild{
		BuildID: "lookup", BuildToken: "lookup-token", RefViewID: view.RefViewID,
		DesiredTree: view.DesiredTree, BuildFingerprint: view.DesiredBuildFingerprint,
		BaseGenerationID: base.generationID, EnrichmentProfile: view.EnrichmentProfile, State: store_sqlite.ViewGenerationBuilding,
	}, 0)
	require.NoError(t, err)
	require.Equal(t, first.GenerationID, cached.GenerationID)
	m.writerBudget = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := f.holdWriter()
	_, err = m.adoptPayload(ctx, req, view, cached, base, cached.GenerationID, false)
	release()
	require.ErrorIs(t, err, ErrRefViewStoreBusy)
	require.Equal(t, first.GenerationID, f.selectReady(m, req).GenerationID)
}

func TestRefViewAliasInputFences(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "target")
	const ref = "refs/heads/feature"
	f.setRef(ref, commit)
	branch, exact := f.request(ref), f.commitRequest(commit)
	m := f.certifiedManager(nil, nil)
	// HEAD alone cannot certify the mutable generation-zero base.
	require.NotEqual(t, f.selectReady(m, branch).GenerationID, f.selectReady(m, exact).GenerationID)
	publishCommittedBase(t, f)
	degraded := f.manager(t, nil)
	require.NotEqual(t, f.selectReady(degraded, branch).GenerationID, f.selectReady(degraded, exact).GenerationID)

	ready := f.selectReady(m, branch)
	id := ready.GenerationID
	require.Equal(t, id, f.selectReady(m, exact).GenerationID)
	profile := exact
	profile.EnrichmentProfile = "other"
	require.NotEqual(t, id, f.selectReady(m, profile).GenerationID)
	namespace := exact
	namespace.ProjectID = "another-project"
	require.NotEqual(t, id, f.selectReady(m, namespace).GenerationID)
	changed := f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
		cfg.Builder.Config.DeclaredContextMax++
	})
	require.NotEqual(t, id, f.selectReady(changed, exact).GenerationID)
	changed = f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
		cfg.ConfigSections[0].Digest += "-changed"
	})
	require.NotEqual(t, id, f.selectReady(changed, exact).GenerationID)
	changed = f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
		cfg.Leases = graphview.NewLeaseManager()
		require.NoError(t, cfg.Leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
			GraphID: f.graphID, CheckoutID: f.checkoutID, RepoPrefix: builderRepoPrefix, Incarnation: "new-incarnation",
		}))
	})
	require.NotEqual(t, id, f.selectReady(changed, exact).GenerationID)
	changed = f.certifiedManager(nil, nil)
	changed.extractors += "-changed"
	require.NotEqual(t, id, f.selectReady(changed, exact).GenerationID)
	changed = f.certifiedManager(nil, nil)
	changed.resolverVersion += "-changed"
	require.NotEqual(t, id, f.selectReady(changed, exact).GenerationID)

	require.NoError(t, f.catalog.WithdrawProducer(t.Context(), id, string(graphview.CapIncomingEdges), "coverage withdrawn"))
	require.NotEqual(t, id, f.selectReady(m, exact).GenerationID)
	base := publishCommittedBase(t, f)
	next := f.selectReady(m, branch)
	require.NotEqual(t, id, next.GenerationID)
	require.Equal(t, base, f.generation(next.GenerationID).BaseGenerationID)
}

func TestRefViewBuildsOnceAndReusesThePayload(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, treeB := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)

	var builds atomic.Int64
	core, logs := observer.New(zap.InfoLevel)
	manager := f.managerTuned(t, func() { builds.Add(1) }, func(cfg *RefViewManagerConfig) {
		cfg.Builder.Logger = zap.New(core)
	})
	ctx := context.Background()

	first, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("first selection: %v", err)
	}
	if first.State != store_sqlite.RefViewReady || !first.Built || first.GenerationID == 0 {
		t.Fatalf("first selection = %+v, want a ready view built by this call", first)
	}
	if first.Resolved.CommitOID != commitB || first.Resolved.TreeOID != treeB {
		t.Fatalf("first selection resolved %+v, want commit %s tree %s", first.Resolved, commitB, treeB)
	}
	if row := f.generation(first.GenerationID); row.TreeOID != treeB || row.State != store_sqlite.ViewGenerationReady {
		t.Fatalf("generation = %+v, want a ready generation at tree %s", row, treeB)
	}

	view := f.view(first.RefViewID)
	if view.ActiveGenerationID != first.GenerationID || view.ActiveCommit != commitB || view.ActiveTree != treeB {
		t.Fatalf("ref view = %+v, want it serving generation %d at %s", view, first.GenerationID, commitB)
	}
	if view.State != store_sqlite.RefViewReady || !view.ExactView {
		t.Fatalf("ref view state = %q exact=%v", view.State, view.ExactView)
	}

	second, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("second selection: %v", err)
	}
	if second.Built || second.GenerationID != first.GenerationID || second.State != store_sqlite.RefViewReady {
		t.Fatalf("second selection = %+v, want the first generation served without a build", second)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran for two selections of an unmoved branch", n)
	}
	entries := logs.FilterMessage("indexer: full index started").All()
	if len(entries) != 1 {
		t.Fatalf("full-index starts = %d, want 1", len(entries))
	}
	if origin := entries[0].ContextMap()["origin"]; origin != "ref_view" {
		t.Errorf("full-index origin = %v, want ref_view", origin)
	}
}

// TestRefViewSelectionIsWhatNoticesMovement pins the cost model: a ref that
// moves while nobody is asking costs nothing, and the rebuild happens on the
// next selection rather than on the movement.
func TestRefViewSelectionIsWhatNoticesMovement(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)

	var builds atomic.Int64
	manager := f.manager(t, func() { builds.Add(1) })
	ctx := context.Background()

	first, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("first selection: %v", err)
	}

	// The branch moves to a different tree. Nothing selects it, and nothing
	// watches it, so nothing may happen.
	moved := builderTreeB()
	moved["late.go"] = "package fixture\n\nfunc Late() {\n}\n"
	commitC, treeC := f.commitTree(moved, "C")
	f.setRef("refs/heads/feature", commitC)

	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran, want only the first selection's", n)
	}
	idle := f.view(first.RefViewID)
	if idle.ActiveGenerationID != first.GenerationID || idle.ActiveCommit != commitB {
		t.Fatalf("ref view moved without a selection: %+v", idle)
	}

	second, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("second selection: %v", err)
	}
	if !second.Built || second.GenerationID == first.GenerationID {
		t.Fatalf("second selection = %+v, want a rebuild off generation %d", second, first.GenerationID)
	}
	if n := builds.Load(); n != 2 {
		t.Fatalf("%d build passes ran, want one per noticed movement", n)
	}
	view := f.view(first.RefViewID)
	if view.ActiveGenerationID != second.GenerationID || view.ActiveCommit != commitC || view.ActiveTree != treeC {
		t.Fatalf("ref view = %+v, want it serving generation %d at %s", view, second.GenerationID, commitC)
	}
}

// --- coalescing ---------------------------------------------------------

// TestRefViewCoalescesConcurrentSelections is the claim the partial unique
// index exists for: two selections of one view produce one build row and one
// generation, and the one that lost is handed the winner's build token rather
// than a bare failure.
//
// The interleaving is exact rather than raced: the winner is parked in its
// build barrier — after its pass, before it may publish — and the second
// selection runs while it is parked, which is the only window in which a
// second claim is possible at all.
func TestRefViewCoalescesConcurrentSelections(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)

	// Only the first pass parks. A second one would mean coalescing failed,
	// and it has to be free to finish so the assertions below can say so
	// instead of the test deadlocking on its own barrier.
	var builds atomic.Int64
	parked := make(chan struct{})
	release := make(chan struct{})
	manager := f.manager(t, func() {
		if builds.Add(1) == 1 {
			close(parked)
			<-release
		}
	})
	ctx := context.Background()

	var (
		wg     sync.WaitGroup
		winner RefViewResult
		winErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		winner, winErr = manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	}()

	<-parked
	loser, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("second selection: %v", err)
	}
	close(release)
	wg.Wait()

	if winErr != nil {
		t.Fatalf("first selection: %v", winErr)
	}
	if winner.State != store_sqlite.RefViewReady || !winner.Built {
		t.Fatalf("first selection = %+v, want a ready view it built itself", winner)
	}
	if loser.State != store_sqlite.RefViewBuilding || loser.Built {
		t.Fatalf("second selection = %+v, want a building answer with no build of its own", loser)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran for two concurrent selections of one view", n)
	}

	rows := f.builds(winner.RefViewID)
	if len(rows) != 1 {
		t.Fatalf("%d build rows, want the two selections to have shared one: %+v", len(rows), rows)
	}
	if loser.BuildToken != rows[0].BuildToken {
		t.Fatalf("second selection got token %q, want the in-flight build's %q", loser.BuildToken, rows[0].BuildToken)
	}
	if rows[0].State != store_sqlite.ViewGenerationReady || rows[0].GenerationID != winner.GenerationID {
		t.Fatalf("build row = %+v, want it finished on generation %d", rows[0], winner.GenerationID)
	}
	if generations := f.generations(); len(generations) != 1 {
		t.Fatalf("%d ref-view generations, want one: %+v", len(generations), generations)
	}
}

// TestRefViewBuildOutlivesACanceledRequest pins what a build must never be
// owned by: the request that started it. A tool deadline is tens of seconds
// and a build over a large tree is not, so a build bound to the request ctx is
// killed exactly when it was most expensive — and the attempt it was holding
// dies with it, taking every selection that coalesced onto it.
//
// The request keeps only the wait. It answers with the build to poll, and the
// pass runs to publication on the daemon's own context for whoever asks next.
func TestRefViewBuildOutlivesACanceledRequest(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, treeB := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)
	viewID := f.viewID("refs/heads/feature")

	parked, release := make(chan struct{}), make(chan struct{})
	var builds atomic.Int64
	manager := f.manager(t, func() {
		if builds.Add(1) == 1 {
			close(parked)
			<-release
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg        sync.WaitGroup
		abandoned RefViewResult
		abandErr  error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		abandoned, abandErr = manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	}()

	<-parked
	cancel()
	wg.Wait()

	if abandErr != nil {
		t.Fatalf("a selection whose client gave up mid-build: %v", abandErr)
	}
	if abandoned.State != store_sqlite.RefViewBuilding || abandoned.BuildToken == "" {
		t.Fatalf("selection = %+v, want a building answer naming the build to poll", abandoned)
	}
	rows := f.builds(viewID)
	if len(rows) != 1 || rows[0].State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("build rows = %+v, want the claim still held by the detached pass", rows)
	}
	if rows[0].BuildToken != abandoned.BuildToken {
		t.Fatalf("selection named token %q, want the running build's %q",
			abandoned.BuildToken, rows[0].BuildToken)
	}

	// The cancellation took the client, not the pass: releasing it publishes.
	close(release)
	f.awaitBuildState(viewID, store_sqlite.ViewGenerationReady)

	next, err := manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection after the canceled one: %v", err)
	}
	if next.State != store_sqlite.RefViewReady || next.Built {
		t.Fatalf("selection = %+v, want the detached build's view served without a second pass", next)
	}
	if next.Resolved.TreeOID != treeB {
		t.Fatalf("selection resolved %+v, want tree %s", next.Resolved, treeB)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran, want the one the canceled request started", n)
	}
	if view := f.view(viewID); view.ActiveGenerationID != next.GenerationID {
		t.Fatalf("ref view = %+v, want it serving generation %d", view, next.GenerationID)
	}
	if generations := f.generations(); len(generations) != 1 {
		t.Fatalf("%d generations, want the detached build's one: %+v", len(generations), generations)
	}
}

// TestRefViewSelectionAnswersBuildingPastItsGrace pins the request-side bound.
// A selection waits out a short grace for the build it claimed — long enough
// that a trivial view still answers synchronously — and then hands back the
// token instead of holding the request open for the whole pass.
func TestRefViewSelectionAnswersBuildingPastItsGrace(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)
	viewID := f.viewID("refs/heads/feature")

	parked, release := make(chan struct{}), make(chan struct{})
	var builds atomic.Int64
	manager := f.managerTuned(t, func() {
		if builds.Add(1) == 1 {
			close(parked)
			<-release
		}
	}, func(cfg *RefViewManagerConfig) { cfg.buildGrace = 20 * time.Millisecond })

	result, err := manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection: %v", err)
	}
	if result.State != store_sqlite.RefViewBuilding || result.Built {
		t.Fatalf("selection = %+v, want a building answer from a pass it did not wait out", result)
	}
	if result.BuildToken == "" {
		t.Fatal("a building answer named no build to poll")
	}

	<-parked
	rows := f.builds(viewID)
	if len(rows) != 1 || rows[0].BuildToken != result.BuildToken {
		t.Fatalf("build rows = %+v, want the one attempt the answer named (%q)", rows, result.BuildToken)
	}

	close(release)
	f.awaitBuildState(viewID, store_sqlite.ViewGenerationReady)

	next, err := manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection after the grace expired: %v", err)
	}
	if next.State != store_sqlite.RefViewReady || next.Built || next.GenerationID == 0 {
		t.Fatalf("selection = %+v, want the finished build's view served as it stands", next)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran, want the one the first selection started", n)
	}
}

// TestRefViewHeartbeatKeepsASlowBuildClaimed pins the difference between a
// slow build and a dead one. The liveness cutoff reads last_progress, and a
// claim stamped only when it was made looks abandoned to every selection that
// arrives a window later — so a build that merely takes a while is reclaimed
// while it is still running, and the duplicate races the original to publish.
//
// The windows are narrowed rather than virtualised: last_progress is unix
// seconds, and the pass under it is real git plumbing against a real SQLite
// writer, neither of which a synctest bubble can advance a clock through.
func TestRefViewHeartbeatKeepsASlowBuildClaimed(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)
	viewID := f.viewID("refs/heads/feature")

	parked, release := make(chan struct{}), make(chan struct{})
	var builds atomic.Int64
	manager := f.managerTuned(t, func() {
		if builds.Add(1) == 1 {
			close(parked)
			<-release
		}
	}, func(cfg *RefViewManagerConfig) {
		cfg.buildLiveness = 2 * time.Second
		cfg.buildHeartbeat = 100 * time.Millisecond
		cfg.buildGrace = time.Minute
	})

	ctx := context.Background()
	var (
		wg     sync.WaitGroup
		winner RefViewResult
		winErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		winner, winErr = manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	}()
	<-parked

	claimed := f.builds(viewID)
	if len(claimed) != 1 {
		t.Fatalf("%d build rows while one pass is parked: %+v", len(claimed), claimed)
	}
	// Wait until the parked claim reports progress from well past the window
	// it was claimed in. Nothing else stamps it, so this is where a build that
	// only ever stamps its claim time stops.
	f.awaitBuildProgress(viewID, claimed[0].LastProgress+3)

	loser, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection over a live but slow build: %v", err)
	}
	if loser.State != store_sqlite.RefViewBuilding || loser.BuildToken != claimed[0].BuildToken {
		t.Fatalf("selection = %+v, want it coalesced onto the running build %q",
			loser, claimed[0].BuildToken)
	}
	if rows := f.builds(viewID); len(rows) != 1 {
		t.Fatalf("%d build rows, want the one claim nobody was allowed to reclaim: %+v", len(rows), rows)
	}

	close(release)
	wg.Wait()
	if winErr != nil {
		t.Fatalf("the parked selection: %v", winErr)
	}
	if winner.State != store_sqlite.RefViewReady || !winner.Built {
		t.Fatalf("the parked selection = %+v, want it to have published its own pass", winner)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran, want the one that was never reclaimed", n)
	}
	if generations := f.generations(); len(generations) != 1 {
		t.Fatalf("%d generations, want the one build's: %+v", len(generations), generations)
	}
}

// TestRefViewReclaimedBuildDoesNotPublish pins what losing a claim costs the
// build that lost it. A pass whose slot was taken over is no longer the one
// the view is waiting on, and adopting behind its successor would publish a
// payload nobody asked for over one somebody did — so the finished generation
// is superseded and the answer is a retry.
func TestRefViewReclaimedBuildDoesNotPublish(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)
	viewID := f.viewID("refs/heads/feature")

	parked, release := make(chan struct{}), make(chan struct{})
	var builds atomic.Int64
	manager := f.managerTuned(t, func() {
		if builds.Add(1) == 1 {
			close(parked)
			<-release
		}
	}, func(cfg *RefViewManagerConfig) {
		// The reclaim below is the test's decision, so nothing may stamp the
		// row back to life underneath it.
		cfg.buildHeartbeat = time.Hour
		cfg.buildGrace = time.Minute
	})

	var (
		wg       sync.WaitGroup
		outdated RefViewResult
		outErr   error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		outdated, outErr = manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	}()
	<-parked

	// What a claimant that decided this pass was dead does to it: fail the row
	// and take the slot. The cutoff is in the future so the reclaim is the
	// test's rather than the wall clock's.
	claimed := f.builds(viewID)
	if len(claimed) != 1 {
		t.Fatalf("%d build rows while one pass is parked: %+v", len(claimed), claimed)
	}
	successor := claimed[0]
	successor.BuildID, successor.BuildToken = "build-successor", "token-successor"
	successor.CreatedAt = time.Now().Unix()
	successor.LastProgress = successor.CreatedAt
	_, err := f.catalog.ClaimRefViewBuild(context.Background(), successor, successor.CreatedAt+3600)
	if err != nil {
		t.Fatalf("reclaim the parked pass's slot: %v", err)
	}

	close(release)
	wg.Wait()
	if outErr != nil {
		t.Fatalf("the reclaimed selection: %v", outErr)
	}
	if outdated.State != store_sqlite.RefViewBuilding || !outdated.Built {
		t.Fatalf("the reclaimed selection = %+v, want a pass that ran and could not publish", outdated)
	}
	if outdated.GenerationID != 0 {
		t.Fatalf("the reclaimed selection named generation %d, want none", outdated.GenerationID)
	}

	if view := f.view(viewID); view.ActiveGenerationID != 0 || view.ActiveCommit != "" {
		t.Fatalf("a reclaimed pass published its generation: %+v", view)
	}
	generations := f.generations()
	if len(generations) != 1 || generations[0].State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("generations = %+v, want the reclaimed pass's one superseded", generations)
	}
	byID := map[string]store_sqlite.RefViewBuild{}
	for _, row := range f.builds(viewID) {
		byID[row.BuildID] = row
	}
	if len(byID) != 2 {
		t.Fatalf("%d build rows, want the reclaimed pass and its successor: %+v", len(byID), byID)
	}
	if row := byID[claimed[0].BuildID]; row.State != store_sqlite.ViewGenerationFailed || row.GenerationID != 0 {
		t.Fatalf("the reclaimed pass = %+v, want it left failed and publishing nothing", row)
	}
	if row := byID["build-successor"]; row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("the successor = %+v, want its claim untouched", row)
	}
}

// TestRefViewReclaimsAnAbandonedClaim is the same wedge from the other side: a
// daemon killed mid-build leaves a claim no completion will ever close, and no
// janitor touches the build rows. The liveness window is what breaks it — a
// claim that stopped reporting progress is taken over rather than waited on.
func TestRefViewReclaimsAnAbandonedClaim(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, treeB := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commitB)

	manager := f.manager(t, nil)
	ctx := context.Background()
	req := f.request("refs/heads/feature")
	req.EnrichmentProfile = defaultEnrichmentProfile
	viewID := refViewID(req)

	// The rows a worker that died holding the claim leaves behind: the view it
	// created, and its own attempt, with no progress since.
	view, err := f.catalog.GetOrCreateRefView(ctx, store_sqlite.RefView{
		RefViewID:         viewID,
		GraphID:           req.GraphID,
		SelectorKind:      string(req.SelectorKind),
		SelectorValue:     req.SelectorValue,
		EnrichmentProfile: req.EnrichmentProfile,
		State:             store_sqlite.RefViewPending,
		ExactView:         true,
	})
	if err != nil {
		t.Fatalf("seed the ref view: %v", err)
	}
	base, _, err := manager.base(ctx, req.GraphID)
	if err != nil {
		t.Fatalf("read the base: %v", err)
	}
	stale := time.Now().Add(-2 * refViewBuildLiveness).Unix()
	err = f.catalog.UpsertRefViewBuild(ctx, store_sqlite.RefViewBuild{
		BuildID:            "build-abandoned",
		RefViewID:          viewID,
		DesiredRef:         req.SelectorValue,
		DesiredCommit:      commitB,
		DesiredTree:        treeB,
		BaseGenerationID:   base.generationID,
		EnrichmentProfile:  req.EnrichmentProfile,
		BuildFingerprint:   refViewBuildFingerprint(manager.identity(ctx, req, viewID, base, treeB), req.EnrichmentProfile),
		CapturedRouteEpoch: view.RouteEpoch,
		State:              store_sqlite.ViewGenerationBuilding,
		BuildToken:         "token-abandoned",
		CreatedAt:          stale,
		LastProgress:       stale,
	})
	if err != nil {
		t.Fatalf("seed the abandoned attempt: %v", err)
	}

	result, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection over an abandoned claim: %v", err)
	}
	if result.State != store_sqlite.RefViewReady || !result.Built {
		t.Fatalf("selection = %+v, want it to have built the view itself", result)
	}
	if result.BuildToken == "token-abandoned" {
		t.Fatal("the selection was handed the abandoned claim's token")
	}

	rows := f.builds(viewID)
	if len(rows) != 2 {
		t.Fatalf("%d build rows, want the abandoned attempt and its successor: %+v", len(rows), rows)
	}
	for _, row := range rows {
		switch row.BuildID {
		case "build-abandoned":
			if row.State != store_sqlite.ViewGenerationFailed || row.Error == "" {
				t.Errorf("the abandoned attempt = %+v, want it failed with a recorded cause", row)
			}
		default:
			if row.State != store_sqlite.ViewGenerationReady || row.GenerationID != result.GenerationID {
				t.Errorf("the successor = %+v, want it finished on generation %d", row, result.GenerationID)
			}
		}
	}
}

// --- publish-time revalidation ------------------------------------------

// TestRefViewSupersedesABuildWhoseTreeMoved pins the half of the revalidation
// that refuses: a branch that moved to a different tree while the build ran
// describes a state the view has left, so the finished generation is
// superseded and the view's active pointer does not move.
func TestRefViewSupersedesABuildWhoseTreeMoved(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, _ := f.commitTree(builderTreeB(), "B")
	moved := builderTreeB()
	moved["late.go"] = "package fixture\n\nfunc Late() {\n}\n"
	commitC, treeC := f.commitTree(moved, "C")
	f.setRef("refs/heads/feature", commitB)

	var builds atomic.Int64
	manager := f.manager(t, func() {
		if builds.Add(1) == 1 {
			f.setRef("refs/heads/feature", commitC)
		}
	})
	ctx := context.Background()

	result, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection: %v", err)
	}
	if result.State != store_sqlite.RefViewBuilding || !result.Built {
		t.Fatalf("selection = %+v, want a build that ran and could not be adopted", result)
	}
	if result.GenerationID != 0 {
		t.Fatalf("selection named generation %d, want none — nothing was adopted", result.GenerationID)
	}
	if result.Resolved.TreeOID != treeC {
		t.Fatalf("selection resolved %+v, want the tree the branch moved to (%s)", result.Resolved, treeC)
	}

	view := f.view(result.RefViewID)
	if view.ActiveGenerationID != 0 || view.ActiveCommit != "" {
		t.Fatalf("ref view flipped to a superseded build: %+v", view)
	}
	generations := f.generations()
	if len(generations) != 1 || generations[0].State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("generations = %+v, want the one build's generation superseded", generations)
	}
	rows := f.builds(view.RefViewID)
	if len(rows) != 1 || rows[0].State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("build rows = %+v, want the attempt recorded as superseded", rows)
	}
}

// TestRefViewAdoptsANewCommitOnTheSameTree pins the half that adopts: a branch
// that moved to a different COMMIT carrying the same tree describes exactly
// the payload that was just built, so the generation is adopted and the new
// commit is stamped beside it.
//
// The build counter is the load-bearing assertion. A payload is a function of
// the tree, so noticing the commit must not cost a second pass — and the
// counter is what says it did not.
func TestRefViewAdoptsANewCommitOnTheSameTree(t *testing.T) {
	f := newRefViewFixture(t)
	commitB, treeB := f.commitTree(builderTreeB(), "B")
	sameTree := f.recommit(commitB)
	f.setRef("refs/heads/feature", commitB)

	var builds atomic.Int64
	manager := f.manager(t, func() {
		if builds.Add(1) == 1 {
			f.setRef("refs/heads/feature", sameTree)
		}
	})
	ctx := context.Background()

	result, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("selection: %v", err)
	}
	if result.State != store_sqlite.RefViewReady || result.GenerationID == 0 {
		t.Fatalf("selection = %+v, want the built generation adopted", result)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d build passes ran, want one — the tree never changed", n)
	}
	if result.Resolved.CommitOID != sameTree || result.Resolved.TreeOID != treeB {
		t.Fatalf("selection resolved %+v, want commit %s on tree %s", result.Resolved, sameTree, treeB)
	}

	view := f.view(result.RefViewID)
	if view.ActiveGenerationID != result.GenerationID {
		t.Fatalf("ref view = %+v, want it serving generation %d", view, result.GenerationID)
	}
	if view.ActiveCommit != sameTree || view.ActiveTree != treeB {
		t.Fatalf("ref view = %+v, want the commit the branch moved to (%s) on tree %s", view, sameTree, treeB)
	}
	if row := f.generation(result.GenerationID); row.State != store_sqlite.ViewGenerationReady {
		t.Fatalf("generation = %+v, want it ready", row)
	}

	// The next selection has nothing left to do: the payload matches the tree
	// and the metadata already names the commit.
	next, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil {
		t.Fatalf("follow-up selection: %v", err)
	}
	if next.Built || next.GenerationID != result.GenerationID {
		t.Fatalf("follow-up selection = %+v, want the adopted generation served as it stands", next)
	}
}

// --- resolution failures ------------------------------------------------

// TestRefViewRecordsAnUnresolvableSelector pins the failure path: a selector
// that names nothing local fails the selection with the typed availability
// error and leaves the view's active pointer alone.
func TestRefViewRecordsAnUnresolvableSelector(t *testing.T) {
	f := newRefViewFixture(t)
	manager := f.manager(t, nil)
	ctx := context.Background()

	result, err := manager.EnsureRefView(ctx, f.request("refs/heads/never-created"))
	if err == nil {
		t.Fatal("selecting an absent branch succeeded")
	}
	if !errors.Is(err, gitstate.ErrRefNotAvailableLocally) {
		t.Fatalf("selection error = %v, want a local-availability failure", err)
	}
	if result.State != store_sqlite.RefViewFailed {
		t.Fatalf("selection = %+v, want a failed view", result)
	}

	view := f.view(result.RefViewID)
	if view.State != store_sqlite.RefViewFailed || view.LastError == "" {
		t.Fatalf("ref view = %+v, want the failure recorded", view)
	}
	if view.ActiveGenerationID != 0 {
		t.Fatalf("a failed selection flipped the active pointer: %+v", view)
	}
	if generations := f.generations(); len(generations) != 0 {
		t.Fatalf("a failed selection built %d generations: %+v", len(generations), generations)
	}
}

// TestRefViewIdentityCarriesTheCohortAndTheDerivedResolverVersion closes the
// half of the identity widening that ref views were left out of.
//
// A ref view is built by the same builder over the same corpus as a checkout's
// commit layer, so it is reusable on exactly the same terms — and until this
// change it was reusable on weaker ones: its config digest covered
// config.IndexConfig alone (so an artifacts / semantic / LSP / workspace /
// project change did not invalidate it), its dependency revision was empty
// (which generationIdentityKey renders byte-for-byte as the legacy pre-cohort
// key that every stored generation matches), and its resolver version was the
// compile-time literal "1".
func TestRefViewIdentityCarriesTheCohortAndTheDerivedResolverVersion(t *testing.T) {
	f := newRefViewFixture(t)
	manager := f.manager(t, nil)
	ctx := context.Background()
	req := f.request("refs/heads/main")
	base, _, err := manager.base(ctx, req.GraphID)
	if err != nil {
		t.Fatalf("read the base: %v", err)
	}
	identity := manager.identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA)

	if identity.ResolverVersion != resolver.Version() {
		t.Errorf("a ref view stamps resolver_version %q, the derived contract is %q",
			identity.ResolverVersion, resolver.Version())
	}
	switch {
	case identity.DependencyRevision == "":
		t.Error("a ref view still carries the empty (legacy) dependency revision, " +
			"which every stored generation matches")
	case !strings.HasPrefix(identity.DependencyRevision, DependencyRevisionEncodingVersion+":") &&
		!strings.HasPrefix(identity.DependencyRevision, DependencyRevisionDegradedPrefix+":"):
		t.Errorf("a ref view's dependency revision %q names neither vocabulary",
			identity.DependencyRevision)
	}
	if identity.ConfigHash == indexConfigHash(config.Default().Index) {
		t.Error("a ref view's config digest is still the narrow index-configuration digest")
	}

	// The widened digest is the point: a configuration domain outside
	// config.IndexConfig now re-keys a ref view's payload.
	widened := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) {
		cfg.ConfigSections = []DependencyRevisionConfigSection{
			{Name: DependencyRevisionConfigArtifacts, Digest: "artifacts-changed"},
		}
	})
	changed := widened.identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA)
	if changed.ConfigHash == identity.ConfigHash {
		t.Error("a changed configuration domain left a ref view's config digest where it was")
	}
	if generationIdentityKey(changed) == generationIdentityKey(identity) {
		t.Error("a changed configuration domain left a ref view's identity key where it was")
	}

	// A selection whose own context ended must not pin its degraded answer for
	// the life of the manager: the failure is a fact about the request, not
	// about the cohort.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	fresh := f.manager(t, nil)
	fresh.identity(cancelled, req, f.viewID("refs/heads/main"), base, f.treeA)
	fresh.identityMu.Lock()
	pinned := len(fresh.identityKeys)
	fresh.identityMu.Unlock()
	if pinned != 0 {
		t.Errorf("a cancelled selection cached %d identity keys", pinned)
	}

	// The keys are cached for cost, so there has to be a way to drop them: a
	// certified revision frozen for the life of the manager is a freshness
	// certificate that stops being true.
	manager.InvalidateDependencyCohort("test: the topology moved")
	manager.identityMu.Lock()
	cached := len(manager.identityKeys)
	manager.identityMu.Unlock()
	if cached != 0 {
		t.Errorf("invalidation left %d cached identity keys", cached)
	}
	if again := manager.identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA); generationIdentityKey(again) != generationIdentityKey(identity) {
		t.Error("re-deriving the identity over unchanged inputs produced a different one")
	}

	// Two managers over identical inputs must agree, or every daemon restart
	// rebuilds every ref view.
	again := f.manager(t, nil).identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA)
	if generationIdentityKey(again) != generationIdentityKey(identity) {
		t.Errorf("two managers over identical inputs produced two identities:\n %q\n %q",
			generationIdentityKey(again), generationIdentityKey(identity))
	}
}

// TestRefViewWidenedDigestReachesTheProductionManagerShape closes the half of
// the widening that a production ref view was still missing.
//
// CheckoutLifecycle.refViewManager (ref_view_service.go) builds its manager
// from the repository's config.IndexConfig alone — Store, Builder, Config,
// Logger, Gate — because that is all it has at that point; the checkout
// lifecycle, holding the whole config.Config, passes its coordinator
// `ConfigSections: dedicatedBaseConfigSections(repoCfg)` instead. An EMPTY
// section list is not a smaller claim, it is no claim: checkoutConfigHash
// renders a zero-length section list, so the digest collapses back onto the
// narrow index-configuration one and an artifacts / semantic / LSP / workspace
// / project change stops re-keying a ref view at all.
//
// The manager therefore derives the sections from the same MultiIndexer link
// the workspace scope rides when its caller passes none.
func TestRefViewWidenedDigestReachesTheProductionManagerShape(t *testing.T) {
	f := newRefViewFixture(t)
	ctx := context.Background()
	req := f.request("refs/heads/main")
	base, _, err := f.manager(t, nil).base(ctx, req.GraphID)
	if err != nil {
		t.Fatalf("read the base: %v", err)
	}

	// A manager in the exact shape ref_view_service.go builds: no
	// ConfigSections, no Leases, and a builder whose Admissions handle is the
	// live per-repository Indexer of a MultiIndexer.
	productionShape := func(t *testing.T, artifacts []config.ArtifactEntry) *RefViewManager {
		t.Helper()
		root := t.TempDir()
		manager := configManagerWithArtifacts(t, root, builderRepoPrefix, artifacts)
		mi := &MultiIndexer{
			repos:     map[string]*RepoMetadata{builderRepoPrefix: {}},
			indexers:  map[string]*Indexer{},
			configMgr: manager,
		}
		idx := &Indexer{repositoryMutationOwner: mi}
		idx.SetRepoPrefix(builderRepoPrefix)
		idx.SetWorkspaceID(builderRepoPrefix)
		mi.indexers[builderRepoPrefix] = idx

		builder := builderNewBuilder(f.store)
		builder.Admissions = idx
		view, err := NewRefViewManager(RefViewManagerConfig{
			Store:   f.store,
			Builder: builder,
			Config:  config.Default().Index,
			Logger:  zap.NewNop(),
		})
		if err != nil {
			t.Fatalf("NewRefViewManager: %v", err)
		}
		return view
	}

	// The derivation itself reaches a real section list through the link.
	plain := productionShape(t, nil)
	if got := builderConfigSections(plain.builder, builderRepoPrefix); len(got) == 0 {
		t.Fatal("a production-shaped ref view manager derived no configuration sections; " +
			"its widened config digest is the narrow one")
	}

	identity := plain.identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA)
	if identity.ConfigHash == indexConfigHash(config.Default().Index) {
		t.Error("a production-shaped ref view's config digest is the narrow " +
			"index-configuration digest")
	}
	// The widened digest is only widened if a domain outside config.IndexConfig
	// actually moves it.
	changed := productionShape(t, []config.ArtifactEntry{
		{Path: "docs/schema.sql", Kind: "schema", Name: "schema"},
	})
	moved := changed.identity(ctx, req, f.viewID("refs/heads/main"), base, f.treeA)
	if moved.ConfigHash == identity.ConfigHash {
		t.Error("an artifacts change left a production-shaped ref view's config digest " +
			"where it was; the widened digest does not reach production")
	}
	if generationIdentityKey(moved) == generationIdentityKey(identity) {
		t.Error("an artifacts change left a production-shaped ref view's identity key where it was")
	}

	// An explicit section list still wins: a caller holding the whole
	// config.Config is the authority on it, and the derivation is the fallback
	// for a caller that is not.
	explicit := productionShape(t, nil)
	explicit.configSections = []DependencyRevisionConfigSection{
		{Name: DependencyRevisionConfigArtifacts, Digest: "artifacts-explicit"},
	}
	if got := explicit.identity(
		ctx, req, f.viewID("refs/heads/main"), base, f.treeA); got.ConfigHash == identity.ConfigHash {
		t.Error("an explicit configuration section list was ignored in favour of the derived one")
	}
}

// configManagerWithArtifacts writes a .gortex.yaml carrying an artifacts block
// — a configuration domain that lives outside config.IndexConfig — and loads it
// under one repo prefix, which is exactly what MultiIndexer does for a tracked
// repository.
func configManagerWithArtifacts(
	t *testing.T, root, repoPrefix string, artifacts []config.ArtifactEntry,
) *config.ConfigManager {
	t.Helper()
	manager, err := config.NewConfigManager(filepath.Join(root, "global.yaml"))
	if err != nil {
		t.Fatalf("build a config manager: %v", err)
	}
	body := "index:\n  workers: 2\n"
	for _, entry := range artifacts {
		body += "artifacts:\n  - path: " + entry.Path + "\n    kind: " + entry.Kind +
			"\n    name: " + entry.Name + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write the workspace config: %v", err)
	}
	manager.LoadWorkspaceConfig(repoPrefix, root)
	return manager
}
