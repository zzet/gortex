//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// The tests in this file hold one rule: a ref view says `building` only while a
// build that can finish stands behind it.

// A family whose committed base is published gets its ref views while the daemon
// still warms up other repositories, as its worktrees do.
func TestRefViewOfAReadyFamilyIsBuiltDuringWarmup(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	installStartupPublisherRuntime(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	root := f.gitRepo("refview-family")
	runGit(t, root, "switch", "-q", "-c", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(root, "late.go"), []byte("package a\n\nfunc Late() {}\n"), 0o644))
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-q", "-m", "feature")
	runGit(t, root, "switch", "-q", "main")

	registered, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
	require.NoError(t, err)
	family := f.familyOf(registered.Prefix).FamilyID
	allocateDependentCheckout(t, f, family, "reader")
	publisher := startupPublisher(t, f)
	publisher.Schedule(registered.Prefix)
	publisher.BeginDraining()
	require.NoError(t, publisher.Wait(ctx))
	require.Positive(t, f.familyOf(registered.Prefix).ActiveGenerationID, "the premise: the committed base is published")

	gate := NewViewBuildGate() // Closed: other repositories are still warming up.
	f.lc.SetBuildGate(gate)
	require.True(t, gate.MarkFamilyReady(family, gate.FamilyReadinessEpoch(family)))

	selection := RefViewSelection{
		GraphID:       GraphIDFor(registered.Prefix),
		SelectorKind:  gitstate.ViewSelectorGitRef,
		SelectorValue: "refs/heads/feature",
	}
	var result RefViewResult
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		result, err = f.lc.EnsureRefView(ctx, selection)
		require.NoError(t, err)
		if result.State == store_sqlite.RefViewReady || time.Now().After(deadline) {
			break
		}
	}
	require.False(t, gate.Admitted(), "the premise: warmup has not ended")
	require.Equal(t, store_sqlite.RefViewReady, result.State,
		"the view waits for the end of warmup although its family is ready: %+v, gate %+v", result, gate.Stats())
}

// After a restart no event says that the base is published: it was published
// before. The build has to find that out itself.
func TestRefViewFindsItsFamilyReadyFromTheCatalog(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	publishCommittedBase(t, f)

	gate := NewViewBuildGate()
	manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) { cfg.Gate, cfg.buildGrace = gate, time.Minute })
	defer func() { _ = manager.Close() }()
	request := f.request("refs/heads/feature")
	request.FamilyID = f.familyID
	result, err := manager.EnsureRefView(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RefViewReady, result.State)
	require.False(t, gate.Admitted())
}

// Without a published base of its own, a view is built over the corpus that
// warmup still writes. It waits, whatever its family says.
func TestRefViewOverAnUnpublishedBaseWaitsForWarmup(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)

	gate := NewViewBuildGate()
	require.True(t, gate.MarkFamilyReady(f.familyID, gate.FamilyReadinessEpoch(f.familyID)))
	manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) { cfg.Gate = gate })
	defer func() { _ = manager.Close() }()
	request := f.request("refs/heads/feature")
	request.FamilyID = f.familyID
	result, err := manager.EnsureRefView(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RefViewBuilding, result.State)
	require.Eventually(t, func() bool { return gate.Stats().InteractiveQueued == 1 }, 10*time.Second, 10*time.Millisecond)
	require.False(t, gate.Stats().Active)

	gate.Open()
	f.awaitBuildState(result.RefViewID, store_sqlite.ViewGenerationReady)
}

