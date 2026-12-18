package indexer

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testutil/bareowner"
)

type legacyBareFixture struct {
	*lifecycleFixture
	bare, common, target, graphID string
	oldGeneration                 int64
}

// installBareOwnerPublisher gives the fixture the shared publisher that a daemon always runs.
func installBareOwnerPublisher(t *testing.T, f *lifecycleFixture) {
	t.Helper()
	installStartupPublisherRuntime(t, f)
	startupPublisher(t, f)
}

func newLegacyBareFixture(t *testing.T, nested bool) legacyBareFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	git := familyTestGit(t)
	root := familyTestRepo(t, git, filepath.Join(f.dir, "source"), map[string]string{"main.go": "package core\nfunc Native() {}\nfunc Caller() { Native() }\n", "excluded.go": "package core\nfunc Excluded() {}\n"})
	bare := filepath.Join(f.dir, "hub")
	common := bare
	if nested {
		common = filepath.Join(bare, ".git")
	}
	git("", "clone", "-q", "--bare", root, common)
	target := filepath.Join(f.dir, "target")
	git(common, "worktree", "add", "-q", target, "main")
	bare, common, target = pathkey.CanonicalExistingRoot(bare), pathkey.CanonicalExistingRoot(common), pathkey.CanonicalExistingRoot(target)
	writeFile(t, filepath.Join(target, "dirty.go"), "package core\nfunc Dirty() { Native() }\n")
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: bare, Name: "src", Exclude: []string{"excluded.go"}}))
	require.NoError(t, f.cm.Global().Save())
	family := FamilyIDFor(common)
	id := GraphIDFor("src")
	generation := bareowner.SeedPublished(t, f.store, bare, common, family, id, "src")
	f.store.AddNode(&graph.Node{ID: "src:legacy", RepoPrefix: "src", Kind: graph.KindFile, FilePath: "src/legacy.go"})
	installBareOwnerPublisher(t, f)
	return legacyBareFixture{f, bare, common, target, id, generation}
}

func TestBareOwnerSeedAndLoadedReloadRebuildBothViews(t *testing.T) {
	for _, tc := range []struct {
		name           string
		nested, loaded bool
	}{{"seed", true, false}, {"reload already loaded target", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLegacyBareFixture(t, tc.nested)
			ctx := t.Context()
			if tc.loaded {
				mapped, ok, err := f.mi.mapBareRootEntry(ctx, config.RepoEntry{Path: f.bare, Name: "src"})
				require.NoError(t, err)
				require.True(t, ok)
				_, err = f.mi.TrackRepoCtx(ctx, mapped)
				require.NoError(t, err)
				// A loaded target left behind by the failed seed is still serving the former corpus.
				f.store.AddNode(&graph.Node{ID: "src:legacy", RepoPrefix: "src", Kind: graph.KindFile, FilePath: "src/legacy.go"})
				_, err = f.lc.ApplyReload(ctx)
				require.NoError(t, err)
			} else {
				require.NoError(t, f.lc.Seed(ctx))
			}
			m, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, store_sqlite.BareOwnerComplete, m.Phase)
			require.NotEmpty(t, m.MutableReceipt)
			require.Greater(t, m.NewGenerationID, f.oldGeneration)
			g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, g.IsPrimaryBase)
			require.Equal(t, m.Target.CheckoutID, g.OwnerCheckoutID)
			require.Equal(t, m.NewGenerationID, g.ActiveGenerationID)
			require.Nil(t, f.store.GetNode("src:legacy"))
			require.NotEmpty(t, f.store.GetFileNodes("src/dirty.go"))
			require.NotEmpty(t, f.store.GetFileNodes("src/main.go"))
			require.Empty(t, f.store.GetFileNodes("src/excluded.go"))
			gen, found, err := f.catalog.GetViewGeneration(ctx, m.NewGenerationID)
			require.NoError(t, err)
			require.True(t, found)
			require.Zero(t, gen.BaseGenerationID)
			snap, err := gitstate.SampleDirty(ctx, f.target)
			require.NoError(t, err)
			require.Equal(t, snap.HeadTree, gen.TreeOID)
			checkCall := func(reader graph.Reader, caller string) {
				t.Helper()
				from, to := reader.FindNodesByName(caller), reader.FindNodesByName("Native")
				require.Len(t, from, 1)
				require.Len(t, to, 1)
				for _, e := range reader.GetOutEdges(from[0].ID) {
					if e.Kind == graph.EdgeCalls && e.To == to[0].ID {
						return
					}
				}
				t.Fatalf("missing call from %s to Native", caller)
			}
			checkCall(f.store, "Caller")
			checkCall(f.store, "Dirty")
			mat := graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.lc.ViewLeases(), Logger: f.lc.logger}
			base, err := mat.MaterializeRefView(ctx, f.graphID, gen.GenerationID)
			require.NoError(t, err)
			defer base.Close()
			require.Empty(t, base.Reader.GetFileNodes("src/dirty.go"))
			require.Empty(t, base.Reader.GetFileNodes("src/excluded.go"))
			require.True(t, f.watcher.isAttached("src"))
			checkCall(base.Reader, "Caller")
			require.NoError(t, f.lc.Seed(ctx))
			g, _, err = f.catalog.GetDedicatedGraph(ctx, f.graphID)
			require.NoError(t, err)
			require.Equal(t, m.NewGenerationID, g.ActiveGenerationID)
		})
	}
}

