//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// A coordinator that has just come up finds the route an earlier one left
// behind. What changed in the worktree since then is not in that route, so a
// text search waits until the coordinator has looked at the files itself, and
// is refused with a reason when that takes too long. It never answers from the
// old file list.

const firstLookMarker = "changed-without-a-coordinator"

// firstLookFound runs one text search and returns the paths it answered.
func firstLookFound(t *testing.T, l *CheckoutLifecycle, checkoutID, query string) []string {
	t.Helper()
	answer, err := l.SearchCheckoutText(t.Context(), CheckoutTextQuery{CheckoutID: checkoutID, Query: query})
	require.NoError(t, err)
	require.True(t, answer.Served, "the search was refused: %q", answer.Unserved)
	return grepPaths(answer.Matches)
}

// firstLookMovesMain commits a change in the main checkout and indexes it.
func firstLookMovesMain(t *testing.T, f *coordinatorFixture) {
	t.Helper()
	builderWriteFile(t, f.primary, "core.go", propagationCoreC2)
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "body edit")
	builderIndex(t, f.store, f.primary)
	f.movePrimaryHead(t, builderGit(t, f.primary, "rev-parse", "HEAD^{tree}"))
}

// TestTextSearchAfterARestartSeesWhatChangedMeanwhile changes a worktree that
// no coordinator follows, and makes a text search the first request after it.
func TestTextSearchAfterARestartSeesWhatChangedMeanwhile(t *testing.T) {
	later := func(t *testing.T, root string) {
		writeFile(t, filepath.Join(root, "later.go"), "package a\n\n// "+firstLookMarker+"\nfunc Later() {}\n")
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string)
		query  string
		want   []string
	}{
		{"a new file, only saved", later, firstLookMarker, []string{"later.go"}},
		{"a new file, committed", func(t *testing.T, root string) {
			later(t, root)
			runGit(t, root, "add", "later.go")
			runGit(t, root, "commit", "-q", "-m", "later")
		}, firstLookMarker, []string{"later.go"}},
		{"a renamed file", func(t *testing.T, root string) {
			require.NoError(t, os.Rename(filepath.Join(root, "marker.go"), filepath.Join(root, "moved.go")))
		}, dormantMarker("changed-wt"), []string{"moved.go"}},
		{"a deleted file", func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, "marker.go")))
		}, dormantMarker("changed-wt"), []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			defer f.close()
			id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "changed-wt")[0]
			checkout, found, err := f.catalog.GetCheckout(t.Context(), id)
			require.NoError(t, err)
			require.True(t, found)
			tc.change(t, checkout.RootPath)

			// Long, so a slow machine does not decide the test.
			f.lc.SetSearchActivationWait(30 * time.Second)
			require.Equal(t, tc.want, firstLookFound(t, f.lc, id, tc.query))
		})
	}
}

// TestTextSearchAfterARestartAnswersAnUnchangedWorktree is the most common
// case: nothing changed while the daemon was stopped. The search is answered
// although the build lane is taken, and the route stays what it was.
func TestTextSearchAfterARestartAnswersAnUnchangedWorktree(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "unchanged-wt")[0]
	gate := NewViewBuildGate()
	gate.Open()
	f.lc.SetBuildGate(gate)
	release, err := gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	defer release()
	before, _ := f.routeOf(id)

	f.lc.SetSearchActivationWait(30 * time.Second)
	require.Equal(t, []string{"marker.go"}, firstLookFound(t, f.lc, id, dormantMarker("unchanged-wt")))
	after, _ := f.routeOf(id)
	require.Equal(t, before, after, "an unchanged worktree was indexed again")
}