// A killed process leaves its claim behind. The next process must not hand out
// that build id: nothing works on it.
func TestRefViewBuildOfAKilledProcessEndsAtTheNextStart(t *testing.T) {
	f := newRestartableRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	viewID := f.viewID("refs/heads/feature")
	ctx := context.Background()

	killed := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) { cfg.Gate = NewViewBuildGate() })
	claimed, err := killed.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RefViewBuilding, claimed.State)
	view, rows := f.view(viewID), f.builds(viewID)
	require.Len(t, rows, 1)

	// Stop the goroutine that waits for the gate, then put back the rows that a
	// kill leaves at this point.
	require.NoError(t, killed.Close())
	require.NoError(t, f.catalog.UpsertRefViewBuild(ctx, rows[0]))
	require.NoError(t, f.catalog.UpdateRefViewDesire(ctx, store_sqlite.UpdateRefViewDesireRequest{
		RefViewID: viewID, DesiredRef: view.DesiredRef, DesiredCommit: view.DesiredCommit,
		DesiredTree: view.DesiredTree, DesiredBuildFingerprint: view.DesiredBuildFingerprint,
		State: view.State, LastResolved: view.LastResolved, LastSelected: view.LastSelected,
	}))
	require.Equal(t, view, f.view(viewID))
	// Killed between marking the view and claiming its build.
	unclaimed, err := f.catalog.GetOrCreateRefView(ctx, store_sqlite.RefView{
		RefViewID: "refview-unclaimed", GraphID: f.graphID, SelectorKind: string(gitstate.ViewSelectorGitRef),
		SelectorValue: "refs/heads/other", EnrichmentProfile: defaultEnrichmentProfile,
		State: store_sqlite.RefViewBuilding, ExactView: true,
	})
	require.NoError(t, err)
	f.reopen()

	mi := NewMultiIndexer(f.store, builderRegistry(), search.NewNull(), nil, zap.NewNop())
	lifecycle, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{MultiIndexer: mi, Graph: f.store, Logger: zap.NewNop()})
	require.NoError(t, err)
	defer func() { _ = lifecycle.Close(); _ = mi.Close(ctx) }()

	started := f.view(viewID)
	next, err := f.manager(t, nil).EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.NotEqual(t, claimed.BuildToken, next.BuildToken, "the answer names the build of the killed process")
	require.Equal(t, store_sqlite.RefViewReady, next.State)
	require.Equal(t, store_sqlite.RefViewFailed, started.State)
	require.NotEmpty(t, started.LastError)
	require.Equal(t, store_sqlite.RefViewFailed, f.view(unclaimed.RefViewID).State)
	old, found, err := f.catalog.GetRefViewBuild(ctx, rows[0].BuildID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationFailed, old.State)
	require.NotEmpty(t, old.Error)
}

// A normal stop ends a build that waits for the lane, so the view has no build
// any more and must not say that it has one.
func TestRefViewIsNotLeftBuildingByAStopWhileItsBuildWaits(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	viewID := f.viewID("refs/heads/feature")

	manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) { cfg.Gate = NewViewBuildGate() })
	result, err := manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RefViewBuilding, result.State)
	require.NoError(t, manager.Close())

	rows := f.builds(viewID)
	require.Len(t, rows, 1)
	require.Equal(t, store_sqlite.ViewGenerationFailed, rows[0].State, "the premise: the stop closed the claim")
	view := f.view(viewID)
	require.Equal(t, store_sqlite.RefViewFailed, view.State, "the view still says it is being built")
	require.NotEmpty(t, view.LastError)
}

// A finished build that cannot be adopted is over. Its claim must not hold back
// the next selection.
func TestRefViewClaimEndsWhenAdoptionFails(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	viewID := f.viewID("refs/heads/feature")

	manager := f.manager(t, func() {
		graph, found, err := f.catalog.GetDedicatedGraph(context.Background(), f.graphID)
		if err == nil && found {
			graph.State = store_sqlite.DedicatedGraphClosing
			err = f.catalog.UpsertDedicatedGraph(context.Background(), graph)
		}
		if err != nil || !found {
			t.Errorf("close the graph: found=%v err=%v", found, err)
		}
	})
	_, err := manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	require.ErrorIs(t, err, store_sqlite.ErrCatalogGraphClosing)

	rows := f.builds(viewID)
	require.Len(t, rows, 1)
	require.Equal(t, store_sqlite.ViewGenerationFailed, rows[0].State, "the claim outlives its build")
	require.NotEmpty(t, rows[0].Error)
	view := f.view(viewID)
	require.Equal(t, store_sqlite.RefViewFailed, view.State)
	require.NotEmpty(t, view.LastError)
	for _, generation := range f.generations() {
		require.Equal(t, store_sqlite.ViewGenerationSuperseded, generation.State, "nothing will adopt it: %+v", generation)
	}
}