func TestBareOwnerDrainRestoresWhenRecordedMappingReturns(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	entry := f.cm.Global().ReposSnapshot()[0]
	m, ok, err := f.lc.stageBareOwner(ctx, 0, entry)
	require.NoError(t, err)
	require.True(t, ok)
	f.cm.Global().ReplaceRepos(nil)
	require.NoError(t, f.cm.Global().Save())
	f.restart()
	installBareOwnerPublisher(t, f.lifecycleFixture)
	pending, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "restore the recorded bare repository configuration")
	require.True(t, pending["src"])
	now, found, err := f.catalog.BareOwnerTransition(ctx, m.Graph.GraphID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, now.OperatorRequired)
	require.Equal(t, store_sqlite.BareOwnerDraining, now.Phase)
	require.NoError(t, f.cm.Global().AddRepo(entry))
	pending, err = f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestBareOwnerTransferredConflictNeverSwitchesToAnotherCheckout(t *testing.T) {
	f := newLegacyBareFixture(t, true)
	ctx := t.Context()
	entry := f.cm.Global().ReposSnapshot()[0]
	m, ok, err := f.lc.stageBareOwner(ctx, 0, entry)
	require.NoError(t, err)
	require.True(t, ok)
	m, err = f.catalog.TransferBareOwner(ctx, m, initialDedicatedBaseAuthorityToken(m.Graph.GraphID, m.Target), 1)
	require.NoError(t, err)
	git := familyTestGit(t)
	other := filepath.Join(f.dir, "other")
	git(f.common, "worktree", "add", "-q", "-b", "feature", other)
	git(f.common, "symbolic-ref", "HEAD", "refs/heads/feature")
	f.restart()
	installBareOwnerPublisher(t, f.lifecycleFixture)
	pending, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "restore the recorded bare repository configuration")
	require.True(t, pending["src"])
	r, _, err := f.catalog.BareOwnerTransition(ctx, m.Graph.GraphID)
	require.NoError(t, err)
	require.True(t, r.OperatorRequired)
	require.Equal(t, store_sqlite.BareOwnerRebuilding, r.Phase)
	g, _, err := f.catalog.GetDedicatedGraph(ctx, m.Graph.GraphID)
	require.NoError(t, err)
	require.Equal(t, m.Target.CheckoutID, g.OwnerCheckoutID)
	require.Zero(t, g.ActiveGenerationID)
	git(f.common, "symbolic-ref", "HEAD", "refs/heads/main")
	pending, err = f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestBareOwnerRejectsOnlyRemainingWorktreeFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse func(git func(string, ...string), f legacyBareFixture)
	}{
		{"HEAD branch has no worktree", func(git func(string, ...string), f legacyBareFixture) {
			git(f.common, "symbolic-ref", "HEAD", "refs/heads/elsewhere")
		}},
		{"sole checkout is detached", func(git func(string, ...string), f legacyBareFixture) { git(f.target, "checkout", "-q", "--detach") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLegacyBareFixture(t, false)
			tc.refuse(familyTestGit(t), f)
			pending, err := f.lc.RecoverPublishedBareOwners(t.Context())
			require.ErrorContains(t, err, "bare HEAD branch")
			require.Empty(t, pending)
			_, ok, err := f.catalog.BareOwnerTransition(t.Context(), f.graphID)
			require.NoError(t, err)
			require.False(t, ok)
			// Without a transfer record the entry keeps its pre-existing registration and reload reports the refusal.
			out, err := f.lc.ApplyReload(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, out.Errors)
			require.Zero(t, out.Added)
			require.NotNil(t, f.mi.GetMetadata("src"))
			_, ok, err = f.catalog.BareOwnerTransition(t.Context(), f.graphID)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestBareOwnerPermanentChangeAfterStagingWaitsForTheOperator(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(git func(string, ...string), f legacyBareFixture)
	}{
		{"configuration revision changed", func(_ func(string, ...string), f legacyBareFixture) {
			e := f.cm.Global().ReposSnapshot()[0]
			e.Exclude = append(e.Exclude, "other.go")
			f.cm.Global().ReplaceRepos([]config.RepoEntry{e})
		}},
		{"target checkout removed", func(git func(string, ...string), f legacyBareFixture) {
			git(f.common, "worktree", "remove", "--force", f.target)
		}},
		{"target checkout detached", func(git func(string, ...string), f legacyBareFixture) { git(f.target, "checkout", "-q", "--detach") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLegacyBareFixture(t, false)
			ctx := t.Context()
			m, ok, err := f.lc.stageBareOwner(ctx, 0, f.cm.Global().ReposSnapshot()[0])
			require.NoError(t, err)
			require.True(t, ok)
			tc.change(familyTestGit(t), f)
			require.NoError(t, f.cm.Global().Save())
			f.restart()
			installBareOwnerPublisher(t, f.lifecycleFixture)
			pending, err := f.lc.RecoverPublishedBareOwners(ctx)
			require.ErrorContains(t, err, "restore the recorded bare repository configuration")
			require.True(t, pending["src"])
			now, found, err := f.catalog.BareOwnerTransition(ctx, m.Graph.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, now.OperatorRequired)
			require.Equal(t, store_sqlite.BareOwnerDraining, now.Phase)
			g, _, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
			require.NoError(t, err)
			require.Equal(t, m.Source.CheckoutID, g.OwnerCheckoutID)
			roster, err := f.lc.ViewLeases().AcquireRepositoryRoster()
			require.NoError(t, err)
			defer roster.Release()
			require.Equal(t, []string{"src"}, roster.TransferringPrefixes())
		})
	}
}

func TestBareOwnerTargetEditedDuringRebuildCompletesWithoutReload(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits int
	}{{"retried in place", 1}, {"retried in the background", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLegacyBareFixture(t, false)
			ctx := t.Context()
			f.lc.bareOwnerRetryDelays = []time.Duration{time.Millisecond}
			edits := 0
			f.lc.bareOwnerRebuilt = func() {
				if edits < tc.edits {
					edits++
					writeFile(t, filepath.Join(f.target, "dirty.go"), fmt.Sprintf("package core\nfunc Dirty%d() { Native() }\n", edits))
				}
			}
			_, err := f.lc.RecoverPublishedBareOwners(ctx)
			if tc.edits == 1 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "target changed during the bare repository rebuild")
			}
			// Readers are admitted after the catalog completes, once the replacement watcher runs.
			require.Eventually(t, func() bool {
				m, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
				return err == nil && found && m.Phase == store_sqlite.BareOwnerComplete && len(f.lc.PendingBareOwnerTransitions()) == 0
			}, time.Minute, 10*time.Millisecond)
			require.NotEmpty(t, f.store.FindNodesByName(fmt.Sprintf("Dirty%d", tc.edits)))
		})
	}
}

