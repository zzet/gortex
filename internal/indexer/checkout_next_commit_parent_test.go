//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// nextCommitCheckout is one linked checkout whose branch these tests move from
// commit to commit.
type nextCommitCheckout struct {
	f    *committedBaseFixture
	c    *CheckoutCoordinator
	root string
	gate *ViewBuildGate // of the coordinator reopen makes
}

func newNextCommitCheckout(t *testing.T, f *committedBaseFixture, name string) *nextCommitCheckout {
	t.Helper()
	c, root := f.pinDependent(t, name)
	return &nextCommitCheckout{f: f, c: c, root: root}
}

func (b *nextCommitCheckout) write(t *testing.T, prefix string, from, count int, body string) {
	t.Helper()
	for i := from; i < from+count; i++ {
		builderWriteFile(t, b.root, fmt.Sprintf("%s%03d.go", prefix, i),
			fmt.Sprintf("package fixture\n\nfunc %s%03d() {\n\t%s\n}\n", prefix, i, body))
	}
}

func (b *nextCommitCheckout) commit(t *testing.T, message string) string {
	t.Helper()
	builderGit(t, b.root, "add", "-A")
	builderGit(t, b.root, "commit", "-m", message)
	return builderGit(t, b.root, "rev-parse", "HEAD")
}

func (b *nextCommitCheckout) moveTo(t *testing.T, commit string) {
	t.Helper()
	builderGit(t, b.root, "reset", "--hard", commit)
}

// settle runs one cycle and returns it with the commit layer it routed.
func (b *nextCommitCheckout) settle(t *testing.T) (CheckoutCycle, store_sqlite.ViewGeneration) {
	t.Helper()
	out := b.c.reconcile(t.Context())
	if out.Err != nil || out.Rescheduled || out.Deferred {
		t.Fatalf("the cycle did not settle: %+v", out)
	}
	row, found := b.f.generation(b.f.routeOf(t, b.c.checkoutID).CommitGenerationID)
	if !found {
		t.Fatal("the routed commit layer is not in the catalog")
	}
	return out, row
}

// build is settle for a commit no layer describes yet.
func (b *nextCommitCheckout) build(t *testing.T) store_sqlite.ViewGeneration {
	t.Helper()
	out, row := b.settle(t)
	if !out.CommitBuilt {
		t.Fatalf("a new commit was not built: %+v", out)
	}
	return row
}

// reopen replaces the coordinator the way a daemon restart does: nothing but
// the catalog survives. The new one is not closed, so it can park a build, and
// its loop never runs a cycle of its own.
func (b *nextCommitCheckout) reopen(t *testing.T) {
	t.Helper()
	if err := b.c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID: b.c.checkoutID, CheckoutRoot: b.root, FamilyID: b.f.familyID,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		Store: b.f.store, Builder: b.f.generationBuilder(), Leases: b.f.leases,
		Config: config.Default().Index, ConfigSections: dedicatedBaseConfigSections(config.Default()),
		Logger: zap.NewNop(), Debounce: time.Hour, debounceDemand: true, PollInterval: -1, Gate: b.gate,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// It refreshes the Git index once, and a commit beside that finds it locked.
	if !c.awaitRacyIndexHeal(30 * time.Second) {
		t.Fatal("the index refresh did not finish")
	}
	b.c = c
}

func (b *nextCommitCheckout) viewDepth(t *testing.T) int {
	t.Helper()
	view, err := (&graphview.Materializer{Store: b.f.store, Catalog: b.f.catalog, Leases: b.f.leases}).
		MaterializeCheckout(t.Context(), b.c.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	return len(view.Generations())
}

// The case the change exists for: a branch 246 paths away from the base commits
// 28 more. The layer has to hold the 28, and the checkout has to answer exactly
// as an index of its own tree does.
func TestNextCommitBuildsOverTheCheckoutsOwnLayer(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 245, "Helper()") // alpha_only.go is the 246th path
	b.commit(t, "a branch 246 paths from the base")
	first := b.build(t)
	anchor := first.BaseGenerationID

	b.write(t, "Branch", 0, 20, "Branch100()")
	b.write(t, "Step", 0, 5, "Branch101()")
	for i := 200; i < 203; i++ {
		builderGit(t, b.root, "rm", "-q", fmt.Sprintf("Branch%03d.go", i))
	}
	b.commit(t, "28 more paths")
	changes, err := diffTreeChanges(t.Context(), b.root, first.TreeOID, builderGit(t, b.root, "rev-parse", "HEAD^{tree}"))
	if err != nil || len(changes) != 28 {
		t.Fatalf("the second commit changes %d paths, want 28 (err %v)", len(changes), err)
	}
	second := b.build(t)
	if second.BaseGenerationID != first.GenerationID {
		t.Fatalf("the second commit was built over %d, want the first commit's layer %d (base %d)",
			second.BaseGenerationID, first.GenerationID, anchor)
	}
	if claimed := claimedPaths(t, f.store, second.GenerationID); len(claimed) > len(changes) {
		t.Fatalf("a 28-path commit claims %d paths: %v", len(claimed), claimed)
	}
	assertCompleteCommitProducers(t, f.store, second.GenerationID)
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
	if got := b.c.PinnedBaseGeneration(); got != anchor {
		t.Fatalf("the checkout reports pin %d, want the dedicated base %d", got, anchor)
	}

	// Later commits use the same parent, so reads never get deeper.
	depth := b.viewDepth(t)
	for i := range 3 {
		b.write(t, "Later", i, 1, "Step000()")
		b.commit(t, "one more path")
		if row := b.build(t); row.BaseGenerationID != first.GenerationID {
			t.Fatalf("commit %d was built over %d, want %d", i+3, row.BaseGenerationID, first.GenerationID)
		}
		if got := b.viewDepth(t); got != depth {
			t.Fatalf("commit %d made the view %d generations deep, want %d", i+3, got, depth)
		}
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)

	b.reopen(t)
	if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
		t.Fatalf("a restart rebuilt a settled checkout: %+v", out)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)

	b.moveTo(t, builderGit(t, f.primary, "rev-parse", "HEAD"))
	if _, row := b.settle(t); row.BaseGenerationID != anchor || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("back on main the checkout stands on %d with pin %d, want the base %d and no pin",
			row.BaseGenerationID, b.c.PinnedBaseGeneration(), anchor)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// A layer over a committed parent is filed under that parent. Moving between