// Every answer that names a build says what the build waits for, and the log says
// what became of it.
func TestRefViewAnswersSayHowFarTheBuildIs(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	ctx := context.Background()

	core, logs := observer.New(zapcore.InfoLevel)
	gate, inBuild, finish := NewViewBuildGate(), make(chan struct{}), make(chan struct{})
	manager := f.managerTuned(t, func() { close(inBuild); <-finish }, func(cfg *RefViewManagerConfig) {
		cfg.Gate, cfg.Logger, cfg.buildGrace = gate, zap.New(core), time.Millisecond
	})
	defer func() { _ = manager.Close() }()
	ask := func() RefViewBuildProgress {
		t.Helper()
		result, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
		require.NoError(t, err)
		require.NotEmpty(t, result.BuildToken)
		require.NotNil(t, result.Progress)
		return *result.Progress
	}
	before := time.Now()
	warmup := ask()
	require.Equal(t, RefViewBuildWarmup, warmup.Phase)
	require.WithinRange(t, warmup.Since, before, time.Now())
	require.Eventually(t, func() bool { return gate.Stats().InteractiveQueued == 1 }, 10*time.Second, 10*time.Millisecond)

	// A build of a ready family has the lane when warmup ends.
	require.True(t, gate.MarkFamilyReady("other", 0))
	release, err := gate.AcquireForFamily(ctx, ViewBuildInteractive, "other")
	require.NoError(t, err)
	require.Equal(t, warmup, ask(), "a selection that joins the build says the same")
	gate.Open()
	require.Equal(t, RefViewBuildProgress{Phase: RefViewBuildQueued, Place: 2, Since: warmup.Since}, ask())

	release()
	<-inBuild
	running := ask()
	require.Equal(t, RefViewBuildRunning, running.Phase)
	require.Zero(t, running.Place)
	require.GreaterOrEqual(t, running.Since.UnixMilli(), warmup.Since.UnixMilli())
	close(finish)
	viewID := f.viewID("refs/heads/feature")
	f.awaitBuildState(viewID, store_sqlite.ViewGenerationReady)
	require.NoError(t, manager.Close())

	token := f.builds(viewID)[0].BuildToken
	for _, message := range []string{"build waits for the daemon to warm up", "build started", "build ended"} {
		lines := logs.FilterMessage("ref view manager: " + message).All()
		require.Len(t, lines, 1, message)
		fields := lines[0].ContextMap()
		require.Equal(t, "refs/heads/feature", fields["ref"], message)
		require.Equal(t, commit, fields["commit"], message)
		require.Equal(t, token, fields["build_token"], message)
	}
	ended := logs.FilterMessage("ref view manager: build ended").All()[0].ContextMap()
	require.Equal(t, "ready", ended["outcome"])
	require.Contains(t, ended, "duration")
}

// The copy of a committed base gives way to every queued write, and the build waits
// for that copy: a build that writes while it waits keeps itself from starting.
func TestRefViewBuildThatWaitsWritesNothingAndKeepsItsClaim(t *testing.T) {
	f := newRefViewFixture(t)
	first, _ := f.commitTree(builderTreeB(), "B")
	second, _ := f.commitTree(map[string]string{"other.go": "package a\n\nfunc Other() {}\n"}, "C")
	f.setRef("refs/heads/feature", first)
	ctx := context.Background()

	gate := NewViewBuildGate()
	manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) {
		cfg.Gate, cfg.buildHeartbeat, cfg.buildLiveness = gate, 20*time.Millisecond, time.Second
	})
	defer func() { _ = manager.Close() }()
	waiting, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RefViewBuilding, waiting.State)
	require.Eventually(t, func() bool { return gate.Stats().InteractiveQueued == 1 }, 10*time.Second, 10*time.Millisecond)

	written := f.store.WALWriteMark()
	time.Sleep(2100 * time.Millisecond) // Longer than a claim without a sign of life lasts.
	require.Equal(t, written, f.store.WALWriteMark(), "a waiting build wrote to the store")

	again, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.Equal(t, waiting.BuildToken, again.BuildToken, "a second build took the claim of a waiting one")

	// The ref moves away and back, so the selection has to claim again.
	f.setRef("refs/heads/feature", second)
	moved, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.NotEqual(t, waiting.BuildToken, moved.BuildToken)
	f.setRef("refs/heads/feature", first)
	back, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	require.NoError(t, err)
	require.Equal(t, waiting.BuildToken, back.BuildToken, "a second build took the claim of a waiting one")

	gate.Open()
	require.Eventually(t, func() bool {
		view, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
		return err == nil && view.State == store_sqlite.RefViewReady
	}, 30*time.Second, 20*time.Millisecond)
}