func TestBareOwnerBackgroundRetryWaitsForTheOperatorAndStopsAtShutdown(t *testing.T) {
	armed := func(l *CheckoutLifecycle) bool {
		l.retryMu.Lock()
		defer l.retryMu.Unlock()
		return l.bareOwnerRetry != nil
	}
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	f.lc.bareOwnerRetryDelays = []time.Duration{time.Hour}
	edits := 0
	f.lc.bareOwnerRebuilt = func() {
		edits++
		writeFile(t, filepath.Join(f.target, "dirty.go"), fmt.Sprintf("package core\nfunc Dirty%d() { Native() }\n", edits))
	}
	_, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "target changed during the bare repository rebuild")
	require.True(t, armed(f.lc))
	f.lc.Cancel()
	require.False(t, armed(f.lc))

	g := newLegacyBareFixture(t, false)
	g.lc.bareOwnerRetryDelays = []time.Duration{time.Millisecond}
	m, ok, err := g.lc.stageBareOwner(ctx, 0, g.cm.Global().ReposSnapshot()[0])
	require.NoError(t, err)
	require.True(t, ok)
	familyTestGit(t)(g.target, "checkout", "-q", "--detach")
	_, err = g.lc.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "restore the recorded bare repository configuration")
	require.False(t, armed(g.lc))
	now, _, err := g.catalog.BareOwnerTransition(ctx, m.Graph.GraphID)
	require.NoError(t, err)
	require.True(t, now.OperatorRequired)
}