// TestTextSearchWaitsUntilTheRouteDescribesTheFirstLook holds the first build
// of a new coordinator between its look at the files and the publication. The
// coordinator knows the files by then, but the route still names the old
// layer: a search in this window is refused with the reason, and answered once
// the build is published. Only one search waits its full time for that.
func TestTextSearchWaitsUntilTheRouteDescribesTheFirstLook(t *testing.T) {
	f := newCoordinatorFixture(t)
	first := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, first)
	require.NoError(t, first.Close())
	worktreeWrite(t, f.worktree, "later.go", "package fixture\n\n// "+firstLookMarker+"\nfunc Later() {}\n")

	held, publish := make(chan struct{}), make(chan struct{})
	reached, release := sync.OnceFunc(func() { close(held) }), sync.OnceFunc(func() { close(publish) })
	defer release()
	next := f.coordinator(t, CheckoutCoordinatorConfig{dirtyBarrier: func() {
		reached()
		<-publish
	}})
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: next}}
	next.Signal("first cycle")
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("fixture: the first build never reached its publication")
	}
	require.NotEmpty(t, next.dirtyKey(), "fixture: the build is held before the look at the files")

	refused := func(ctx context.Context) {
		t.Helper()
		answer, err := lifecycle.SearchCheckoutText(ctx, CheckoutTextQuery{CheckoutID: f.checkoutID, Query: firstLookMarker})
		require.NoError(t, err)
		require.False(t, answer.Served, "answered %v from the old file list", grepPaths(answer.Matches))
		require.Equal(t, searchUnservedIndexing, answer.Unserved)
	}
	// search_symbols and explore give a text query a few milliseconds only:
	// the caller's deadline ends the wait, not the search's own bound.
	lifecycle.SetSearchActivationWait(time.Minute)
	short, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	started := time.Now()
	refused(short)
	require.Less(t, time.Since(started), 30*time.Second)
	require.False(t, next.textWaitSpent.Load(), "a caller with little time spent the wait for everybody")

	const bound = 200 * time.Millisecond
	lifecycle.SetSearchActivationWait(bound)
	started = time.Now()
	refused(t.Context())
	require.GreaterOrEqual(t, time.Since(started), bound, "the first search gave up before its bound")
	lifecycle.SetSearchActivationWait(time.Minute)
	started = time.Now()
	refused(t.Context())
	require.Less(t, time.Since(started), 30*time.Second, "a later search waited again")

	release()
	require.Eventually(t, func() bool { return !next.textUnchecked.Load() }, 30*time.Second, 5*time.Millisecond,
		"the first look never came to an end")
	require.Equal(t, []string{"later.go"}, firstLookFound(t, lifecycle, f.checkoutID, firstLookMarker))
}

// TestOnlyTheFirstLookOutdatesAView: a view selected before the first look can
// lack files an answer names, and a smaller route epoch tells it apart. Later
// changes to the route don't: every view selected since then has them.
func TestOnlyTheFirstLookOutdatesAView(t *testing.T) {
	f := newCoordinatorFixture(t)
	first := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, first)
	require.NoError(t, first.Close())
	before := f.route().RouteEpoch

	next := f.coordinator(t, CheckoutCoordinatorConfig{})
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: next}}
	lookEpoch := func(file string) int64 {
		t.Helper()
		worktreeWrite(t, f.worktree, file, "package fixture\n\n// "+firstLookMarker+"\n")
		coordinatorReconcile(t, next)
		answer, err := lifecycle.SearchCheckoutText(t.Context(), CheckoutTextQuery{CheckoutID: f.checkoutID, Query: firstLookMarker})
		require.NoError(t, err)
		require.Contains(t, grepPaths(answer.Matches), file)
		return answer.LookEpoch
	}
	look := lookEpoch("later.go")
	require.Greater(t, look, before)
	require.Equal(t, f.route().RouteEpoch, look)
	require.Equal(t, look, lookEpoch("latest.go"))
	require.Greater(t, f.route().RouteEpoch, look, "fixture: the second file did not move the route")
}

// TestAPostponedBaseChangeCountsAsTheFirstLook: the main checkout moved on
// while no coordinator followed the worktree. The first cycle leaves the
// worktree's layers as they are until it is used, and they still describe its
// files.
func TestAPostponedBaseChangeCountsAsTheFirstLook(t *testing.T) {
	f := newCoordinatorFixture(t)
	worktreeWrite(t, f.worktree, "island.go", "package fixture\n\n// "+firstLookMarker+"\nfunc Island() {}\n")
	first := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, first)
	require.NoError(t, first.Close())
	firstLookMovesMain(t, f)

	next := f.coordinator(t, CheckoutCoordinatorConfig{})
	out := coordinatorReconcile(t, next)
	require.True(t, out.RebaseDeferred, "fixture: the base change was not postponed: %+v", out)
	require.NotEmpty(t, next.dirtyKey(), "a kept search index is adopted by the fingerprint of this look")
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: next}}
	lifecycle.SetSearchActivationWait(200 * time.Millisecond)
	require.Equal(t, []string{"island.go"}, firstLookFound(t, lifecycle, f.checkoutID, firstLookMarker))
}