// commits that are already built must still build nothing.
func TestReturningToABuiltCommitBuildsNothing(t *testing.T) {
	for _, tc := range []struct {
		name             string
		advance, restart bool
	}{
		{name: "same process"},
		{name: "after a restart", restart: true},
		{name: "after the base was replaced", advance: true},
		{name: "after both", advance: true, restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			var commits []string
			var layers []store_sqlite.ViewGeneration
			for i, count := range []int{20, 2, 2} {
				b.write(t, fmt.Sprintf("Commit%d", i), 0, count, "Helper()")
				commits = append(commits, b.commit(t, "next"))
				layers = append(layers, b.build(t))
			}
			if layers[1].BaseGenerationID != layers[0].GenerationID || layers[2].BaseGenerationID != layers[0].GenerationID {
				t.Fatalf("the later commits are not over the first: %+v", layers)
			}
			if tc.advance {
				f.advanceCommittedBase(t, "advanced.go", "Advanced")
				if out, _ := b.settle(t); out.CommitBuilt {
					t.Fatalf("the advance rebuilt a pinned checkout: %+v", out)
				}
			}
			for _, target := range []int{1, 0, 2, 0, 1} {
				b.moveTo(t, commits[target])
				if tc.restart {
					b.reopen(t)
				}
				out, row := b.settle(t)
				if out.CommitBuilt || row.GenerationID != layers[target].GenerationID {
					t.Fatalf("commit %d is served by %d (built %t), want its layer %d",
						target, row.GenerationID, out.CommitBuilt, layers[target].GenerationID)
				}
				if got := b.c.PinnedBaseGeneration(); tc.advance && got != layers[0].BaseGenerationID {
					t.Fatalf("commit %d reports pin %d, want the replaced base %d", target, got, layers[0].BaseGenerationID)
				}
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
		})
	}
}