// A transfer that never commits must not leave the HEAD worktree tracked on its own.
func TestBareOwnerUncommittedTransferLeavesNoTargetIntent(t *testing.T) {
	activeTargetIntents := func(t *testing.T, f legacyBareFixture) []string {
		t.Helper()
		target, err := f.lc.checkoutByAdminName(t.Context(), FamilyIDFor(f.common), filepath.Base(f.target))
		require.NoError(t, err)
		require.NotNil(t, target)
		intents, err := f.catalog.ListTrackingIntents(t.Context(), target.CheckoutID)
		require.NoError(t, err)
		var ids []string
		for _, intent := range intents {
			if intent.Active {
				ids = append(ids, intent.IntentID)
			}
		}
		return ids
	}
	refuseAdmission := func(t *testing.T, f legacyBareFixture) {
		t.Helper()
		f.lc.repositoryAdmissionMu.Lock()
		f.lc.repositoryAdmissionsClosed = true
		f.lc.repositoryAdmissionMu.Unlock()
		_, ok, err := f.lc.stageBareOwner(t.Context(), 0, f.cm.Global().ReposSnapshot()[0])
		require.ErrorIs(t, err, graphview.ErrRepositoryAdmissionClosed)
		require.False(t, ok)
		f.lc.repositoryAdmissionMu.Lock()
		f.lc.repositoryAdmissionsClosed = false
		f.lc.repositoryAdmissionMu.Unlock()
	}
	stageAndCancel := func(t *testing.T, f legacyBareFixture) {
		t.Helper()
		m, ok, err := f.lc.stageBareOwner(t.Context(), 0, f.cm.Global().ReposSnapshot()[0])
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, activeTargetIntents(t, f), 1)
		require.NoError(t, f.catalog.CancelBareOwnerDrain(t.Context(), m))
	}
	t.Run("refused admission", func(t *testing.T) {
		f := newLegacyBareFixture(t, false)
		refuseAdmission(t, f)
		require.Empty(t, activeTargetIntents(t, f))
	})
	t.Run("cancelled before transfer", func(t *testing.T) {
		f := newLegacyBareFixture(t, false)
		stageAndCancel(t, f)
		require.Empty(t, activeTargetIntents(t, f))
	})
	t.Run("pre-existing intent is kept", func(t *testing.T) {
		f := newLegacyBareFixture(t, false)
		refuseAdmission(t, f) // allocates the target checkout without staging
		target, err := f.lc.checkoutByAdminName(t.Context(), FamilyIDFor(f.common), filepath.Base(f.target))
		require.NoError(t, err)
		require.NoError(t, f.catalog.UpsertTrackingIntent(t.Context(), store_sqlite.TrackingIntent{IntentID: "kept", CheckoutID: target.CheckoutID, SourceKind: TrackSourceConfig, SourceLocator: f.target, Active: true}))
		stageAndCancel(t, f)
		require.Equal(t, []string{"kept"}, activeTargetIntents(t, f))
	})
}