// TestAnOldLayerThatListsTheFilesCountsAsTheFirstLook: after an upgrade every
// layer has to be built again. Until then the old one still lists the files of
// a worktree that did not change, so a text search does not wait for the build.
// It does wait when a file was saved, or when other files may be left out now.
func TestAnOldLayerThatListsTheFilesCountsAsTheFirstLook(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *coordinatorFixture, *CheckoutCoordinator)
		atOnce bool
		want   []string
	}{
		{"nothing else changed", func(*testing.T, *coordinatorFixture, *CheckoutCoordinator) {},
			true, []string{"island.go"}},
		{"the main checkout moved on", func(t *testing.T, f *coordinatorFixture, _ *CheckoutCoordinator) {
			firstLookMovesMain(t, f)
		}, true, []string{"island.go"}},
		{"a file was saved meanwhile", func(t *testing.T, f *coordinatorFixture, _ *CheckoutCoordinator) {
			worktreeWrite(t, f.worktree, "later.go", "package fixture\n\n// "+firstLookMarker+"\nfunc Later() {}\n")
		}, false, []string{"island.go", "later.go"}},
		{"the configuration changed", func(_ *testing.T, _ *coordinatorFixture, c *CheckoutCoordinator) {
			c.configHash += "-reloaded"
		}, false, []string{"island.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			worktreeWrite(t, f.worktree, "island.go", "package fixture\n\n// "+firstLookMarker+"\nfunc Island() {}\n")
			first := f.coordinator(t, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, first)
			require.NoError(t, first.Close())

			next := f.coordinator(t, CheckoutCoordinatorConfig{})
			next.resolverVersion += "-upgraded"
			tc.change(t, f, next)
			_, settled := next.settledWithoutBuild(t.Context())
			require.False(t, settled, "the old layer still has to be built again")
			require.Equal(t, tc.atOnce, !next.textUnchecked.Load())
			if !tc.atOnce {
				// The lifecycle does this when it installs a coordinator.
				next.Signal("first cycle")
			}
			lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: next}}
			lifecycle.SetSearchActivationWait(30 * time.Second)
			require.Equal(t, tc.want, firstLookFound(t, lifecycle, f.checkoutID, firstLookMarker))
		})
	}
}

// TestADemotionCountsAsTheFirstLook: a worktree that goes back to the main
// checkout's graph gets its route from a build that has just read the files.
// Nothing starts another cycle after it, so a search must not wait for one.
func TestADemotionCountsAsTheFirstLook(t *testing.T) {
	f := newFamilyFixture(t, "demoted-text")
	defer f.close()
	worktreeWrite(t, f.worktree, "later.go", "package a\n\n// "+firstLookMarker+"\nfunc Later() {}\n")
	tracked, err := f.lc.Register(t.Context(), config.RepoEntry{Path: f.worktree}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	result, err := f.lc.Untrack(t.Context(), f.worktree)
	require.NoError(t, err)
	require.True(t, result.Demoted)

	f.lc.SetSearchActivationWait(50 * time.Millisecond)
	require.Equal(t, []string{"later.go"}, firstLookFound(t, f.lc, tracked.CheckoutID, firstLookMarker))
}

// TestADemotionReadsTheRestOfALargeTree: more changed files than one build
// reads at once. The build of the demotion holds one batch, which is not the
// first look yet, and the coordinator goes on with the next one by itself.
func TestADemotionReadsTheRestOfALargeTree(t *testing.T) {
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })
	f := newCoordinatorFixture(t)
	want := []string{"later1.go", "later2.go", "later3.go", "later4.go"}
	for i, name := range want {
		worktreeWrite(t, f.worktree, name, fmt.Sprintf("package fixture\n\n// %s\nfunc Later%d() {}\n", firstLookMarker, i+1))
	}
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	out, err := c.RehomeTo(t.Context(), f.graphID)
	require.NoError(t, err)
	require.Positive(t, out.DirtyBatchRemaining, "the files that are still missing were not reported")
	require.Eventually(t, func() bool { return !c.textUnchecked.Load() }, 30*time.Second, 5*time.Millisecond,
		"nothing went on with the next batch")
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	require.Equal(t, want, firstLookFound(t, lifecycle, f.checkoutID, firstLookMarker))
}

