//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A store must settle back to the same size after every cycle of: add a linked
// worktree, commit and edit in it, move the primary's base onto a new root,
// stop using the worktree. A worktree that is removed gives everything back; one
// that merely went quiet has no coordinator left to recompose it, and must not
// hold a full copy of the repository per re-root. When retirement is held off by
// a write-ahead log that never resets, the debt waits, and one reset is enough
// to clear it: nothing in it is still referenced.
func TestWorktreeCyclesKeepTheStoreFlat(t *testing.T) {
	const cycles = 6
	for _, tc := range []struct {
		name    string
		remove  bool
		walHeld bool
	}{{"removed", true, false}, {"quiet", false, false}, {"quiet with the log held", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdvanceFixture(t, "grow")
			ctx := context.Background()
			gate := NewViewBuildGate()
			gate.Open()
			f.lc.SetBuildGate(gate)
			core, logs := observer.New(zap.DebugLevel)
			f.lc.logger = zap.New(core)
			// Generations and files are dated by the real clock.
			f.clock.advance(time.Since(f.clock.Now()))
			for i := range 20 {
				writeFile(t, filepath.Join(f.root, fmt.Sprintf("p%d.go", i)), fmt.Sprintf("package a\n\nfunc P%d() { A() }\n", i))
			}
			f.commit(t, "seed.go", "package a\n", "seed")
			f.reconcileAndWait(t)

			f.lc.walBytes = func() int64 {
				if tc.walHeld {
					return deferredRetirementWALPause + 1
				}
				return 0
			}
			var generations, rows []int
			var first string
			for c := range cycles {
				name := fmt.Sprintf("wt-%d", c)
				root := f.worktreeOf(f.root, name)
				_, err := f.lc.SweepDeferredRetirement(ctx)
				require.NoError(t, err)
				id := f.automaticCheckoutID(f.checkoutOf(f.prefix).FamilyID, name)
				if c == 0 {
					first = id
				}
				f.activateAndWait(id)
				runGit(t, root, "add", "-A")
				runGit(t, root, "commit", "-q", "-m", name)
				writeFile(t, filepath.Join(root, "dirty.go"), fmt.Sprintf("package a\n\nfunc D%d() {}\n", c))
				f.runCoordinator(id)
				require.Equal(t, store_sqlite.RouteActive, f.mustRoute(id).State)
				if c%2 == 0 {
					require.True(t, f.lc.parkCoordinator(ctx, id, lifecycleCoordinator(t, f.lc, id), "idle"))
				} else {
					f.lc.dropCoordinator(id) // dormant, as after a restart
				}

				// A sibling joining the workspace moves the dependency revision, so
				// the next advance is a new root rather than a delta.
				sibling := f.gitRepo(fmt.Sprintf("sib%d", c))
				_, err = f.lc.Register(ctx, config.RepoEntry{
					Path: sibling, Workspace: f.mi.GetIndexer(f.prefix).WorkspaceID(),
				}, TrackSourceCLI)
				require.NoError(t, err)
				f.commit(t, "main.go", fmt.Sprintf("package a\n\nfunc M%d() {}\n", c), "main")
				f.reconcileAndWait(t)
				if tc.remove {
					runGit(t, f.root, "worktree", "remove", "--force", root)
				}
				for range 3 {
					f.clock.advance(20 * time.Minute)
					_, err = f.lc.SweepDeferredRetirement(ctx)
					require.NoError(t, err)
					_, err = f.lc.ReleaseIdleCheckouts(ctx)
					require.NoError(t, err)
					if tc.walHeld {
						_, _, err = f.lc.SweepDeferredRetirements(ctx)
						require.NoError(t, err)
					} else {
						f.drainRetirements(t)
					}
				}
				g, n := f.storedPayload(t)
				generations, rows = append(generations, g), append(rows, n)
			}
			if tc.walHeld {
				require.Zero(t, f.retiredGenerations(t), "retirement wrote over the log's limit")
				t.Logf("held by the log: generations %v rows %v", generations, rows)
				tc.walHeld = false
				f.drainRetirements(t)
				g, n := f.storedPayload(t)
				t.Logf("after one reset: generations %d rows %d", g, n)
				require.Equal(t, 1, g, "a generation is still referenced")
				require.LessOrEqual(t, n, rows[0]/2)
				return
			}
			parked := logs.FilterMessage("indexer: retirement parked a still-referenced generation").Len()
			completed := f.retiredGenerations(t)
			t.Logf("generations %v rows %v parked %d completed %d", generations, rows, parked, completed)
			require.LessOrEqual(t, float64(rows[cycles-1]), 1.1*float64(rows[0]), "stored rows grow: %v", rows)
			require.LessOrEqual(t, generations[cycles-1], generations[0], "generations grow: %v", generations)
			require.LessOrEqual(t, parked, completed, "more retirements were refused than finished")
			lines := logs.FilterMessage("checkout lifecycle generation retirement completed").All()
			require.Len(t, lines, completed, "a finished retirement was not logged")
			for _, line := range lines {
				if fields := line.ContextMap(); fields["kind"] == DedicatedBaseGenerationKind {
					require.Equal(t, zap.InfoLevel, line.Level)
					require.Equal(t, f.prefix, fields["repo"])
					require.Positive(t, fields["rows_deleted"])
					require.Positive(t, fields["elapsed_seconds"])
				}
			}

			if !tc.remove {
				// The released worktree comes back exact on its next use.
				f.activateAndWait(first)
				f.runCoordinator(first)
				view := f.materialize(first)
				defer view.Close()
				require.NotEmpty(t, view.Reader.FindNodesByName("D0"), "its own uncommitted edit")
				require.Empty(t, view.Reader.FindNodesByName("M5"), "a commit it never had")
			}
		})
	}
}