// If bare-owner mutable rebuild deletes the live indexer for a loaded target
// and then fails eviction before reinstalling via TrackRepoCtx, the stopped
// owner's bound recovery-relations debt must still be released exactly once,
// unrelated debt must stay untouched, and the transfer's route and fence must
// keep reporting pending.
func TestBareOwnerRebuildFailureBeforeReinstallReleasesStoppedRecoveryDebt(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	f.lc.bareOwnerRetryDelays = []time.Duration{time.Hour}
	t.Cleanup(f.lc.Cancel)

	// Load the target checkout (matching the loaded-target reload fixture).
	mapped, ok, err := f.mi.mapBareRootEntry(ctx, config.RepoEntry{Path: f.bare, Name: "src"})
	require.NoError(t, err)
	require.True(t, ok)
	_, err = f.mi.TrackRepoCtx(ctx, mapped)
	require.NoError(t, err)
	srcIdx := f.mi.GetIndexer("src")
	require.NotNil(t, srcIdx)

	// Track an unrelated repository with its own bound recovery debt.
	otherDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(otherDir, "main.go"), []byte("package other\nfunc Keep() {}\n"), 0o644))
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: otherDir, Name: "other"}))
	require.NoError(t, f.cm.Global().Save())
	_, err = f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: otherDir, Name: "other"})
	require.NoError(t, err)
	otherIdx := f.mi.GetIndexer("other")
	require.NotNil(t, otherIdx)

	f.mi.CompleteStartupRelations()
	require.False(t, f.mi.RelationsPending())

	// Bind stopped recovery debt to both "src" and unrelated "other".
	var srcReleased, otherReleased atomic.Int32
	finishSrc := f.mi.BeginRecoveryRelations()
	require.True(t, f.mi.BindRecoveryRelationsOwner("src", srcIdx, func() {
		srcReleased.Add(1)
		finishSrc()
	}))
	finishOther := f.mi.BeginRecoveryRelations()
	require.True(t, f.mi.BindRecoveryRelationsOwner("other", otherIdx, func() {
		otherReleased.Add(1)
		finishOther()
	}))
	require.True(t, f.mi.RelationsPending())

	// Fail EvictBareOwnerMutableWithRestubs right after rebuildBareOwnerMutable
	// deletes mi.indexers["src"] and before TrackRepoCtx reinstalls it.
	db, err := sql.Open("sqlite", f.dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_fail_src_evict BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'src' BEGIN SELECT RAISE(ABORT, 'injected bare-owner eviction failure'); END`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	t.Cleanup(func() {
		dropDB, dropErr := sql.Open("sqlite", f.dbPath)
		if dropErr == nil {
			_, _ = dropDB.Exec(`DROP TRIGGER IF EXISTS test_fail_src_evict`)
			_ = dropDB.Close()
		}
	})

	out, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, out.Errors, "bare-owner rebuild must fail at eviction before reinstall")
	require.Contains(t, out.Errors[0], "injected bare-owner eviction failure")
	require.Nil(t, f.mi.GetIndexer("src"), "failed eviction must return before TrackRepoCtx reinstalls src")

	// 1. Stopped debt for "src" released exactly once.
	require.Equal(t, int32(1), srcReleased.Load(), "bare-owner delete must release src's bound recovery debt exactly once")

	// 2. Unrelated debt for "other" is unchanged.
	require.Equal(t, int32(0), otherReleased.Load(), "unrelated repository debt must remain bound")
	require.True(t, f.mi.RelationsPending(), "unrelated repository debt must keep RelationsPending set")
	f.mi.UnbindRecoveryRelationsOwner("other", otherIdx)
	finishOther()
	require.False(t, f.mi.RelationsPending(), "clearing unrelated debt must leave RelationsPending false (confirming src debt already cleared)")

	// 3. The route and fence for the failed transfer still report pending.
	pending := f.lc.PendingBareOwnerTransitions()
	require.Len(t, pending, 1)
	require.Equal(t, "src", pending[0].Graph.RepoPrefix)
	require.Equal(t, store_sqlite.BareOwnerRebuilding, pending[0].Phase)

	scopeLease, fencePending := f.lc.AcquireBareOwnerReadScope(f.lc.ViewLeases())
	scopeLease.Release()
	require.Len(t, fencePending, 1)
	require.Equal(t, "src", fencePending[0].Graph.RepoPrefix)

	roster, err := f.lc.ViewLeases().AcquireRepositoryRoster()
	require.NoError(t, err)
	defer roster.Release()
	require.Equal(t, []string{"src"}, roster.TransferringPrefixes())

	marker, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.BareOwnerRebuilding, marker.Phase)

	g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Zero(t, g.ActiveGenerationID, "failed transfer must not publish a completed base generation")
}