// TestWhichCyclesCountAsTheFirstLook: only a cycle that left the route
// describing all the files it found ends the wait of a text search.
func TestWhichCyclesCountAsTheFirstLook(t *testing.T) {
	for name, tc := range map[string]struct {
		out    CheckoutCycle
		counts bool
	}{
		"the route describes the files": {CheckoutCycle{DirtyGenerationID: 7}, true},
		"a postponed base change":       {CheckoutCycle{RebaseDeferred: true}, true},
		"one batch of a large tree":     {CheckoutCycle{DirtyGenerationID: 7, DirtyBatchRemaining: 1, Rescheduled: true}, false},
		"only the commit layer":         {CheckoutCycle{CommitGenerationID: 6, Rescheduled: true}, false},
		"the files are still changing":  {CheckoutCycle{Rescheduled: true, Held: true}, false},
		"a failed cycle":                {CheckoutCycle{DirtyGenerationID: 7, Err: errors.New("disk full")}, false},
	} {
		c := &CheckoutCoordinator{}
		c.textUnchecked.Store(true)
		c.noteTextLook(tc.out)
		assert.Equal(t, tc.counts, !c.textUnchecked.Load(), name)
	}
}

// TestTextSearchMovesTheFirstLookForwardOnce: the coordinator runs, but its
// first cycle has not come to an end. A search asks once for it to go first,
// and does not answer when the wait runs out.
func TestTextSearchMovesTheFirstLookForwardOnce(t *testing.T) {
	tl, asked := dormantWaitLifecycle(t, nil, func(*CheckoutLifecycle, string) bool { return true })
	tl.add("starting", 0).textUnchecked.Store(true)
	tl.SetSearchActivationWait(10 * checkoutTextResumePoll)
	coordinator, why := tl.coordinatorForText(t.Context(), "starting")
	assert.Nil(t, coordinator)
	assert.Equal(t, searchUnservedIndexing, why)
	assert.Equal(t, []string{"starting: text search before the first look at the files"}, *asked)
}

// TestTextSearchNamesTheMissingWorkingTreeLayer: while the commit layer is
// replaced, the route names no working-tree layer. The refusal says that the
// worktree is being indexed again, not only that nothing indexes it. That
// holds for a layer that goes while the search prepares, too, but not for a
// coordinator that is being stopped.
func TestTextSearchNamesTheMissingWorkingTreeLayer(t *testing.T) {
	withdraw := func(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) {
		route := f.route()
		require.NoError(t, c.clearDirtySlot(t.Context(), &route))
	}
	stop := func(_ *testing.T, _ *coordinatorFixture, c *CheckoutCoordinator) { c.Cancel() }
	for _, tc := range []struct {
		name      string
		change    func(*testing.T, *coordinatorFixture, *CheckoutCoordinator)
		meanwhile bool
		want      string
	}{
		{"no layer from the start", withdraw, false, searchUnservedIndexing},
		{"the layer goes meanwhile", withdraw, true, searchUnservedIndexing},
		{"the coordinator stops meanwhile", stop, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			c := f.coordinator(t, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, c)
			lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
			var answer CheckoutTextAnswer
			var err error
			search := func() {
				answer, err = lifecycle.SearchCheckoutText(t.Context(), CheckoutTextQuery{CheckoutID: f.checkoutID, Query: "func Helper"})
			}
			if tc.meanwhile {
				// A search takes this lock after it has seen the layer and
				// before it reads any file.
				c.textMu.Lock()
				unlock := sync.OnceFunc(c.textMu.Unlock)
				defer unlock()
				done := make(chan struct{})
				go func() {
					defer close(done)
					search()
				}()
				require.Eventually(t, func() bool { return c.textUsedAt.Load() != 0 }, 30*time.Second, time.Millisecond)
				tc.change(t, f, c)
				unlock()
				<-done
			} else {
				tc.change(t, f, c)
				search()
			}
			require.NoError(t, err)
			require.False(t, answer.Served, "answered %v", grepPaths(answer.Matches))
			require.Equal(t, tc.want, answer.Unserved)
		})
	}
}