// A branch that has moved more than half as far from its parent as from the
// base starts over from the base once, and that layer is the next parent.
func TestABranchThatOutgrowsItsParentStartsOver(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "First", 0, 19, "Helper()")
	b.commit(t, "20 paths from the base")
	first := b.build(t)

	b.write(t, "Second", 0, 5, "Helper()")
	b.commit(t, "5 paths from the parent, 25 from the base")
	if row := b.build(t); row.BaseGenerationID != first.GenerationID {
		t.Fatalf("built over %d, want the first layer %d", row.BaseGenerationID, first.GenerationID)
	}
	b.write(t, "Third", 0, 30, "Helper()")
	b.commit(t, "35 paths from the parent, 55 from the base")
	third := b.build(t)
	if third.BaseGenerationID != first.BaseGenerationID || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("built over %d with pin %d, want the base %d", third.BaseGenerationID, b.c.PinnedBaseGeneration(), first.BaseGenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
	b.write(t, "Fourth", 0, 1, "Third000()")
	b.commit(t, "1 path from the new layer")
	if row := b.build(t); row.BaseGenerationID != third.GenerationID {
		t.Fatalf("built over %d, want the new layer %d", row.BaseGenerationID, third.GenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// Under 16 paths from the base, another layer costs every read more than it
// saves the build.
func TestASmallBranchStaysOnTheBase(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "First", 0, 10, "Helper()")
	b.commit(t, "11 paths from the base")
	first := b.build(t)
	b.write(t, "Second", 0, 4, "Helper()")
	b.commit(t, "15 paths from the base")
	if row := b.build(t); row.BaseGenerationID != first.BaseGenerationID {
		t.Fatalf("built over %d, want the base %d", row.BaseGenerationID, first.BaseGenerationID)
	}
}

// A checkout pinned to a replaced base chooses among the layers on that base,
// and gives all of them up when the base is asked for back.
func TestNextCommitUnderAPinKeepsTheReplacedBase(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 20, "Helper()")
	b.commit(t, "a branch")
	first := b.build(t)
	replaced := first.BaseGenerationID
	advanced, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")

	b.write(t, "Next", 0, 1, "Branch000()")
	b.commit(t, "the next commit")
	if row := b.build(t); row.BaseGenerationID != first.GenerationID {
		t.Fatalf("built over %d, want the checkout's own layer %d", row.BaseGenerationID, first.GenerationID)
	}
	if got := b.c.PinnedBaseGeneration(); got != replaced {
		t.Fatalf("pin = %d, want the replaced base %d", got, replaced)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)

	if !b.c.RequestBaseRelease(replaced, "the sweep wants the base back") {
		t.Fatal("the release was refused")
	}
	out, row := b.settle(t)
	if !out.Recomposed || row.BaseGenerationID != advanced || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("the release did not move the checkout to %d: %+v over %d", advanced, out, row.BaseGenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// A branch that merges the new main is close to the new base and far from the
// old one. Its next layer moves over with it, and the checkout releases its pin
// on the old base. That base can still be needed: the new one is often a delta
// over it.
func TestABranchThatMergedMainLeavesTheReplacedBase(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 3, "Helper()")
	b.commit(t, "a branch")
	first := b.build(t)
	replaced := first.BaseGenerationID

	for i := range 40 {
		builderWriteFile(t, f.primary, fmt.Sprintf("Main%03d.go", i),
			fmt.Sprintf("package fixture\n\nfunc Main%03d() { Helper() }\n", i))
	}
	advanced, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")
	if out, _ := b.settle(t); out.CommitBuilt || b.c.PinnedBaseGeneration() != replaced {
		t.Fatalf("the advance alone moved the checkout: %+v", out)
	}

	builderGit(t, b.root, "merge", "-q", "--no-edit", builderGit(t, f.primary, "rev-parse", "HEAD"))
	row := b.build(t)
	if row.BaseGenerationID != advanced || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("built over %d with pin %d, want the current base %d", row.BaseGenerationID, b.c.PinnedBaseGeneration(), advanced)
	}
	if row.CoveredFiles >= 20 {
		t.Fatalf("the layer covers %d files, want the branch's own", row.CoveredFiles)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// Being near the new main is no reason to give up a parent that is much nearer.
func TestACloseOwnLayerBeatsTheCurrentBase(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	for i := range 40 {
		builderWriteFile(t, f.primary, fmt.Sprintf("Main%03d.go", i),
			fmt.Sprintf("package fixture\n\nfunc Main%03d() { Helper() }\n", i))
	}
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "main moves, its base is not published yet")
	builderGit(t, b.root, "merge", "-q", "--no-edit", builderGit(t, f.primary, "rev-parse", "HEAD"))
	b.write(t, "Branch", 0, 20, "Helper()")
	b.commit(t, "a branch over the new main")
	first := b.build(t)
	f.advanceCommittedBase(t, "advanced.go", "Advanced")

	b.write(t, "Next", 0, 1, "Branch000()")
	b.commit(t, "the next commit")
	if row := b.build(t); row.BaseGenerationID != first.GenerationID {
		t.Fatalf("built over %d, want the checkout's own layer %d", row.BaseGenerationID, first.GenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// A checkout that already has a commit layer may move onto another checkout's
// branch, and keeps its answers when that checkout goes away.
func TestARoutedCheckoutBorrowsASiblingsLayer(t *testing.T) {
	f := newCommittedBaseFixture(t)
	sibling := newNextCommitCheckout(t, f, "sibling")
	sibling.write(t, "Shared", 0, 20, "Helper()")
	shared := sibling.commit(t, "a shared branch")
	parent := sibling.build(t)

	b := newNextCommitCheckout(t, f, "alpha")
	b.build(t)
	b.moveTo(t, shared)
	b.write(t, "Own", 0, 1, "Shared000()")
	b.commit(t, "one commit on the shared branch")
	if row := b.build(t); row.BaseGenerationID != parent.GenerationID {
		t.Fatalf("built over %d, want the sibling's layer %d", row.BaseGenerationID, parent.GenerationID)
	}

	route := f.routeOf(t, sibling.c.checkoutID)
	if err := f.catalog.DeleteCheckoutRoute(t.Context(), sibling.c.checkoutID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(t.Context(), route.DirtyGenerationID, f.leases.InUse); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(t.Context(), parent.GenerationID, f.leases.InUse); !errors.Is(err, store_sqlite.ErrCatalogGenerationReferenced) {
		t.Fatalf("the parent of a routed layer was not protected: %v", err)
	}
	b.write(t, "Own", 1, 1, "Own000()")
	b.commit(t, "another commit after the sibling left")
	if row := b.build(t); row.BaseGenerationID != parent.GenerationID {
		t.Fatalf("built over %d, want the sibling's layer %d", row.BaseGenerationID, parent.GenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// A build that was interrupted keeps its parent. Choosing again would throw its
// progress away whenever another checkout published something closer.
func TestAnInterruptedNextCommitKeepsItsParent(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 20, "Helper()")
	b.commit(t, "a branch")
	first := b.build(t)
	b.write(t, "Next", 0, 7, "Branch000()")
	nearly := b.commit(t, "seven of eight paths")
	b.write(t, "Next", 7, 1, "Branch000()")
	b.commit(t, "the eighth path")

	b.reopen(t)
	interrupted := b.interrupt(t)
	if interrupted.BaseGenerationID != first.GenerationID {
		t.Fatalf("the interrupted build is over %d, want %d", interrupted.BaseGenerationID, first.GenerationID)
	}

	// The sibling's layer is one path away and stands on the base, so it wins
	// every comparison.
	sibling := newNextCommitCheckout(t, f, "sibling")
	sibling.moveTo(t, nearly)
	sibling.c.RequestBaseRelease(first.BaseGenerationID, "build directly over the base")
	if row := sibling.build(t); row.BaseGenerationID != first.BaseGenerationID {
		t.Fatalf("the sibling built over %d, want the base %d", row.BaseGenerationID, first.BaseGenerationID)
	}
	if row := b.build(t); row.GenerationID != interrupted.GenerationID {
		t.Fatalf("the interrupted build %d was given up for %d over %d", interrupted.GenerationID, row.GenerationID, row.BaseGenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// interrupt starts the build of the checkout's commit, parks it once its files
// are extracted, and returns it.
func (b *nextCommitCheckout) interrupt(t *testing.T) store_sqlite.ViewGeneration {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	b.c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
		if stage == commitStagePassDone {
			cancel(errBackgroundLaneYield)
		}
	}
	out := b.c.reconcile(ctx)
	b.c.builder.commitStageReached = nil
	if !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("the build was not interrupted: %+v", out)
	}
	rows := commitGenerationsForCheckout(t, b.f.catalog, b.c.checkoutID)
	at := slices.IndexFunc(rows, func(row store_sqlite.ViewGeneration) bool {
		return row.State == store_sqlite.ViewGenerationBuilding
	})
	if at < 0 {
		t.Fatalf("no interrupted build: %+v", rows)
	}
	return rows[at]
}

// The parent of an interrupted build can stand on a base the family has since
// left. The build is still good, unless that base has been asked back.
func TestAnInterruptedBuildOutlivesABaseAdvance(t *testing.T) {
	for _, released := range []bool{false, true} {
		t.Run(fmt.Sprintf("released=%t", released), func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			sibling := newNextCommitCheckout(t, f, "sibling")
			sibling.write(t, "Shared", 0, 20, "Helper()")
			shared := sibling.commit(t, "a shared branch")
			parent := sibling.build(t)

			b := newNextCommitCheckout(t, f, "alpha")
			b.reopen(t)
			b.moveTo(t, shared)
			b.write(t, "Own", 0, 1, "Shared000()")
			b.commit(t, "one commit on the shared branch")
			interrupted := b.interrupt(t)
			if interrupted.BaseGenerationID != parent.GenerationID {
				t.Fatalf("the interrupted build is over %d, want %d", interrupted.BaseGenerationID, parent.GenerationID)
			}
			advanced, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")
			if released {
				b.c.RequestBaseRelease(parent.BaseGenerationID, "the base is due for retirement")
			}

			row := b.build(t)
			if released {
				if row.BaseGenerationID != advanced || b.c.PinnedBaseGeneration() != 0 {
					t.Fatalf("built over %d (pin %d), want the current base %d", row.BaseGenerationID, b.c.PinnedBaseGeneration(), advanced)
				}
			} else if row.GenerationID != interrupted.GenerationID || b.c.PinnedBaseGeneration() != parent.BaseGenerationID {
				t.Fatalf("the interrupted build %d was given up for %d over %d (pin %d)",
					interrupted.GenerationID, row.GenerationID, row.BaseGenerationID, b.c.PinnedBaseGeneration())
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
			if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt {
				t.Fatalf("the checkout did not settle: %+v", out)
			}
		})
	}
}

// A layer that cannot carry a child is not used, the build over the base
// answers as before, and the log says which layer and why.
func TestAnUnusableOwnLayerFallsBackToTheBaseAndSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		reason string
		spoil  func(t *testing.T, b *nextCommitCheckout, layer int64)
	}{
		{"incomplete", func(t *testing.T, b *nextCommitCheckout, layer int64) {
			if err := b.f.catalog.WithdrawProducer(t.Context(), layer, string(graphview.CapIncomingEdges), "test"); err != nil {
				t.Fatal(err)
			}
		}},
		{"inputs_changed", func(_ *testing.T, b *nextCommitCheckout, _ int64) { b.c.configHash += "-changed" }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 20, "Helper()")
			b.commit(t, "a branch")
			first := b.build(t)
			tc.spoil(t, b, first.GenerationID)
			core, logs := observer.New(zapcore.InfoLevel)
			b.c.logger = zap.New(core)
			b.write(t, "Next", 0, 1, "Branch000()")
			b.commit(t, "the next commit")
			if row := b.build(t); row.BaseGenerationID != first.BaseGenerationID || b.c.PinnedBaseGeneration() != 0 {
				t.Fatalf("built over %d, want the base %d", row.BaseGenerationID, first.BaseGenerationID)
			}
			requireParentRefusal(t, logs, first.GenerationID, tc.reason)
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
		})
	}

	t.Run("semantic_incomplete", func(t *testing.T) {
		t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
		f := newUnpublishedCommittedBaseFixture(t)
		manager := goTypesManager(t)
		f.newBuilder = func(store *store_sqlite.Store) *SparseGenerationBuilder {
			b := builderNewBuilder(store)
			b.Semantic = manager
			return b
		}
		builderWriteFile(t, f.primary, "go.mod", "module example.invalid/nextcommit\n\ngo 1.24\n")
		builderGit(t, f.primary, "add", "-A")
		builderGit(t, f.primary, "commit", "-m", "module base")
		f.publishBase(t)
		f.newBuilder = nil // the checkout is refused the compiler
		b := newNextCommitCheckout(t, f, "alpha")
		b.write(t, "Branch", 0, 20, "Helper()")
		b.commit(t, "a branch")
		first := b.build(t)
		core, logs := observer.New(zapcore.InfoLevel)
		b.c.logger = zap.New(core)
		b.write(t, "Next", 0, 1, "Branch000()")
		b.commit(t, "the next commit")
		if row := b.build(t); row.BaseGenerationID != first.BaseGenerationID {
			t.Fatalf("built over %d, want the base %d", row.BaseGenerationID, first.BaseGenerationID)
		}
		requireParentRefusal(t, logs, first.GenerationID, "semantic_incomplete")
	})
}

// A commit that changes the Go modules starts over from the base, wherever the
// file is and whichever layer is close. The one after it has a parent again.
func TestACommitThatChangesGoModulesIsBuiltOverTheBase(t *testing.T) {
	const reason = "go_modules_changed"
	watch := func(b *nextCommitCheckout) *observer.ObservedLogs {
		core, logs := observer.New(zapcore.InfoLevel)
		b.c.logger = zap.New(core)
		return logs
	}
	for _, tc := range []struct{ path, content string }{
		{"go.mod", "module example.invalid/changed\n\ngo 1.24\n"},
		{"tools/go.sum", "example.invalid/dep v1.0.0 h1:AAAA\n"},
		{"go.work", "go 1.24\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 20, "Helper()")
			b.commit(t, "a branch")
			first := b.build(t)
			b.write(t, "Next", 0, 1, "Branch000()")
			before := b.commit(t, "an ordinary commit")
			second := b.build(t)
			if second.BaseGenerationID != first.GenerationID {
				t.Fatalf("an ordinary commit was built over %d, want the layer %d", second.BaseGenerationID, first.GenerationID)
			}

			logs := watch(b)
			parityWriteFile(t, b.root, tc.path, tc.content)
			b.commit(t, "other modules")
			third := b.build(t)
			if third.BaseGenerationID != first.BaseGenerationID || b.c.PinnedBaseGeneration() != 0 {
				t.Fatalf("built over %d, want the base %d", third.BaseGenerationID, first.BaseGenerationID)
			}
			requireParentRefusal(t, logs, first.GenerationID, reason) // the held parent
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)

			b.write(t, "Next", 1, 1, "Branch001()")
			b.commit(t, "an ordinary commit again")
			if row := b.build(t); row.BaseGenerationID != third.GenerationID {
				t.Fatalf("the commit after it was built over %d, want its layer %d", row.BaseGenerationID, third.GenerationID)
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)

			// Back at a commit from before the change its layer is used as it is.
			b.moveTo(t, before)
			if out, row := b.settle(t); out.CommitBuilt || row.GenerationID != second.GenerationID {
				t.Fatalf("served by %d (built %t), want the layer %d", row.GenerationID, out.CommitBuilt, second.GenerationID)
			}
		})
	}

	t.Run("a sibling's layer", func(t *testing.T) {
		f, siblingRoot, sibling := committedParentReuseFixture(t)
		b := newNextCommitCheckout(t, f, "child")
		logs := watch(b)
		b.moveTo(t, builderGit(t, siblingRoot, "rev-parse", "HEAD"))
		builderWriteFile(t, b.root, "go.mod", "module example.invalid/changed\n\ngo 1.24\n")
		b.commit(t, "other modules")
		if row := b.build(t); row.BaseGenerationID != sibling.BaseGenerationID {
			t.Fatalf("built over %d, want the base %d", row.BaseGenerationID, sibling.BaseGenerationID)
		}
		requireParentRefusal(t, logs, sibling.GenerationID, reason)
		assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
	})
}

func requireParentRefusal(t *testing.T, logs *observer.ObservedLogs, layer int64, reason string) {
	t.Helper()
	for _, entry := range logs.FilterMessage("checkout coordinator: committed layer not used as a build base").All() {
		if fields := entry.ContextMap(); fields["parent_generation"] == layer && fields["reason"] == reason {
			return
		}
	}
	t.Fatalf("no record says layer %d was refused for %q: %+v", layer, reason, logs.All())
}

// newTruncatedParentCheckout routes the first commit of a checkout and leaves
// HEAD at a second one that is not built yet. The closure over a parent can be
// wider than the one over the base: the second commit undoes one hub and changes
// another, so over the first commit both hubs' callers count and the closure is
// cut short, while over the base it fits.
func newTruncatedParentCheckout(t *testing.T) (f *parityFixture, c *CheckoutCoordinator, first store_sqlite.ViewGeneration) {
	t.Helper()
	tree := map[string]string{
		"go.mod":  "module example.invalid/nextclosure\n\ngo 1.24\n",
		"hub1.go": "package sym\n\nfunc Hub1(x int) int { return x }\n",
		"hub2.go": "package sym\n\nfunc Hub2(x int) int { return x }\n",
	}
	for i := range 6 {
		tree[fmt.Sprintf("c1_%d.go", i)] = fmt.Sprintf("package sym\n\nfunc C1_%d() int { return Hub1(%d) }\n", i, i)
		tree[fmt.Sprintf("c2_%d.go", i)] = fmt.Sprintf("package sym\n\nfunc C2_%d() int { return Hub2(%d) }\n", i, i)
	}
	cfg := config.Default().Index
	cfg.AffectedByReresolveMax = 10
	f = newParityFixture(t, tree, cfg)
	c, root := f.addCheckout(t, "alpha")
	commit := func(message string) {
		t.Helper()
		builderGit(t, root, "add", "-A")
		builderGit(t, root, "commit", "-m", message)
	}
	for i := range 20 {
		parityWriteFile(t, root, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package sym\n\nfunc B%02d() int { return %d }\n", i, i))
	}
	parityWriteFile(t, root, "hub1.go", "package sym\n\nfunc Hub1(x, y int) int { return x + y }\n")
	commit("the first hub")
	if out := c.reconcile(t.Context()); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("the first hub: %+v", out)
	}
	first, _ = f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	parityWriteFile(t, root, "hub1.go", tree["hub1.go"])
	parityWriteFile(t, root, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
	commit("the second hub instead")
	return f, c, first
}

// A build whose closure over the parent is cut short falls back to the base,
// where the closure fits, and stays complete.
func TestNextCommitWithATruncatedClosureFallsBackToTheBase(t *testing.T) {
	f, c, first := newTruncatedParentCheckout(t)
	core, logs := observer.New(zapcore.InfoLevel)
	c.logger = zap.New(core)
	held := f.leases.Held()
	if out := c.reconcile(t.Context()); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("the second hub instead: %+v", out)
	}
	second, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	if second.BaseGenerationID != f.anchor || c.PinnedBaseGeneration() != 0 {
		t.Fatalf("built over %d with pin %d, want the base %d", second.BaseGenerationID, c.PinnedBaseGeneration(), f.anchor)
	}
	assertCompleteCommitProducers(t, f.store, second.GenerationID)
	if n := countGenerationsWithBase(t, f, first.GenerationID, ""); n != 0 {
		t.Fatalf("the declined parent has %d children, want 0", n)
	}
	if got := f.leases.Held(); got != held {
		t.Fatalf("%d leases held after the fallback, want %d", got, held)
	}
	if logs.FilterMessageSnippet("due to truncated closure").Len() != 1 {
		t.Fatalf("the fallback was not reported: %+v", logs.All())
	}
	if out := c.reconcile(t.Context()); out.Err != nil || out.CommitBuilt || out.DirtyBuilt {
		t.Fatalf("the fallback did not settle: %+v", out)
	}
}

// A save may stop one commit build and then waits for the next one. The attempt
// over a parent and its fallback to the base are one build in that sense: a save
// that arrives while the closure over the parent is planned must not stop the
// fallback, or a stream of saves would leave the commit unbuilt.
func TestASaveWaitsForTheFallbackOfADeclinedParent(t *testing.T) {
	f, c, first := newTruncatedParentCheckout(t)
	saves := 0
	save := func() {
		saves++
		_, _ = c.acquirePhysicalDemand()
		c.decrementByteDemand()
	}
	cycle := func() CheckoutCycle {
		t.Helper()
		ctx, finish, admitted := c.beginByteMutationAttempt(t.Context())
		if !admitted {
			t.Fatal("the cycle was not admitted")
		}
		defer finish()
		return c.reconcile(ctx)
	}
	c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
		if stage == commitStagePassDone {
			save()
		}
	}
	if out := cycle(); saves != 1 || !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("%d saves did not stop the first build: %+v", saves, out)
	}

	c.builder.commitStageReached = nil
	core, _ := observer.New(zapcore.DebugLevel)
	c.builder.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "indexer: sparse generation closure truncated (declined before write)" {
			save()
		}
		return nil
	}))
	out := cycle()
	if saves != 2 {
		t.Fatalf("%d saves, want the second one while the closure over the parent is planned", saves)
	}
	row, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	if row.GenerationID == first.GenerationID || row.BaseGenerationID != f.anchor {
		t.Fatalf("the save stopped a second build in a row: %+v", out)
	}
}