// A quiet worktree on a replaced base keeps its layers while it was used
// recently, and a reader that opened its view before the release reads the same
// graph until it closes; only then do the base and the layers go.
func TestQuietWorktreeReleaseWaitsForUseAndReaders(t *testing.T) {
	f := newAdvanceFixture(t, "quiet")
	ctx := context.Background()
	f.clock.advance(time.Since(f.clock.Now()))
	f.commit(t, "seed.go", "package a\n", "seed")
	f.reconcileAndWait(t)
	root := f.worktreeOf(f.root, "wt")
	_, err := f.lc.SweepDeferredRetirement(ctx)
	require.NoError(t, err)
	id := f.automaticCheckoutID(f.checkoutOf(f.prefix).FamilyID, "wt")
	f.activateAndWait(id)
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-q", "-m", "wt")
	writeFile(t, filepath.Join(root, "dirty.go"), "package a\n\nfunc Dirty() {}\n")
	f.runCoordinator(id)
	require.True(t, f.lc.parkCoordinator(ctx, id, lifecycleCoordinator(t, f.lc, id), "idle"))
	oldBase := f.activeGeneration(t)
	before := f.mustRoute(id)

	pass := func(ahead time.Duration) []string {
		f.clock.advance(ahead)
		released, err := f.lc.ReleaseIdleCheckouts(ctx)
		require.NoError(t, err)
		// Under an open reader the work stays pending, so count passes.
		for range 60 {
			_, _, err := f.lc.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
		}
		return released
	}
	present := func(generation int64) bool {
		_, found, err := f.catalog.GetViewGeneration(ctx, generation)
		require.NoError(t, err)
		return found
	}

	require.Empty(t, pass(20*time.Minute), "its base is the current one, however long it is unused")

	sibling := f.gitRepo("sib")
	_, err = f.lc.Register(ctx, config.RepoEntry{Path: sibling, Workspace: f.mi.GetIndexer(f.prefix).WorkspaceID()}, TrackSourceCLI)
	require.NoError(t, err)
	f.commit(t, "main.go", "package a\n\nfunc Main() {}\n", "main")
	f.reconcileAndWait(t)
	require.NotEqual(t, oldBase, f.activeGeneration(t))

	f.lc.idle.noteUse(id, f.clock.Now().Add(20*time.Minute))
	require.Empty(t, pass(20*time.Minute), "it was just used")
	require.Equal(t, before, f.mustRoute(id))
	require.True(t, present(oldBase))

	require.NoError(t, f.lc.store.EnsureRowCounters(ctx))
	// Status names the worktree, while another connection holds a write open.
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	require.NoError(t, err)
	defer db.Close()
	write, err := db.Begin()
	require.NoError(t, err)
	statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	health, err := f.lc.ViewsHealth(statusCtx)
	cancel()
	require.NoError(t, write.Rollback())
	require.NoError(t, err)
	var stored RepositoryStoredCopies
	for _, repo := range health.StoredCopies {
		if repo.Repo == f.prefix {
			stored = repo
		}
	}
	require.NotNil(t, stored.LiveCorpus)
	require.Positive(t, stored.LiveCorpus.Nodes)
	require.Len(t, stored.Copies, 2)
	require.Equal(t, f.activeGeneration(t), stored.Copies[0].GenerationID)
	require.Equal(t, StoredCopyActive, stored.Copies[0].Reason)
	replaced, _, err := f.catalog.GetViewGeneration(ctx, oldBase)
	require.NoError(t, err)
	require.Equal(t, replaced.BaseGenerationID, stored.Copies[1].GenerationID, "the full copy under the replaced base")
	require.Equal(t, StoredCopyWorktree, stored.Copies[1].Reason)
	worktree, _, err := f.catalog.GetCheckout(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []StoredCopyWorktreeHolder{{CheckoutID: id, RootPath: worktree.RootPath, Dormant: true}},
		stored.Copies[1].Worktrees)
	require.NotNil(t, stored.Copies[1].Cost)
	require.Positive(t, stored.Copies[1].Cost.Nodes)

	view := f.materialize(id)
	require.Equal(t, []string{id}, pass(20*time.Minute))
	require.Equal(t, store_sqlite.RoutePending, f.mustRoute(id).State)
	for _, generation := range []int64{oldBase, before.CommitGenerationID, before.DirtyGenerationID} {
		require.True(t, present(generation), "generation %d went under an open reader", generation)
	}
	require.NotEmpty(t, view.Reader.FindNodesByName("Dirty"))
	require.Empty(t, view.Reader.FindNodesByName("Main"))
	view.Close()

	pass(20 * time.Minute)
	for _, generation := range []int64{oldBase, before.CommitGenerationID, before.DirtyGenerationID} {
		require.False(t, present(generation), "generation %d has no reader left", generation)
	}
}

func (f *advanceFixture) mustRoute(id string) store_sqlite.CheckoutRoute {
	f.t.Helper()
	route, found := f.routeOf(id)
	require.True(f.t, found)
	return route
}

// drainRetirements runs the deferred worker's passes until nothing is pending.
func (f *advanceFixture) drainRetirements(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, pending, err := f.lc.SweepDeferredRetirements(context.Background())
		require.NoError(t, err)
		return !pending
	}, 30*time.Second, time.Millisecond)
}

// storedPayload counts the generations and the rows they hold, the owner's
// live corpus excluded.
func (f *advanceFixture) storedPayload(t *testing.T) (generations, rows int) {
	t.Helper()
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRow(`SELECT count(*),
 (SELECT count(*) FROM nodes WHERE view_gen > 0) + (SELECT count(*) FROM edges WHERE view_gen > 0)
 FROM view_generations`).Scan(&generations, &rows))
	return generations, rows
}

// retiredGenerations is how many of the ids ever issued no longer have a row.
func (f *advanceFixture) retiredGenerations(t *testing.T) (retired int) {
	t.Helper()
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRow(`SELECT max(generation_id) - count(*) FROM view_generations`).Scan(&retired))
	return retired
}
