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
		Logger: zap.NewNop(), Debounce: time.Hour, PollInterval: -1,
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
	rows := commitGenerationsForCheckout(t, f.catalog, b.c.checkoutID)
	at := slices.IndexFunc(rows, func(row store_sqlite.ViewGeneration) bool {
		return row.State == store_sqlite.ViewGenerationBuilding
	})
	if at < 0 || rows[at].BaseGenerationID != first.GenerationID {
		t.Fatalf("no interrupted build over %d: %+v", first.GenerationID, rows)
	}

	// The sibling's layer is one path away and stands on the base, so it wins
	// every comparison.
	sibling := newNextCommitCheckout(t, f, "sibling")
	sibling.moveTo(t, nearly)
	sibling.c.RequestBaseRelease(first.BaseGenerationID, "build directly over the base")
	if row := sibling.build(t); row.BaseGenerationID != first.BaseGenerationID {
		t.Fatalf("the sibling built over %d, want the base %d", row.BaseGenerationID, first.BaseGenerationID)
	}
	if row := b.build(t); row.GenerationID != rows[at].GenerationID {
		t.Fatalf("the interrupted build %d was given up for %d over %d", rows[at].GenerationID, row.GenerationID, row.BaseGenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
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

func requireParentRefusal(t *testing.T, logs *observer.ObservedLogs, layer int64, reason string) {
	t.Helper()
	for _, entry := range logs.FilterMessage("checkout coordinator: committed layer not used as a build base").All() {
		if fields := entry.ContextMap(); fields["parent_generation"] == layer && fields["reason"] == reason {
			return
		}
	}
	t.Fatalf("no record says layer %d was refused for %q: %+v", layer, reason, logs.All())
}

// The closure over a parent can be wider than the one over the base: here the
// commit undoes one hub and changes another, so both hubs' callers count. The
// build falls back to the base, where the closure fits, and stays complete.
func TestNextCommitWithATruncatedClosureFallsBackToTheBase(t *testing.T) {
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
	f := newParityFixture(t, tree, cfg)
	c, root := f.addCheckout(t, "alpha")
	commit := func(message string) store_sqlite.ViewGeneration {
		t.Helper()
		builderGit(t, root, "add", "-A")
		builderGit(t, root, "commit", "-m", message)
		if out := c.reconcile(t.Context()); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("%s: %+v", message, out)
		}
		row, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
		return row
	}
	for i := range 20 {
		parityWriteFile(t, root, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package sym\n\nfunc B%02d() int { return %d }\n", i, i))
	}
	parityWriteFile(t, root, "hub1.go", "package sym\n\nfunc Hub1(x, y int) int { return x + y }\n")
	first := commit("the first hub")
	core, logs := observer.New(zapcore.InfoLevel)
	c.logger = zap.New(core)
	held := f.leases.Held()
	parityWriteFile(t, root, "hub1.go", tree["hub1.go"])
	parityWriteFile(t, root, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
	second := commit("the second hub instead")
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