// returnsTo moves the checkout to a commit that is already built and requires
// the given layer without a build.
func (b *nextCommitCheckout) returnsTo(t *testing.T, commit string, layer store_sqlite.ViewGeneration) {
	t.Helper()
	b.moveTo(t, commit)
	if out, row := b.settle(t); out.CommitBuilt || row.GenerationID != layer.GenerationID {
		t.Fatalf("the commit is served by %d over %d (built %t), want its layer %d",
			row.GenerationID, row.BaseGenerationID, out.CommitBuilt, layer.GenerationID)
	}
}

// makeIncomplete leaves a layer as a cut-short closure leaves it.
func (b *nextCommitCheckout) makeIncomplete(t *testing.T, layer int64) {
	t.Helper()
	for _, producer := range []graphview.CapabilityID{graphview.CapResolutionLocal, graphview.CapIncomingEdges} {
		if err := b.f.catalog.WithdrawProducer(t.Context(), layer, string(producer), "test"); err != nil {
			t.Fatal(err)
		}
	}
}

// A sibling's cut-short layer over the new base is filed where the search looks
// first. It must not hide the whole layer this checkout kept.
func TestAnIncompleteLayerDoesNotHideAWholeOne(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 20, "Helper()")
	first := b.commit(t, "a branch")
	parent := b.build(t)
	b.write(t, "Next", 0, 1, "Branch000()")
	next := b.commit(t, "the next commit")
	child := b.build(t)
	if child.BaseGenerationID != parent.GenerationID {
		t.Fatalf("built over %d, want %d", child.BaseGenerationID, parent.GenerationID)
	}
	b.write(t, "Next", 1, 1, "Branch000()")
	b.commit(t, "and one more")
	b.build(t)

	advanced, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")
	sibling := newNextCommitCheckout(t, f, "sibling")
	sibling.moveTo(t, next)
	incomplete := sibling.build(t)
	if incomplete.BaseGenerationID != advanced {
		t.Fatalf("the sibling built over %d, want the new base %d", incomplete.BaseGenerationID, advanced)
	}
	sibling.makeIncomplete(t, incomplete.GenerationID)

	b.returnsTo(t, next, child)
	b.returnsTo(t, first, parent)
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// Two layers of one tree can stand on the same base when they were built side by
// side. The checkout's own is found first, and must not win while it is the
// incomplete one.
func TestAnIncompleteOwnLayerYieldsToASiblingsWholeOne(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 3, "Helper()")
	target := b.commit(t, "a branch")
	own := b.build(t)

	sibling := newNextCommitCheckout(t, f, "sibling")
	base, err := sibling.c.primaryBase(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reader, closeBase, err := openPrimaryLayerBase(t.Context(), sibling.c.baseViewMaterializer(), base)
	if err != nil {
		t.Fatal(err)
	}
	whole, _, err := sibling.c.builder.BuildCommitLayer(t.Context(), CommitLayerRequest{
		Identity: sibling.c.commitIdentity(base, own.TreeOID), Base: reader,
		RepoDir: b.root, RootPath: b.root, BaseTreeOID: base.treeOID, TargetTreeOID: own.TreeOID,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	closeBase()
	if err != nil {
		t.Fatal(err)
	}
	b.makeIncomplete(t, own.GenerationID)

	b.moveTo(t, builderGit(t, f.primary, "rev-parse", "HEAD"))
	b.settle(t)
	wholeRow, _ := f.generation(whole)
	b.returnsTo(t, target, wholeRow)
	assertCompleteCommitProducers(t, f.store, whole)
}

// Two branches have a parent each on the base the primary has since replaced.
// The checkout stays on that base, so it must find both branches' layers.
func TestSwitchingBetweenBranchesOnAReplacedBaseBuildsNothing(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	main := builderGit(t, f.primary, "rev-parse", "HEAD")
	branch := func(prefix string) (string, store_sqlite.ViewGeneration) {
		t.Helper()
		b.moveTo(t, main)
		b.write(t, prefix, 0, 20, "Helper()")
		b.commit(t, prefix)
		parent := b.build(t)
		b.write(t, prefix, 20, 1, prefix+"000()")
		commit := b.commit(t, prefix+" goes on")
		child := b.build(t)
		if child.BaseGenerationID != parent.GenerationID {
			t.Fatalf("%s: built over %d, want %d", prefix, child.BaseGenerationID, parent.GenerationID)
		}
		return commit, child
	}
	one, oneLayer := branch("One")
	two, twoLayer := branch("Two")
	f.advanceCommittedBase(t, "advanced.go", "Advanced")
	b.returnsTo(t, two, twoLayer)
	b.returnsTo(t, one, oneLayer)
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
	b.returnsTo(t, two, twoLayer)
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// The scan of the family's layers is bounded. A layer the checkout has kept must
// be found however many others were published since.
func TestABusyFamilyDoesNotHideAKeptLayer(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 20, "Helper()")
			b.commit(t, "a branch")
			parent := b.build(t)
			b.write(t, "Next", 0, 1, "Branch000()")
			next := b.commit(t, "the next commit")
			child := b.build(t)
			if child.BaseGenerationID != parent.GenerationID {
				t.Fatalf("built over %d, want %d", child.BaseGenerationID, parent.GenerationID)
			}
			b.moveTo(t, builderGit(t, f.primary, "rev-parse", "HEAD"))
			b.settle(t)
			for i := range maxSharedCommitLayerCandidates + 1 {
				id, err := f.catalog.CreateViewGeneration(t.Context(), store_sqlite.ViewGeneration{
					OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID,
					LayerID: fmt.Sprintf("noise-%d", i), CheckoutID: "checkout-noise",
					GenerationKind: CommitLayerGenerationKind, TreeOID: fmt.Sprintf("%040x", i+1),
					ConfigHash: "unrelated", State: store_sqlite.ViewGenerationBuilding, CreatedAt: int64(i + 1),
				})
				if err == nil {
					err = f.catalog.PublishViewGeneration(t.Context(), id, int64(i+1))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if restart {
				b.reopen(t)
			}
			b.returnsTo(t, next, child)
		})
	}
}

// The mark for a missing extended config is about one tree. A commit that no
// longer needs the config must not inherit it from the layer of the commit
// before, and one that still does must keep that layer.
func TestAMissingConfigMarkIsNotInheritedOnceItsCauseIsGone(t *testing.T) {
	script := map[string]string{
		".gitignore":    "generated.json\n",
		"tsconfig.json": `{"extends":"./generated.json"}` + "\n",
		"util.ts":       "export function greet() {}\n",
		"app.ts":        "import { greet } from '$lib/util';\nexport function run() { greet(); }\n",
	}
	for _, tc := range []struct {
		name string
		// markedBase puts the config on the primary, so that every layer has the mark.
		markedBase bool
		edit       func(t *testing.T, b *nextCommitCheckout)
		// overParent and marked are what the layer of the edited commit has to be.
		overParent, marked bool
	}{
		{name: "the scripts and the config are deleted", edit: func(t *testing.T, b *nextCommitCheckout) {
			builderGit(t, b.root, "rm", "-q", "tsconfig.json", "util.ts", "app.ts")
		}},
		{name: "the config stops extending", edit: func(t *testing.T, b *nextCommitCheckout) {
			builderWriteFile(t, b.root, "tsconfig.json", "{}\n")
		}},
		{name: "the extended config is committed", edit: func(t *testing.T, b *nextCommitCheckout) {
			builderWriteFile(t, b.root, "generated.json", `{"compilerOptions":{"paths":{"$lib/*":["./*"]}}}`+"\n")
			builderGit(t, b.root, "add", "-f", "generated.json")
		}},
		{name: "one script is deleted, one still needs the config", overParent: true, marked: true, edit: func(t *testing.T, b *nextCommitCheckout) {
			builderGit(t, b.root, "rm", "-q", "util.ts")
		}},
		{name: "an unrelated edit", overParent: true, marked: true, edit: func(t *testing.T, b *nextCommitCheckout) {
			b.write(t, "Next", 0, 1, "Branch000()")
		}},
		{name: "the base has the mark itself", markedBase: true, overParent: true, marked: true, edit: func(t *testing.T, b *nextCommitCheckout) {
			builderGit(t, b.root, "rm", "-q", "tsconfig.json", "util.ts", "app.ts")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnpublishedCommittedBaseFixture(t)
			if tc.markedBase {
				for name, body := range script {
					builderWriteFile(t, f.primary, name, body)
				}
				builderGit(t, f.primary, "add", "-A")
				builderGit(t, f.primary, "commit", "-m", "scripts on the primary")
			}
			f.publishBase(t)
			b := newNextCommitCheckout(t, f, "alpha")
			for name, body := range script {
				builderWriteFile(t, b.root, name, body)
			}
			b.write(t, "Branch", 0, 20, "Helper()")
			b.commit(t, "a branch")
			first := b.build(t)
			if !viewIsMarkedForItsConfig(t, b) {
				t.Fatal("the first commit's view is not marked for its missing config")
			}

			tc.edit(t, b)
			b.commit(t, "the next commit")
			core, logs := observer.New(zapcore.InfoLevel)
			b.c.logger = zap.New(core)
			row := b.build(t)
			want := first.BaseGenerationID
			if tc.overParent {
				want = first.GenerationID
			}
			if row.BaseGenerationID != want {
				t.Fatalf("built over %d, want %d (parent %d)", row.BaseGenerationID, want, first.GenerationID)
			}
			if got := viewIsMarkedForItsConfig(t, b); got != tc.marked {
				t.Fatalf("the view is marked: %t, want %t", got, tc.marked)
			}
			if !tc.overParent {
				requireParentRefusal(t, logs, first.GenerationID, graphview.ReasonExtendedConfigMissing)
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
			for range 2 {
				if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt {
					t.Fatalf("the checkout did not settle: %+v", out)
				}
			}
		})
	}
}

// viewIsMarkedForItsConfig reports whether local resolution and incoming edges
// of the checkout's view are incomplete.
func viewIsMarkedForItsConfig(t *testing.T, b *nextCommitCheckout) bool {
	t.Helper()
	view, err := (&graphview.Materializer{Store: b.f.store, Catalog: b.f.catalog, Leases: b.f.leases}).
		MaterializeCheckout(t.Context(), b.c.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	local, incoming := view.Completeness.State(graphview.CapResolutionLocal), view.Completeness.State(graphview.CapIncomingEdges)
	if local != incoming {
		t.Fatalf("local resolution is %s, incoming edges are %s", local, incoming)
	}
	return local != graphview.StateComplete
}

// A held parent that itself deserved no more than the old mark is given up like
// any other, and so is a layer that was built over one before.
func TestAStoredLayerOverAnOutlivedMarkIsNotReused(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	builderWriteFile(t, b.root, ".gitignore", "generated.json\n")
	builderWriteFile(t, b.root, "tsconfig.json", `{"extends":"./generated.json"}`+"\n")
	builderWriteFile(t, b.root, "app.ts", "import { greet } from '$lib/util';\nexport function run() { greet(); }\n")
	b.write(t, "Branch", 0, 20, "Helper()")
	b.commit(t, "a branch")
	marked := b.build(t)
	b.write(t, "Next", 0, 1, "Branch000()")
	b.commit(t, "the next commit")
	if row := b.build(t); row.BaseGenerationID != marked.GenerationID {
		t.Fatalf("built over %d, want %d", row.BaseGenerationID, marked.GenerationID)
	}

	builderGit(t, b.root, "rm", "-q", "tsconfig.json", "app.ts")
	b.commit(t, "without scripts")
	held, view, ok := b.c.openCommittedParent(t.Context(), f.graphID, marked)
	if !ok {
		t.Fatal("the marked layer cannot be opened as a parent")
	}
	view.Close()
	stored, _, err := b.c.resolveCommitLayer(t.Context(), held, builderGit(t, b.root, "rev-parse", "HEAD^{tree}"))
	if err != nil {
		t.Fatal(err)
	}
	row := b.build(t)
	if row.GenerationID == stored || row.BaseGenerationID != marked.BaseGenerationID {
		t.Fatalf("the commit is served by %d over %d, want a new layer over the base %d (stored: %d)",
			row.GenerationID, row.BaseGenerationID, marked.BaseGenerationID, stored)
	}
	if viewIsMarkedForItsConfig(t, b) {
		t.Fatal("the view inherited the mark")
	}
}

// amendedPastItsParent leaves a checkout on the amended version of the commit its
// parent layer describes, so that nothing in Git names that commit any more.
func amendedPastItsParent(t *testing.T) (b *nextCommitCheckout, parent store_sqlite.ViewGeneration) {
	t.Helper()
	b = newNextCommitCheckout(t, newCommittedBaseFixture(t), "alpha")
	b.write(t, "Branch", 0, 20, "Helper()")
	b.commit(t, "a branch")
	parent = b.build(t)
	b.write(t, "Branch", 0, 1, "Branch001()")
	builderGit(t, b.root, "commit", "-a", "--amend", "-m", "the same branch, amended")
	if row := b.build(t); row.BaseGenerationID != parent.GenerationID {
		t.Fatalf("built over %d, want %d", row.BaseGenerationID, parent.GenerationID)
	}
	return b, parent
}

// Git may collect the tree a parent was built from once nothing names its
// commit. The layer is still served, but nothing can be built over it any more.
func TestAParentWhoseTreeGitPrunedIsGivenUp(t *testing.T) {
	b, parent := amendedPastItsParent(t)
	builderGit(t, b.root, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
	builderGit(t, b.root, "prune", "--expire=now")
	if _, err := diffTreeChanges(t.Context(), b.root, parent.TreeOID, parent.TreeOID); err == nil {
		t.Fatal("Git still has the parent's tree")
	}
	if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt {
		t.Fatalf("the prune rebuilt a checkout that had not moved: %+v", out)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	b.c.logger = zap.New(core)
	b.write(t, "Next", 0, 1, "Branch000()")
	b.commit(t, "the next commit")
	if row := b.build(t); row.BaseGenerationID != parent.BaseGenerationID {
		t.Fatalf("built over %d, want the base %d", row.BaseGenerationID, parent.BaseGenerationID)
	}
	requireParentRefusal(t, logs, parent.GenerationID, "unreadable")
	assertViewIsItsOwnTree(t, b.f, b.c.checkoutID, b.root)
}

// A cycle that is cancelled while it compares the trees has learned nothing
// about the parent.
func TestACancelledSearchKeepsTheParent(t *testing.T) {
	b, parent := amendedPastItsParent(t)
	b.write(t, "Next", 0, 1, "Branch000()")
	b.commit(t, "the next commit")
	before := b.f.routeOf(t, b.c.checkoutID)
	core, logs := observer.New(zapcore.InfoLevel)
	b.c.logger = zap.New(core)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The base is judged when the parent is admitted, and once more between the
	// two comparisons.
	seen := 0
	b.c.committedLayerProducers = func(id int64) ([]store_sqlite.ProducerCompleteness, error) {
		if id == parent.BaseGenerationID {
			if seen++; seen == 2 {
				cancel()
			}
		}
		return b.f.store.AtGeneration(id).ProducerStates()
	}
	out := b.c.reconcile(ctx)
	b.c.committedLayerProducers = nil
	if seen != 2 || !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("the cycle was not cancelled between the comparisons (%d): %+v", seen, out)
	}
	if after := b.f.routeOf(t, b.c.checkoutID); after != before {
		t.Fatalf("the cancelled cycle moved the route: %+v, was %+v", after, before)
	}
	if refused := logs.FilterMessage("checkout coordinator: committed layer not used as a build base"); refused.Len() != 0 {
		t.Fatalf("the cancelled cycle refused a parent: %+v", refused.All())
	}
	if row := b.build(t); row.BaseGenerationID != parent.GenerationID {
		t.Fatalf("built over %d, want %d", row.BaseGenerationID, parent.GenerationID)
	}
}

// A cycle can be interrupted after it routed a finished commit layer and before
// it built the working-tree layer. If the working-tree slot was already empty, for
// example because a source edit had withdrawn it, the route is active and names the
// commit layer alone. The next cycle finishes the pair and builds no commit.
func TestAFinishedCommitWithoutItsWorkingTreeLayerIsKept(t *testing.T) {
	for _, tc := range []struct {
		name       string
		files      int  // in the branch's first commit
		overParent bool // whether the second commit is built over the first
	}{
		{"over a committed parent", 20, true},
		{"over a replaced base", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, tc.files, "Helper()")
			b.commit(t, "a branch")
			first := b.build(t)
			want := first.GenerationID
			if !tc.overParent {
				want = first.BaseGenerationID
				f.advanceCommittedBase(t, "advanced.go", "Advanced")
			}
			route := f.routeOf(t, b.c.checkoutID)
			if err := b.c.clearDirtySlot(t.Context(), &route); err != nil {
				t.Fatal(err)
			}
			b.write(t, "Next", 0, 1, "Branch000()")
			b.commit(t, "the next commit")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b.c.dirtyBarrier = cancel
			out := b.c.reconcile(ctx)
			b.c.dirtyBarrier = nil
			route = f.routeOf(t, b.c.checkoutID)
			finished, _ := f.generation(route.CommitGenerationID)
			if !errors.Is(out.Err, context.Canceled) || !out.CommitBuilt || route.State != store_sqlite.RouteActive ||
				route.DirtyGenerationID != 0 || finished.BaseGenerationID != want {
				t.Fatalf("the cycle did not stop between its layers: %+v, route %+v, commit layer %+v", out, route, finished)
			}

			out, row := b.settle(t)
			if out.CommitBuilt || !out.DirtyBuilt || row.GenerationID != finished.GenerationID {
				t.Fatalf("the finished commit layer %d was given up for %d over %d: %+v",
					finished.GenerationID, row.GenerationID, row.BaseGenerationID, out)
			}
			if _, settled := b.c.settledWithoutBuild(t.Context()); !settled {
				t.Fatal("the next poll is not idle")
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
		})
	}
}

// What a base can answer is what a view over it can: a newer generation cannot
// make up for an older one beneath it, and silence proves nothing.
func TestCompletenessCoversTheWholeAncestry(t *testing.T) {
	f := newCommittedBaseFixture(t)
	c, _ := f.pinDependent(t, "alpha")
	base, err := c.primaryBase(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	root := base.generationID
	head, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")
	if row, _ := f.generation(head); row.BaseGenerationID != root {
		t.Fatalf("the new base %d is not a difference from %d: %+v", head, root, row)
	}
	before, err := c.completenessOver(t.Context(), head)
	if err != nil || !before.resolvesItsTree() {
		t.Fatalf("completeness of a whole chain = %+v, err %v", before, err)
	}
	if err := f.catalog.WithdrawProducer(t.Context(), root, string(graphview.CapIncomingEdges), "test"); err != nil {
		t.Fatal(err)
	}
	after, err := c.completenessOver(t.Context(), head)
	if err != nil || after.resolvesItsTree() || after.incoming != graphview.StateUnavailable || after.local != graphview.StateComplete {
		t.Fatalf("completeness over a root without incoming edges = %+v, err %v", after, err)
	}
	if !after.worseThan(before) || before.worseThan(after) || before.worseThan(before) {
		t.Fatal("the comparison does not see the loss")
	}
	c.committedLayerProducers = func(id int64) ([]store_sqlite.ProducerCompleteness, error) {
		rows, err := f.store.AtGeneration(id).ProducerStates()
		if id == root {
			rows = slices.DeleteFunc(rows, func(row store_sqlite.ProducerCompleteness) bool {
				return row.Producer == string(graphview.CapSemantic)
			})
		}
		return rows, err
	}
	if got, err := c.completenessOver(t.Context(), head); err == nil {
		t.Fatalf("a generation that does not declare its semantics counts as known: %+v", got)
	}
}

// Two hubs changed at once have more callers than the closure takes. A sibling
// that built them directly over the base has a cut-short layer; a checkout that
// already holds one of the changes can still build a whole one.
func TestAnIncompleteLayerIsBuiltAgainOnlyWhereItCanBeWhole(t *testing.T) {
	tree := map[string]string{
		"go.mod":  "module example.invalid/hubs\n\ngo 1.24\n",
		"hub1.go": "package sym\n\nfunc Hub1(x int) int { return x }\n",
		"hub2.go": "package sym\n\nfunc Hub2(x int) int { return x }\n",
	}
	for i := range 6 {
		tree[fmt.Sprintf("c1_%d.go", i)] = fmt.Sprintf("package sym\n\nfunc C1_%d() int { return Hub1(%d) }\n", i, i)
		tree[fmt.Sprintf("c2_%d.go", i)] = fmt.Sprintf("package sym\n\nfunc C2_%d() int { return Hub2(%d) }\n", i, i)
	}
	for _, tc := range []struct {
		name       string
		limit      int
		first      string // the hub the checkout's own layer already has
		overParent bool
	}{
		{"the held layer has half of the change", 10, "hub1.go", true},
		{"the held layer does not help either", 4, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default().Index
			cfg.AffectedByReresolveMax = tc.limit
			f := newParityFixture(t, tree, cfg)
			changeHub := func(root, name string) {
				parityWriteFile(t, root, name, fmt.Sprintf("package sym\n\nfunc %s(x, y int) int { return x + y }\n", "Hub"+name[3:4]))
			}
			commit := func(root, message string) string {
				builderGit(t, root, "add", "-A")
				builderGit(t, root, "commit", "-m", message)
				return builderGit(t, root, "rev-parse", "HEAD")
			}
			settle := func(c *CheckoutCoordinator) (CheckoutCycle, store_sqlite.ViewGeneration) {
				t.Helper()
				out := c.reconcile(t.Context())
				if out.Err != nil || out.Rescheduled || out.Deferred {
					t.Fatalf("the cycle did not settle: %+v", out)
				}
				row, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
				return out, row
			}
			c, root := f.addCheckout(t, "alpha")
			for i := range 20 {
				parityWriteFile(t, root, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package sym\n\nfunc B%02d() int { return %d }\n", i, i))
			}
			if tc.first != "" {
				changeHub(root, tc.first)
			}
			branch := commit(root, "a branch")
			_, parent := settle(c)
			assertCompleteCommitProducers(t, f.store, parent.GenerationID)

			sibling, siblingRoot := f.addCheckout(t, "sibling")
			builderGit(t, siblingRoot, "reset", "--hard", branch)
			changeHub(siblingRoot, "hub2.go")
			target := commit(siblingRoot, "the second hub")
			sibling.RequestBaseRelease(f.anchor, "build directly over the base")
			_, incomplete := settle(sibling)
			if view, err := sibling.completenessOver(t.Context(), incomplete.GenerationID); err != nil || view.resolvesItsTree() || incomplete.BaseGenerationID != f.anchor {
				t.Fatalf("the sibling's layer %+v is not incomplete over the base: %+v, err %v", incomplete, view, err)
			}

			builderGit(t, root, "reset", "--hard", target)
			out, row := settle(c)
			if tc.overParent {
				if !out.CommitBuilt || row.BaseGenerationID != parent.GenerationID {
					t.Fatalf("built %t over %d, want a new layer over %d", out.CommitBuilt, row.BaseGenerationID, parent.GenerationID)
				}
				assertCompleteCommitProducers(t, f.store, row.GenerationID)
			} else if out.CommitBuilt || row.GenerationID != incomplete.GenerationID {
				t.Fatalf("the commit is served by %d (built %t), want the sibling's layer %d", row.GenerationID, out.CommitBuilt, incomplete.GenerationID)
			}
			for range 3 {
				if out, again := settle(c); out.CommitBuilt || out.DirtyBuilt || again.GenerationID != row.GenerationID {
					t.Fatalf("a poll built again: %+v", out)
				}
			}
		})
	}
}
