//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
)

func TestCommittedParentReuseBuildsOnlyTheNewBranchDelta(t *testing.T) {
	f := newCommittedBaseFixture(t)
	ctx := context.Background()
	parent, parentRoot := f.pinDependent(t, "parent")
	for i := range 20 {
		body := fmt.Sprintf("package fixture\nfunc Branch%d() { Helper() }\n", i)
		if err := os.WriteFile(filepath.Join(parentRoot, fmt.Sprintf("branch%d.go", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	builderGit(t, parentRoot, "add", "-A")
	builderGit(t, parentRoot, "commit", "-m", "shared branch delta")
	if out := parent.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("build parent: %+v", out)
	}
	parentID := f.routeOf(t, parent.checkoutID).CommitGenerationID
	parentRow, found := f.generation(parentID)
	if !found {
		t.Fatal("parent generation missing")
	}
	anchor := parentRow.BaseGenerationID
	parentHead := builderGit(t, parentRoot, "rev-parse", "HEAD")

	newChild := func(name, symbol string) (*CheckoutCoordinator, string) {
		t.Helper()
		c, root := f.pinDependent(t, name)
		builderGit(t, root, "reset", "--hard", parentHead)
		if err := os.WriteFile(filepath.Join(root, name+"_only.go"), []byte("package fixture\nfunc "+symbol+"() { Branch0() }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		builderGit(t, root, "add", "-A")
		builderGit(t, root, "commit", "-m", "one change above shared branch")
		return c, root
	}
	child, childRoot := newChild("child", "ChildOnly")
	if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("build child: %+v", out)
	}
	childRoute := f.routeOf(t, child.checkoutID)
	row, found := f.generation(childRoute.CommitGenerationID)
	if !found || row.BaseGenerationID != parentID {
		t.Fatalf("target rebuilt over primary %d, want retained committed parent %d: %+v", anchor, parentID, row)
	}
	if child.PinnedBaseGeneration() != anchor {
		t.Fatalf("pin reports %d, want dedicated anchor %d", child.PinnedBaseGeneration(), anchor)
	}
	if got := f.store.AtGeneration(row.GenerationID).GetRepoNodes(builderRepoPrefix); len(got) >= len(f.store.AtGeneration(parentID).GetRepoNodes(builderRepoPrefix)) {
		t.Fatal("child repeated the shared branch payload")
	}
	assertViewIsItsOwnTree(t, f, child.checkoutID, childRoot)
	if out := child.reconcile(ctx); out.Err != nil || out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
		t.Fatalf("unchanged child did not settle: %+v", out)
	}

	// Reuse never grows a chain of committed parents: another checkout uses
	// the same direct-over-dedicated parent, not the child just created.
	third, thirdRoot := newChild("third", "ThirdOnly")
	if out := third.reconcile(ctx); out.Err != nil {
		t.Fatal(out.Err)
	}
	thirdRow, _ := f.generation(f.routeOf(t, third.checkoutID).CommitGenerationID)
	if thirdRow.BaseGenerationID != parentID {
		t.Fatalf("committed parent depth grew: %+v", thirdRow)
	}
	assertViewIsItsOwnTree(t, f, third.checkoutID, thirdRoot)

	// The sweep still names the dedicated ancestor. Releasing it must
	// rebuild off-route over the family base and leave a coherent view.
	advanced, _ := f.advanceCommittedBase(t, "advanced.go", "Advanced")
	if out := third.reconcile(ctx); out.Err != nil || !out.BasePinned || out.CommitBuilt {
		t.Fatalf("immutable parent was lost on base advance: %+v", out)
	}
	if third.PinnedBaseGeneration() != anchor {
		t.Fatal("dedicated retirement anchor was lost")
	}
	if !third.RequestBaseRelease(anchor, "test releases committed parent anchor") {
		t.Fatal("release request refused")
	}
	if out := third.reconcile(ctx); out.Err != nil || !out.Recomposed || out.BasePinned {
		t.Fatalf("anchor release did not recompose: %+v", out)
	}
	row, _ = f.generation(f.routeOf(t, third.checkoutID).CommitGenerationID)
	if row.BaseGenerationID != advanced || third.PinnedBaseGeneration() != 0 {
		t.Fatalf("released parent remains pinned: %+v", row)
	}
	assertViewIsItsOwnTree(t, f, third.checkoutID, thirdRoot)
}

func committedParentReuseFixture(t *testing.T) (*committedBaseFixture, string, store_sqlite.ViewGeneration) {
	t.Helper()
	f := newCommittedBaseFixture(t)
	return committedParentReuseFixtureOver(t, f)
}

func committedParentReuseFixtureOver(t *testing.T, f *committedBaseFixture) (*committedBaseFixture, string, store_sqlite.ViewGeneration) {
	t.Helper()
	parent, root := f.pinDependent(t, "parent")
	for i := range 20 {
		builderWriteFile(t, root, fmt.Sprintf("branch%d.go", i), fmt.Sprintf("package fixture\nfunc Branch%d() { Helper() }\n", i))
	}
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "shared branch delta")
	if out := parent.reconcile(context.Background()); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("build parent: %+v", out)
	}
	row, found := f.generation(f.routeOf(t, parent.checkoutID).CommitGenerationID)
	if !found {
		t.Fatal("parent generation missing")
	}
	return f, root, row
}

func committedParentChild(t *testing.T, f *committedBaseFixture, parentRoot, name string) (*CheckoutCoordinator, string) {
	t.Helper()
	c, root := f.pinDependent(t, name)
	builderGit(t, root, "reset", "--hard", builderGit(t, parentRoot, "rev-parse", "HEAD"))
	builderWriteFile(t, root, name+"_only.go", "package fixture\nfunc "+name+"Only() { Branch0() }\n")
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "one new branch change")
	return c, root
}

func TestCommittedParentReuseReturnsToPrimaryAfterHEADMoves(t *testing.T) {
	for _, modified := range []bool{false, true} {
		t.Run(fmt.Sprintf("modified=%t", modified), func(t *testing.T) {
			f, parentRoot, parent := committedParentReuseFixture(t)
			c, root := committedParentChild(t, f, parentRoot, "child")
			ctx := context.Background()
			if out := c.reconcile(ctx); out.Err != nil {
				t.Fatal(out.Err)
			}
			row, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
			if row.BaseGenerationID != parent.GenerationID {
				t.Fatal("fixture did not borrow the committed parent")
			}
			builderWriteFile(t, root, "child_only.go", "package fixture\nfunc childOnly() { Branch1() }\n")
			builderGit(t, root, "add", "-A")
			builderGit(t, root, "commit", "-m", "stay near the borrowed branch")
			if out := c.reconcile(ctx); out.Err != nil {
				t.Fatal(out.Err)
			}
			row, _ = f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
			if row.BaseGenerationID != parent.GenerationID {
				t.Fatal("nearby HEAD move lost the useful committed parent")
			}
			builderGit(t, root, "reset", "--hard", builderGit(t, f.primary, "rev-parse", "HEAD"))
			if modified {
				builderWriteFile(t, root, "helper.go", "package fixture\nfunc Helper() { Updated() }\nfunc Updated() {}\n")
				builderGit(t, root, "add", "-A")
				builderGit(t, root, "commit", "-m", "one change on primary")
			}
			if out := c.reconcile(ctx); out.Err != nil {
				t.Fatal(out.Err)
			}
			row, _ = f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
			if row.BaseGenerationID != parent.BaseGenerationID || c.PinnedBaseGeneration() != 0 {
				t.Fatalf("moved checkout retained an unnecessarily distant parent: %+v pin=%d", row, c.PinnedBaseGeneration())
			}
			assertViewIsItsOwnTree(t, f, c.checkoutID, root)
		})
	}
}

func TestCommittedParentReusePreservesSemanticQuality(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	for _, baselineComplete := range []bool{false, true} {
		t.Run(fmt.Sprintf("baseline_complete=%t", baselineComplete), func(t *testing.T) {
			f := newUnpublishedCommittedBaseFixture(t)
			if baselineComplete {
				manager := goTypesManager(t)
				f.newBuilder = func(store *store_sqlite.Store) *SparseGenerationBuilder {
					b := builderNewBuilder(store)
					b.Semantic = manager
					return b
				}
			}
			builderWriteFile(t, f.primary, "go.mod", "module example.invalid/semanticquality\n\ngo 1.24\n")
			builderGit(t, f.primary, "add", "-A")
			builderGit(t, f.primary, "commit", "-m", "module base")
			f.publishBase(t)
			// The parent cannot finish its compiler pass. With no manager in
			// either build, this must still permit ordinary structural reuse.
			f.newBuilder = nil
			_, parentRoot, _ := committedParentReuseFixtureOver(t, f)
			c, root := committedParentChild(t, f, parentRoot, "child")
			ctx := context.Background()
			base, err := c.primaryBase(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, release, ok := c.chooseCommittedParent(ctx, base, builderGit(t, root, "rev-parse", "HEAD^{tree}"))
			if ok {
				release()
			}
			if ok == baselineComplete {
				t.Fatalf("semantic quality admission=%t with complete baseline=%t", ok, baselineComplete)
			}
		})
	}
}

func TestCommittedParentReuseRefusesChangedInputs(t *testing.T) {
	f, parentRoot, _ := committedParentReuseFixture(t)
	c, root := committedParentChild(t, f, parentRoot, "child")
	ctx := context.Background()
	base, err := c.primaryBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := builderGit(t, root, "rev-parse", "HEAD^{tree}")
	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"config", func() { c.configHash += "-changed" }},
		{"extractors", func() { c.extractors += "-changed" }},
		{"resolver", func() { c.resolverVersion += "-changed" }},
		{"dependency", func() { c.revisionMu.Lock(); c.revision += "-changed"; c.revisionMu.Unlock() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, extractors, resolver, revision := c.configHash, c.extractors, c.resolverVersion, c.dependencyRevision()
			tc.change()
			defer func() {
				c.configHash, c.extractors, c.resolverVersion = config, extractors, resolver
				c.revisionMu.Lock()
				c.revision = revision
				c.revisionMu.Unlock()
			}()
			if parent, release, ok := c.chooseCommittedParent(ctx, base, target); ok {
				release()
				t.Fatalf("changed %s reused parent %+v", tc.name, parent)
			}
		})
	}
}

func TestCommittedParentReuseRejectsUnavailableAncestry(t *testing.T) {
	for _, ancestor := range []string{"parent", "dedicated"} {
		t.Run(ancestor, func(t *testing.T) {
			f, parentRoot, row := committedParentReuseFixture(t)
			c, root := committedParentChild(t, f, parentRoot, "child")
			ctx := context.Background()
			base, err := c.primaryBase(ctx)
			if err != nil {
				t.Fatal(err)
			}
			target := builderGit(t, root, "rev-parse", "HEAD^{tree}")
			_, release, ok := c.chooseCommittedParent(ctx, base, target)
			if !ok {
				t.Fatal("complete parent was not reusable before withdrawal")
			}
			release()
			id := row.GenerationID
			if ancestor == "dedicated" {
				id = row.BaseGenerationID
			}
			if err := f.catalog.WithdrawProducer(ctx, id, string(graphview.CapIncomingEdges), "test missing incoming data"); err != nil {
				t.Fatal(err)
			}
			if _, release, ok := c.chooseCommittedParent(ctx, base, target); ok {
				release()
				t.Fatal("unavailable ancestor was reused")
			}
			if out := c.reconcile(ctx); out.Err != nil {
				t.Fatal(out.Err)
			}
			built, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
			if built.BaseGenerationID != base.generationID {
				t.Fatalf("fallback did not use primary: %+v", built)
			}
		})
	}
}

func TestCommittedParentReuseKeepsExactAdoptionFirst(t *testing.T) {
	f, parentRoot, _ := committedParentReuseFixture(t)
	first, firstRoot := committedParentChild(t, f, parentRoot, "first")
	// Force the existing direct path to establish an exact reusable row.
	base, err := first.primaryBase(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first.RequestBaseRelease(base.generationID, "establish direct exact generation")
	if out := first.reconcile(context.Background()); out.Err != nil {
		t.Fatal(out.Err)
	}
	exact := f.routeOf(t, first.checkoutID).CommitGenerationID
	second, secondRoot := f.pinDependent(t, "second")
	builderGit(t, secondRoot, "reset", "--hard", builderGit(t, firstRoot, "rev-parse", "HEAD"))
	out := second.reconcile(context.Background())
	if out.Err != nil || out.CommitBuilt || !out.CommitReused || out.CommitGenerationID != exact {
		t.Fatalf("near-parent selection displaced exact adoption: %+v", out)
	}
}

func TestCommittedParentReuseReleaseDuringBuildIsNotPublished(t *testing.T) {
	f, parentRoot, row := committedParentReuseFixture(t)
	c, _ := committedParentChild(t, f, parentRoot, "child")
	core, _ := observer.New(zap.InfoLevel)
	var once sync.Once
	c.builder.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "indexer: full index started" {
			once.Do(func() { c.RequestBaseRelease(row.BaseGenerationID, "release during committed build") })
		}
		return nil
	}))
	out := c.reconcile(context.Background())
	if out.Err != nil || !out.Rescheduled || out.CommitBuilt {
		t.Fatalf("released ancestor was routed during build: %+v", out)
	}
	if route := f.routeOf(t, c.checkoutID); route.CommitGenerationID != 0 {
		t.Fatalf("released ancestor got a published route: %+v", route)
	}
	if out := c.reconcile(context.Background()); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("release did not recover through direct build: %+v", out)
	}
	built, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	if built.BaseGenerationID != row.BaseGenerationID {
		t.Fatalf("recovery retained committed parent: %+v", built)
	}
}

func TestCommittedParentProducersRequireExplicitCompleteness(t *testing.T) {
	complete := []store_sqlite.ProducerCompleteness{
		{Producer: string(graphview.CapResolutionLocal), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapIncomingEdges), State: store_sqlite.ProducerStateComplete},
	}
	if !completeCommittedParentProducers(complete) {
		t.Fatal("complete pair refused")
	}
	if completeCommittedParentProducers(nil) || completeCommittedParentProducers(complete[:1]) {
		t.Fatal("unknown completeness accepted")
	}
	for _, state := range []store_sqlite.ProducerState{store_sqlite.ProducerStateIncomplete, store_sqlite.ProducerStateBuilding, store_sqlite.ProducerStateUnavailable, store_sqlite.ProducerStateDisabledByConfig} {
		for i := range complete {
			rows := append([]store_sqlite.ProducerCompleteness(nil), complete...)
			rows[i].State = state
			if completeCommittedParentProducers(rows) {
				t.Fatalf("accepted %s for %s", state, rows[i].Producer)
			}
		}
	}
}

// TestMissingExtendedConfigDoesNotRepeatBuilds: a layer marked because its
// tree lacks an ignored config is still built over by a later checkout, and a
// checkout that stands on it settles instead of rebuilding on every cycle.
func TestMissingExtendedConfigDoesNotRepeatBuilds(t *testing.T) {
	f := newCommittedBaseFixture(t)
	ctx := context.Background()
	parent, parentRoot := f.pinDependent(t, "parent")
	for i := range 20 {
		builderWriteFile(t, parentRoot, fmt.Sprintf("branch%d.go", i), fmt.Sprintf("package fixture\nfunc Branch%d() { Helper() }\n", i))
	}
	builderWriteFile(t, parentRoot, ".gitignore", "generated.json\n")
	builderWriteFile(t, parentRoot, "tsconfig.json", `{"extends":"./generated.json"}`+"\n")
	builderWriteFile(t, parentRoot, "util.ts", "export function greet() {}\n")
	builderWriteFile(t, parentRoot, "app.ts", "import { greet } from '$lib/util';\nexport function run() { greet(); }\n")
	builderGit(t, parentRoot, "add", "-A")
	builderGit(t, parentRoot, "commit", "-m", "shared branch delta")
	if out := parent.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("build parent: %+v", out)
	}
	requireMarked := func(generationID int64) {
		t.Helper()
		rows, err := f.store.AtGeneration(generationID).ProducerStates()
		if err != nil {
			t.Fatal(err)
		}
		marked := 0
		for _, row := range rows {
			if row.Reason == graphview.ReasonExtendedConfigMissing && row.State == store_sqlite.ProducerStateIncomplete {
				marked++
			}
		}
		if marked != 2 {
			t.Fatalf("generation %d is not marked for its missing config: %+v", generationID, rows)
		}
	}
	parentID := f.routeOf(t, parent.checkoutID).CommitGenerationID
	requireMarked(parentID)

	child, childRoot := f.pinDependent(t, "child")
	builderGit(t, childRoot, "reset", "--hard", builderGit(t, parentRoot, "rev-parse", "HEAD"))
	builderWriteFile(t, childRoot, "page.ts", "import { greet } from '$lib/util';\nexport function page() { greet(); }\n")
	builderGit(t, childRoot, "add", "-A")
	builderGit(t, childRoot, "commit", "-m", "one new branch change")
	if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("build child: %+v", out)
	}
	childID := f.routeOf(t, child.checkoutID).CommitGenerationID
	row, found := f.generation(childID)
	if !found || row.BaseGenerationID != parentID {
		t.Fatalf("the child did not build over the marked parent %d: %+v", parentID, row)
	}
	requireMarked(childID)
	if !child.completeCommittedLayer(ctx, childID) {
		t.Fatal("the marked child layer is not reusable, so every cycle that resolves it rebuilds it")
	}
	for range 2 {
		if out := child.reconcile(ctx); out.Err != nil || out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
			t.Fatalf("unchanged child did not settle: %+v", out)
		}
	}
}

func TestCommittedParentReusePreservesCompilerBindingsAndPathMasks(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	f := newUnpublishedCommittedBaseFixture(t)
	manager := goTypesManager(t)
	f.newBuilder = func(store *store_sqlite.Store) *SparseGenerationBuilder {
		b := builderNewBuilder(store)
		b.Semantic = manager
		return b
	}
	builderWriteFile(t, f.primary, "go.mod", "module example.invalid/parentreuse\n\ngo 1.24\n")
	types := func(result string) string {
		return "package fixture\ntype First struct{}\ntype Second struct{}\ntype Third struct{}\nfunc Make() " + result + " { return " + result + "{} }\n"
	}
	builderWriteFile(t, f.primary, "types.go", types("First"))
	builderWriteFile(t, f.primary, "binding.go", "package fixture\nfunc BindingConsumer() {\n value := Make()\n _ = value\n}\n")
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "typed base")
	f.publishBase(t)
	parent, parentRoot := f.pinDependent(t, "parent")
	for i := range 20 {
		builderWriteFile(t, parentRoot, fmt.Sprintf("branch%d.go", i), fmt.Sprintf("package fixture\nfunc Branch%d() { Helper() }\n", i))
	}
	builderWriteFile(t, parentRoot, "types.go", types("Second"))
	builderWriteFile(t, parentRoot, "inherited.go", "package fixture\nfunc ParentBinding() {\n inherited := Second{}\n _ = inherited\n}\n")
	builderWriteFile(t, parentRoot, "oldname.go", "package fixture\nfunc Renamed() {\n oldValue := Options{}\n _ = oldValue\n}\n")
	builderWriteFile(t, parentRoot, "gone.go", "package fixture\nfunc Gone() {\n goneValue := Options{}\n _ = goneValue\n}\n")
	builderGit(t, parentRoot, "add", "-A")
	builderGit(t, parentRoot, "commit", "-m", "typed shared branch")
	if out := parent.reconcile(context.Background()); out.Err != nil {
		t.Fatal(out.Err)
	}
	parentID := f.routeOf(t, parent.checkoutID).CommitGenerationID
	inherited := graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/inherited.go", Line: 3, Name: "inherited"}
	old := graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/oldname.go", Line: 3, Name: "oldValue"}
	gone := graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/gone.go", Line: 3, Name: "goneValue"}
	parentBindings, err := f.store.AtGeneration(parentID).SemanticBindingTypes([]graph.SemanticBindingSite{inherited, old, gone})
	if err != nil || parentBindings[inherited] != "Second" || parentBindings[old] != "Options" || parentBindings[gone] != "Options" {
		t.Fatalf("parent binding fixture is empty or wrong: %v err %v", parentBindings, err)
	}
	c, root := f.pinDependent(t, "child")
	builderGit(t, root, "reset", "--hard", builderGit(t, parentRoot, "rev-parse", "HEAD"))
	builderWriteFile(t, root, "types.go", types("Third"))
	builderGit(t, root, "mv", "oldname.go", "newname.go")
	builderGit(t, root, "rm", "gone.go")
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "typed child with rename and deletion")
	if out := c.reconcile(context.Background()); out.Err != nil {
		t.Fatal(out.Err)
	}
	row, _ := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	if row.BaseGenerationID != parentID {
		t.Fatalf("typed case did not exercise parent reuse: %+v", row)
	}
	masks, err := f.store.AtGeneration(row.GenerationID).FileMasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, mask := range masks {
		if mask.FilePath == inherited.FilePath && mask.Mode != store_sqlite.OwnershipContext {
			t.Fatal("child owns the parent-only binding fixture; inheritance check would be vacuous")
		}
	}
	m := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
	view, err := m.MaterializeCheckout(context.Background(), c.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	site := graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/binding.go", Line: 3, Name: "value"}
	bindings, err := view.Reader.(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{site})
	if err != nil || bindings[site] != "Third" {
		t.Fatalf("child compiler binding is stale: %v, %v", bindings, err)
	}
	if len(view.Reader.GetFileNodes(builderRepoPrefix+"/oldname.go")) != 0 || len(view.Reader.GetFileNodes(builderRepoPrefix+"/gone.go")) != 0 || len(view.Reader.GetFileNodes(builderRepoPrefix+"/newname.go")) == 0 {
		t.Fatal("rename/deletion masks did not survive parent reuse")
	}
	renamed := old
	renamed.FilePath = builderRepoPrefix + "/newname.go"
	carried, err := view.Reader.(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{inherited, old, gone, renamed})
	if err != nil || carried[inherited] != "Second" || carried[renamed] != "Options" {
		t.Fatalf("parent inheritance/renamed binding is wrong: %v err %v", carried, err)
	}
	if _, found := carried[old]; found {
		t.Fatal("old-path binding survived rename")
	}
	if _, found := carried[gone]; found {
		t.Fatal("deleted-path binding survived deletion")
	}
	flat := builderOpenStore(t, "typed-parent-oracle")
	builderIndexSemantic(manager)(t, flat, root)
	builderAssertReadersAgree(t, view.Reader, flat)
	// A normal full index does not persist its in-memory compiler binding
	// projection. Use an independent direct whole-module compiler pass as
	// the durable binding oracle, as the semantic-chain suite does.
	bindingOracle := builderOpenStore(t, "typed-parent-bindings")
	provider := goanalysis.NewProvider(goanalysis.ModeTypeCheck, false, zap.NewNop())
	defer provider.Close()
	if _, err := provider.EnrichRepo(bindingOracle, builderRepoPrefix, root); err != nil {
		t.Fatal(err)
	}
	expected, err := bindingOracle.SemanticBindingTypes([]graph.SemanticBindingSite{site})
	if err != nil || bindings[site] != expected[site] {
		t.Fatalf("binding differs from fresh compiler index: got %v want %v err %v", bindings, expected, err)
	}
	files := []string{builderRepoPrefix + "/oldname.go", builderRepoPrefix + "/gone.go"}
	seen := map[string]bool{}
	for _, node := range flat.AllNodes() {
		if node.FilePath != "" && !seen[node.FilePath] {
			seen[node.FilePath] = true
			files = append(files, node.FilePath)
		}
	}
	allBindings, err := c.ancestryLayerBase(view).(graph.SemanticBindingFileReader).SemanticBindingTypesForFiles(builderRepoPrefix, files)
	if err != nil {
		t.Fatal(err)
	}
	allExpected, err := bindingOracle.SemanticBindingTypesForFiles(builderRepoPrefix, files)
	if err != nil || !maps.Equal(allBindings, allExpected) {
		t.Fatalf("full compiler binding projection differs: got %v want %v err %v", allBindings, allExpected, err)
	}
}

func TestCommittedParentReuseReleasesDisplacedCandidate(t *testing.T) {
	f, parentRoot, better := committedParentReuseFixture(t)
	worse, worseRoot := committedParentChild(t, f, parentRoot, "worse")
	worse.RequestBaseRelease(better.BaseGenerationID, "build an independent direct candidate")
	if out := worse.reconcile(context.Background()); out.Err != nil {
		t.Fatal(out.Err)
	}
	worseRow, _ := f.generation(f.routeOf(t, worse.checkoutID).CommitGenerationID)
	if worseRow.BaseGenerationID != better.BaseGenerationID {
		t.Fatal("newer candidate is not direct over dedicated")
	}
	// The child of the older branch differs by one path; the newer, worse
	// candidate differs by two. Newest-first scanning must replace its lease.
	c, root := committedParentChild(t, f, parentRoot, "child")
	base, err := c.primaryBase(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before := f.leases.Held()
	parent, release, ok := c.chooseCommittedParent(context.Background(), base, builderGit(t, root, "rev-parse", "HEAD^{tree}"))
	if !ok {
		t.Fatal("no parent selected")
	}
	if parent.generationID != better.GenerationID || f.leases.InUse(worseRow.GenerationID) {
		release()
		t.Fatalf("displaced candidate remains selected or leased: selected %d better %d worse %d", parent.generationID, better.GenerationID, worseRow.GenerationID)
	}
	release()
	if f.leases.Held() != before {
		t.Fatal("replacing candidate leaked its ancestry lease")
	}
	_ = worseRoot
}

func TestCommittedParentReuseKeepsOldOwnExactAfterInterruptedPublication(t *testing.T) {
	f, parentRoot, _ := committedParentReuseFixture(t)
	c, root := committedParentChild(t, f, parentRoot, "child")
	ctx := context.Background()
	base, err := c.primaryBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ensureRoute(ctx, base); err != nil {
		t.Fatal(err)
	}
	target := builderGit(t, root, "rev-parse", "HEAD^{tree}")
	// Match a crash between durable commit-layer publication and the first
	// route flip: no process cache or route slot owns this completed build.
	exact, reused, err := c.resolveCommitLayer(ctx, base, target)
	if err != nil || reused {
		t.Fatalf("establish exact orphan: id %d reused %v err %v", exact, reused, err)
	}
	adopter, adopterRoot := f.pinDependent(t, "adopter")
	builderGit(t, adopterRoot, "reset", "--hard", builderGit(t, root, "rev-parse", "HEAD"))
	if out := adopter.reconcile(ctx); out.Err != nil || !out.CommitReused || out.CommitGenerationID != exact {
		t.Fatalf("sibling did not protect exact published row: %+v", out)
	}
	for i := range maxSharedCommitLayerCandidates + 1 {
		id, err := f.catalog.CreateViewGeneration(ctx, store_sqlite.ViewGeneration{
			OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID,
			LayerID: fmt.Sprintf("noise-%d", i), CheckoutID: c.checkoutID,
			GenerationKind: CommitLayerGenerationKind, TreeOID: fmt.Sprintf("%040x", i+1),
			ConfigHash: "unrelated", State: store_sqlite.ViewGenerationBuilding, CreatedAt: int64(i + 1),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.catalog.PublishViewGeneration(ctx, id, int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	// Place a genuinely reusable near parent inside the bounded scan, while
	// the exact own row is now outside it. Neither row changes its identity.
	recent, recentRoot := f.pinDependent(t, "recent")
	builderGit(t, recentRoot, "reset", "--hard", builderGit(t, parentRoot, "rev-parse", "HEAD"))
	builderWriteFile(t, recentRoot, "recent.go", "package fixture\nfunc Recent() { Branch0() }\n")
	builderGit(t, recentRoot, "add", "-A")
	builderGit(t, recentRoot, "commit", "-m", "recent")
	near, _, err := recent.resolveCommitLayer(ctx, base, builderGit(t, recentRoot, "rev-parse", "HEAD^{tree}"))
	if err != nil || near <= exact {
		t.Fatalf("establish recent near parent: %d err %v", near, err)
	}
	if route := f.routeOf(t, c.checkoutID); route.CommitGenerationID != 0 {
		t.Fatal("interrupted-publication fixture already has a commit route")
	}
	out := c.reconcile(ctx)
	if out.Err != nil || out.CommitBuilt || !out.CommitReused || out.CommitGenerationID != exact {
		t.Fatalf("older exact own publication lost to near-parent build: %+v", out)
	}
}

func TestCommittedParentReuseLeasesAndCancellation(t *testing.T) {
	f, parentRoot, row := committedParentReuseFixture(t)
	c, root := committedParentChild(t, f, parentRoot, "child")
	base, err := c.primaryBase(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	target := builderGit(t, root, "rev-parse", "HEAD^{tree}")
	before := f.leases.Held()
	_, release, ok := c.chooseCommittedParent(context.Background(), base, target)
	if !ok {
		t.Fatal("complete parent was not selected")
	}
	if !f.leases.InUse(row.GenerationID) || !f.leases.InUse(row.BaseGenerationID) {
		release()
		t.Fatal("selected parent ancestry was not leased")
	}
	release()
	if f.leases.Held() != before {
		t.Fatal("parent selection leaked its ancestry lease")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, release, ok := c.chooseCommittedParent(ctx, base, target); ok {
		release()
		t.Fatal("cancelled selection accepted a parent")
	}
	if f.leases.Held() != before {
		t.Fatal("cancelled selection leaked a lease")
	}
}

func TestBorrowedCommittedParentCollectsAfterLastChildRetires(t *testing.T) {
	f, parentRoot, parent := committedParentReuseFixture(t)
	child, childRoot := committedParentChild(t, f, parentRoot, "child")
	ctx := t.Context()
	if out := child.reconcile(ctx); out.Err != nil {
		t.Fatal(out.Err)
	}
	borrowed := f.routeOf(t, child.checkoutID)
	row, _ := f.generation(borrowed.CommitGenerationID)
	if row.BaseGenerationID != parent.GenerationID {
		t.Fatal("child did not borrow parent")
	}
	// The owner's routed dirty layer and the borrower's immutable layer
	// independently pin the parent. Neither can be collected through a route.
	ownerRoute := f.routeOf(t, parent.CheckoutID)
	if err := f.store.RetirePayloadGeneration(ctx, ownerRoute.DirtyGenerationID, f.leases.InUse); !errors.Is(err, store_sqlite.ErrCatalogGenerationReferenced) {
		t.Fatalf("routed child lost protection: %v", err)
	}
	if err := f.catalog.DeleteCheckoutRoute(ctx, parent.CheckoutID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, ownerRoute.DirtyGenerationID, f.leases.InUse); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, parent.GenerationID, f.leases.InUse); !errors.Is(err, store_sqlite.ErrCatalogGenerationReferenced) {
		t.Fatalf("removing the first child lost the borrower's protection: %v", err)
	}
	assertViewIsItsOwnTree(t, f, child.checkoutID, childRoot)
	// Moving the borrower back to primary removes it from the live stack,
	// but the branch-switch cache's superseded child still references it.
	builderGit(t, childRoot, "reset", "--hard", builderGit(t, f.primary, "rev-parse", "HEAD"))
	if out := child.reconcile(ctx); out.Err != nil {
		t.Fatal(out.Err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, borrowed.DirtyGenerationID, f.leases.InUse); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, parent.GenerationID, f.leases.InUse); !errors.Is(err, store_sqlite.ErrCatalogGenerationReferenced) {
		t.Fatalf("cached child no longer protects parent: %v", err)
	}
	// A reader of the parent can outlive the last cached child.
	lease := f.leases.Acquire(parent.GenerationID)
	child.forgetRetained(borrowed.CommitGenerationID)
	if err := f.store.RetirePayloadGeneration(ctx, borrowed.CommitGenerationID, f.leases.InUse); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, parent.GenerationID, f.leases.InUse); !errors.Is(err, store_sqlite.ErrPayloadGenerationInUse) {
		t.Fatalf("last child release bypassed parent lease: %v", err)
	}
	lease.Release()
	if err := f.store.RetirePayloadGeneration(ctx, parent.GenerationID, f.leases.InUse); err != nil {
		t.Fatal(err)
	}
	if _, found := f.generation(parent.GenerationID); found {
		t.Fatal("borrowed parent remained after last child retired")
	}
}

// parityFixture is a testing.TB-compatible committed-base fixture using only
// baseline coordinator/store APIs so both parity tests and cross-ref benchmarks
// share the same setup without touching other test files.
type parityFixture struct {
	*coordinatorFixture
	publisher *dedicatedBasePublisher
	identity  store_sqlite.DedicatedBaseIdentity
	cfg       config.IndexConfig
	clock     int64
	anchor    int64
}

func parityWriteFile(tb testing.TB, root, rel, content string) {
	tb.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		tb.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		tb.Fatalf("write %s: %v", full, err)
	}
}

func newParityFixture(tb testing.TB, tree map[string]string, cfg config.IndexConfig) *parityFixture {
	tb.Helper()
	f := newCoordinatorFixtureWithTree(tb, tree)
	authority, err := f.catalog.AcquireDedicatedBaseAuthority(context.Background(), store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: f.graphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: f.primaryID, Incarnation: "incarnation-primary"},
		Token:   "authority-parity",
	})
	if err != nil {
		tb.Fatalf("acquire dedicated base authority: %v", err)
	}
	pf := &parityFixture{
		coordinatorFixture: f,
		publisher:          &dedicatedBasePublisher{runtime: &dedicatedBaseRuntime{store: f.store}, authority: authority},
		identity:           store_sqlite.DedicatedBaseIdentity{ConfigHash: "parity-config", ExtractorVersions: "parity-ext", ResolverVersion: "parity-res"},
		cfg:                cfg,
		clock:              1,
	}
	pf.anchor = pf.publishBase(tb)
	return pf
}

func (f *parityFixture) newBuilder() *SparseGenerationBuilder {
	b := builderNewBuilder(f.store)
	b.Config = f.cfg
	return b
}

func (f *parityFixture) publishBase(tb testing.TB) int64 {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f.clock++
	res, err := f.publisher.ensureCurrent(ctx, f.leases, func(ctx context.Context) (dedicatedBaseObservation, error) {
		row, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
		if err != nil || !found {
			return dedicatedBaseObservation{}, fmt.Errorf("dedicated graph found=%v err=%v", found, err)
		}
		id := f.identity
		id.TreeOID = builderGit(tb, f.primary, "rev-parse", "HEAD^{tree}")
		return dedicatedBaseObservation{
			Identity: id, ExpectedActiveGenerationID: row.ActiveGenerationID,
			RootPath: f.primary, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			ProvenanceCommitOID: builderGit(tb, f.primary, "rev-parse", "HEAD"),
			CreatedAt:           f.clock, Builder: *f.newBuilder(),
		}, nil
	})
	if err != nil {
		tb.Fatalf("publish base: %v", err)
	}
	return res.Adoption.GenerationID
}

func (f *parityFixture) addCheckout(tb testing.TB, name string) (*CheckoutCoordinator, string) {
	tb.Helper()
	root := filepath.Join(filepath.Dir(f.worktree), name)
	builderGit(tb, f.primary, "worktree", "add", "-b", name, root)
	now := time.Now().Unix()
	checkout := store_sqlite.Checkout{
		CheckoutID: "checkout-" + name, Incarnation: "inc-" + name, FamilyID: f.familyID,
		RootPath: root, GitDir: filepath.Join(f.primary, ".git", "worktrees", name),
		AdminName: name, State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		HeadRef: "refs/heads/" + name, HeadTree: builderGit(tb, root, "rev-parse", "HEAD^{tree}"),
		LastAccessible: now, LastSeen: now,
	}
	if err := f.catalog.AllocateCheckout(context.Background(), checkout); err != nil {
		tb.Fatalf("allocate checkout %s: %v", name, err)
	}
	return f.openCoordinator(tb, checkout.CheckoutID, root), root
}

func (f *parityFixture) openCoordinator(tb testing.TB, checkoutID, root string) *CheckoutCoordinator {
	tb.Helper()
	c, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID: checkoutID, CheckoutRoot: root, FamilyID: f.familyID,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		Store: f.store, Builder: f.newBuilder(), Leases: f.leases,
		Config: f.cfg, ConfigSections: dedicatedBaseConfigSections(config.Default()),
		Logger: zap.NewNop(), Debounce: time.Hour, PollInterval: -1,
	})
	if err != nil {
		tb.Fatalf("NewCheckoutCoordinator(%s): %v", checkoutID, err)
	}
	tb.Cleanup(func() { _ = c.Close() })
	if !c.awaitRacyIndexHeal(30 * time.Second) {
		tb.Fatalf("awaitRacyIndexHeal(%s): timed out", checkoutID)
	}
	return c
}

func (f *parityFixture) routeOf(tb testing.TB, checkoutID string) store_sqlite.CheckoutRoute {
	tb.Helper()
	route, found, err := f.catalog.GetCheckoutRoute(context.Background(), checkoutID)
	if err != nil || !found {
		tb.Fatalf("route of %s: found=%v err=%v", checkoutID, found, err)
	}
	return route
}

func assertCompleteCommitProducers(t *testing.T, store *store_sqlite.Store, genID int64) {
	t.Helper()
	states, err := store.AtGeneration(genID).ProducerStates()
	if err != nil {
		t.Fatalf("ProducerStates(%d): %v", genID, err)
	}
	if !completeCommittedParentProducers(states) {
		t.Fatalf("generation %d producers not complete: %+v", genID, states)
	}
}

func countAllCommitGenerations(t *testing.T, f *parityFixture, checkoutID, treeOID string) int {
	t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: f.graphID, OwnerKind: checkoutLayerOwnerKind,
	})
	if err != nil {
		t.Fatalf("ListViewGenerations: %v", err)
	}
	n := 0
	for _, row := range rows {
		if row.GenerationKind == CommitLayerGenerationKind && row.CheckoutID == checkoutID && row.TreeOID == treeOID {
			n++
		}
	}
	return n
}

func countGenerationsWithBase(t *testing.T, f *parityFixture, baseID int64, treeOID string) int {
	t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: f.graphID, OwnerKind: checkoutLayerOwnerKind,
	})
	if err != nil {
		t.Fatalf("ListViewGenerations: %v", err)
	}
	n := 0
	for _, row := range rows {
		if row.GenerationKind == CommitLayerGenerationKind && row.BaseGenerationID == baseID && (treeOID == "" || row.TreeOID == treeOID) {
			n++
		}
	}
	return n
}

func TestCommittedParentParityAcrossCandidateOrderAndDirectOracle(t *testing.T) {
	const leaves = 205
	baseTree := closureBudgetMixedTree(leaves, false)
	baseTree["go.mod"] = "module example.invalid/parity\n\ngo 1.24\n"
	baseTree["removed_in_parent.go"] = "package dedicated\n\nconst RemovedWitness = \"REMOVED_IN_PARENT_WITNESS\"\n"
	editedHub := closureBudgetMixedTree(leaves, true)["hub.go"]

	cfg := config.Default().Index
	cfg.AffectedByReresolveMax = 0
	cfg.DeclaredContextMax = 202

	applyParentFiles := func(tb testing.TB, root string, count int) {
		tb.Helper()
		for i := range count {
			parityWriteFile(tb, root, fmt.Sprintf("branch%02d.go", i), fmt.Sprintf("package dedicated\n\nfunc Branch%02d() int { return Helper000() }\n", i))
		}
		parityWriteFile(tb, root, "parent_witness.go", "package dedicated\n\nconst ParentWitness = \"BORROWED_PARENT_WITNESS_TOKEN\"\n")
		parityWriteFile(tb, root, "parent_deleted_by_child.go", "package dedicated\n\nconst ParentDeletedByChild = \"PARENT_DELETED_BY_CHILD_TOKEN\"\n")
		builderGit(tb, root, "rm", "removed_in_parent.go")
		builderGit(tb, root, "add", "-A")
		builderGit(tb, root, "commit", "-m", fmt.Sprintf("parent-%d", count))
	}
	applyTargetWithDirty := func(tb testing.TB, root string) {
		tb.Helper()
		applyParentFiles(tb, root, 14)
		builderGit(tb, root, "rm", "parent_deleted_by_child.go")
		parityWriteFile(tb, root, "hub.go", editedHub)
		builderGit(tb, root, "add", "-A")
		builderGit(tb, root, "commit", "-m", "target-tree")
		parityWriteFile(tb, root, "dirty_witness.go", "package dedicated\n\nfunc DirtyCaller() int { return Hub(1, 2) }\n")
	}

	// Isolated direct-base oracle so exact adoption cannot suppress borrowing.
	ctx := context.Background()
	oracleF := newParityFixture(t, baseTree, cfg)
	oracleAnchor := oracleF.anchor
	oracleC, oracleRoot := oracleF.addCheckout(t, "oracle")
	applyTargetWithDirty(t, oracleRoot)
	if out := oracleC.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("oracle reconcile: %+v", out)
	}
	oracleRoute := oracleF.routeOf(t, oracleC.checkoutID)
	oracleRow, _ := oracleF.generation(oracleRoute.CommitGenerationID)
	if oracleRow.BaseGenerationID != oracleAnchor {
		t.Fatalf("oracle base = %d, want anchor %d", oracleRow.BaseGenerationID, oracleAnchor)
	}
	assertCompleteCommitProducers(t, oracleF.store, oracleRoute.CommitGenerationID)
	oracleMat := &graphview.Materializer{Store: oracleF.store, Catalog: oracleF.catalog, Leases: oracleF.leases}
	oracleView, err := oracleMat.MaterializeCheckout(ctx, oracleC.checkoutID)
	if err != nil {
		t.Fatalf("MaterializeCheckout(oracle): %v", err)
	}
	defer oracleView.Close()
	oracleSearcher, err := oracleC.textSearcher(ctx)
	if err != nil {
		t.Fatalf("oracle textSearcher: %v", err)
	}
	if got := oracleSearcher.Grep("BORROWED_PARENT_WITNESS_TOKEN", 0); len(got) != 1 || got[0].Path != "parent_witness.go" {
		t.Fatalf("oracle text witness = %+v, want parent_witness.go", got)
	}
	if got := oracleSearcher.Grep("PARENT_DELETED_BY_CHILD_TOKEN", 0); len(got) != 0 {
		t.Fatalf("oracle child-deleted parent text witness leaked: %+v", got)
	}
	oracleNodes := builderRenderNodes(oracleView.Reader.AllNodes())
	oracleEdges := builderRenderEdges(oracleView.Reader.AllEdges())
	oracleNodeCount := oracleView.Reader.NodeCount()
	oracleEdgeCount := oracleView.Reader.EdgeCount()
	oracleHub := oracleView.Reader.FindNodesByName("Hub")
	if len(oracleHub) != 1 {
		t.Fatalf("oracle Hub nodes = %d, want 1", len(oracleHub))
	}
	hubID := oracleHub[0].ID
	oracleHubIn := builderRenderEdges(oracleView.Reader.GetInEdges(hubID))
	oracleHubOut := builderRenderEdges(oracleView.Reader.GetOutEdges(hubID))
	if len(oracleHubIn) < leaves+1 || len(oracleHubOut) < leaves {
		t.Fatalf("oracle Hub edges in=%d out=%d, want >=%d and >=%d", len(oracleHubIn), len(oracleHubOut), leaves+1, leaves)
	}
	witnessFiles := []string{
		builderRepoPrefix + "/hub.go",
		builderRepoPrefix + "/parent_witness.go",
		builderRepoPrefix + "/parent_deleted_by_child.go",
		builderRepoPrefix + "/removed_in_parent.go",
		builderRepoPrefix + "/dirty_witness.go",
		builderRepoPrefix + fmt.Sprintf("/leaf%03d.go", leaves-1),
		builderRepoPrefix + fmt.Sprintf("/ctx%03d.go", leaves-1),
	}
	oracleFileNodes := make(map[string][]string, len(witnessFiles))
	for _, p := range witnessFiles {
		oracleFileNodes[p] = builderRenderNodes(oracleView.Reader.GetFileNodes(p))
	}

	assertMatchesOracle := func(t *testing.T, f *parityFixture, c *CheckoutCoordinator, wantBase int64) {
		t.Helper()
		route := f.routeOf(t, c.checkoutID)
		row, found := f.generation(route.CommitGenerationID)
		if !found || row.BaseGenerationID != wantBase {
			t.Fatalf("commit base = %d (found=%v), want %d", row.BaseGenerationID, found, wantBase)
		}
		assertCompleteCommitProducers(t, f.store, route.CommitGenerationID)
		mat := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
		view, err := mat.MaterializeCheckout(ctx, c.checkoutID)
		if err != nil {
			t.Fatalf("MaterializeCheckout(%s): %v", c.checkoutID, err)
		}
		defer view.Close()
		gens := view.Generations()
		seen := make(map[int64]bool, len(gens))
		for _, id := range gens {
			if seen[id] {
				t.Fatalf("duplicate ancestor generation %d in %v", id, gens)
			}
			seen[id] = true
		}
		builderSameStrings(t, "AllNodes", builderRenderNodes(view.Reader.AllNodes()), oracleNodes)
		builderSameStrings(t, "AllEdges", builderRenderEdges(view.Reader.AllEdges()), oracleEdges)
		if got := view.Reader.NodeCount(); got != oracleNodeCount {
			t.Errorf("NodeCount = %d, oracle %d", got, oracleNodeCount)
		}
		if got := view.Reader.EdgeCount(); got != oracleEdgeCount {
			t.Errorf("EdgeCount = %d, oracle %d", got, oracleEdgeCount)
		}
		builderSameStrings(t, "Hub.InEdges", builderRenderEdges(view.Reader.GetInEdges(hubID)), oracleHubIn)
		builderSameStrings(t, "Hub.OutEdges", builderRenderEdges(view.Reader.GetOutEdges(hubID)), oracleHubOut)
		for _, p := range witnessFiles {
			builderSameStrings(t, "GetFileNodes("+p+")", builderRenderNodes(view.Reader.GetFileNodes(p)), oracleFileNodes[p])
		}
		if len(view.Reader.GetFileNodes(builderRepoPrefix+"/removed_in_parent.go")) != 0 {
			t.Fatal("tombstoned parent file leaked into composed view")
		}
		searcher, err := c.textSearcher(ctx)
		if err != nil {
			t.Fatalf("textSearcher(%s): %v", c.checkoutID, err)
		}
		if got := searcher.Grep("BORROWED_PARENT_WITNESS_TOKEN", 0); len(got) != 1 || got[0].Path != "parent_witness.go" {
			t.Fatalf("borrowed parent text witness = %+v, want parent_witness.go", got)
		}
		if got := searcher.Grep("REMOVED_IN_PARENT_WITNESS", 0); len(got) != 0 {
			t.Fatalf("tombstoned parent text witness leaked: %+v", got)
		}
		if got := searcher.Grep("PARENT_DELETED_BY_CHILD_TOKEN", 0); len(got) != 0 {
			t.Fatalf("child-deleted parent-only text witness leaked: %+v", got)
		}
		if got := searcher.Grep("DirtyCaller", 0); len(got) != 1 || got[0].Path != "dirty_witness.go" {
			t.Fatalf("dirty text witness = %+v, want dirty_witness.go", got)
		}
	}

	buildParent := func(t *testing.T, f *parityFixture, anchor int64, name string, count int) (*CheckoutCoordinator, int64) {
		t.Helper()
		p, root := f.addCheckout(t, name)
		applyParentFiles(t, root, count)
		p.RequestBaseRelease(anchor, "force direct candidate over anchor")
		if out := p.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("build %s: %+v", name, out)
		}
		id := f.routeOf(t, p.checkoutID).CommitGenerationID
		row, _ := f.generation(id)
		if row.BaseGenerationID != anchor {
			t.Fatalf("%s base = %d, want direct anchor %d", name, row.BaseGenerationID, anchor)
		}
		return p, id
	}

	t.Run("P1-first", func(t *testing.T) {
		f := newParityFixture(t, baseTree, cfg)
		p1C, p1ID := buildParent(t, f, f.anchor, "p1", 14)
		_, _ = buildParent(t, f, f.anchor, "p2", 10)
		child, childRoot := f.addCheckout(t, "target")
		applyTargetWithDirty(t, childRoot)
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("P1-first reconcile: %+v", out)
		}
		assertMatchesOracle(t, f, child, p1ID)
		// Parity must survive removing the source checkout and restarting a new coordinator.
		if err := f.catalog.DeleteCheckoutRoute(ctx, p1C.checkoutID); err != nil {
			t.Fatal(err)
		}
		if err := child.Close(); err != nil {
			t.Fatal(err)
		}
		restarted := f.openCoordinator(t, child.checkoutID, childRoot)
		if out := restarted.reconcile(ctx); out.Err != nil || out.CommitBuilt || out.DirtyBuilt {
			t.Fatalf("restarted reconcile: %+v", out)
		}
		assertMatchesOracle(t, f, restarted, p1ID)
	})

	t.Run("P2-only_then_P2-then-P1", func(t *testing.T) {
		f := newParityFixture(t, baseTree, cfg)
		_, p2ID := buildParent(t, f, f.anchor, "p2", 10)

		childP2, rootP2 := f.addCheckout(t, "target-p2")
		applyTargetWithDirty(t, rootP2)
		if out := childP2.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("P2-only reconcile: %+v", out)
		}
		assertMatchesOracle(t, f, childP2, p2ID)

		// A finished layer of the same tree is adopted whatever it was built over.
		// This one is made incomplete, so that the next checkout has to build.
		if err := f.catalog.WithdrawProducer(ctx, f.routeOf(t, childP2.checkoutID).CommitGenerationID,
			string(graphview.CapIncomingEdges), "test"); err != nil {
			t.Fatal(err)
		}
		// Now add closer P1 directly over anchor; a fresh checkout must select P1
		// over older P2 and remain in exact parity with the direct oracle.
		_, p1ID := buildParent(t, f, f.anchor, "p1", 14)
		childP1, rootP1 := f.addCheckout(t, "target-p1")
		applyTargetWithDirty(t, rootP1)
		if out := childP1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("P2-then-P1 reconcile: %+v", out)
		}
		assertMatchesOracle(t, f, childP1, p1ID)
	})

	t.Run("semantic-disabled", func(t *testing.T) {
		smallTree := closureBudgetMixedTree(8, false)
		smallTree["go.mod"] = "module example.invalid/paritysem\n\ngo 1.24\n"
		smallTree["removed_in_parent.go"] = "package dedicated\n\nconst RemovedWitness = \"REMOVED_IN_PARENT_WITNESS\"\n"
		f := newParityFixture(t, smallTree, config.Default().Index)
		_, p1ID := buildParent(t, f, f.anchor, "p1", 15)
		child, childRoot := f.addCheckout(t, "target-sem")
		applyParentFiles(t, childRoot, 15)
		parityWriteFile(t, childRoot, "hub.go", closureBudgetMixedTree(8, true)["hub.go"])
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "target-sem")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("semantic-disabled reconcile: %+v", out)
		}
		genID := f.routeOf(t, child.checkoutID).CommitGenerationID
		row, _ := f.generation(genID)
		if row.BaseGenerationID != p1ID {
			t.Fatalf("semantic-disabled base = %d, want p1 %d", row.BaseGenerationID, p1ID)
		}
		// Provider unavailability must never masquerade as closure truncation.
		assertCompleteCommitProducers(t, f.store, genID)
		states, err := f.store.AtGeneration(genID).ProducerStates()
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range states {
			if st.Producer == string(graphview.CapSemantic) && st.State == store_sqlite.ProducerStateComplete {
				t.Fatalf("semantic-disabled arm unexpectedly reported complete CapSemantic: %+v", st)
			}
		}
	})
}

func TestCommittedParentDeclinesTruncationAndFallbackGuards(t *testing.T) {
	ctx := context.Background()
	symmetricTree := func(callers int) map[string]string {
		tree := map[string]string{
			"go.mod":  "module example.invalid/sym\n\ngo 1.24\n",
			"hub1.go": "package sym\n\nfunc Hub1(x int) int { return x }\n",
			"hub2.go": "package sym\n\nfunc Hub2(x int) int { return x }\n",
		}
		for i := range callers {
			tree[fmt.Sprintf("c1_%03d.go", i)] = fmt.Sprintf("package sym\n\nfunc C1_%03d() int { return Hub1(%d) }\n", i, i)
			tree[fmt.Sprintf("c2_%03d.go", i)] = fmt.Sprintf("package sym\n\nfunc C2_%03d() int { return Hub2(%d) }\n", i, i)
		}
		return tree
	}
	writeBranch := func(tb testing.TB, root string, count int) {
		tb.Helper()
		for i := range count {
			parityWriteFile(tb, root, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package sym\n\nfunc B%02d() int { return %d }\n", i, i))
		}
	}

	t.Run("symmetric_diff_declines_pre_write_and_falls_back_complete", func(t *testing.T) {
		cfg := config.Default().Index
		cfg.AffectedByReresolveMax = 10
		f := newParityFixture(t, symmetricTree(6), cfg)
		anchor := f.anchor
		p1, p1Root := f.addCheckout(t, "p1")
		writeBranch(t, p1Root, 16)
		builderWriteFile(t, p1Root, "hub1.go", "package sym\n\nfunc Hub1(x, y int) int { return x + y }\n")
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1ID := f.routeOf(t, p1.checkoutID).CommitGenerationID

		child, childRoot := f.addCheckout(t, "child")
		writeBranch(t, childRoot, 16)
		builderWriteFile(t, childRoot, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "target")
		beforeLeases := f.leases.Held()
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt || out.BasePinned {
			t.Fatalf("child reconcile: %+v", out)
		}
		if got := countGenerationsWithBase(t, f, p1ID, ""); got != 0 {
			t.Fatalf("declined parent allocated %d generations, want 0", got)
		}
		row, _ := f.generation(f.routeOf(t, child.checkoutID).CommitGenerationID)
		if row.BaseGenerationID != anchor || child.PinnedBaseGeneration() != 0 {
			t.Fatalf("fallback row = %+v pin=%d, want anchor %d", row, child.PinnedBaseGeneration(), anchor)
		}
		assertCompleteCommitProducers(t, f.store, row.GenerationID)
		if f.leases.Held() != beforeLeases {
			t.Fatalf("leaked leases after fallback: before=%d after=%d", beforeLeases, f.leases.Held())
		}
		if out := child.reconcile(ctx); out.Err != nil || out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
			t.Fatalf("second reconcile not exact hit: %+v", out)
		}
	})

	t.Run("yield_resumes_the_selected_parent_or_its_primary_fallback", func(t *testing.T) {
		cfg := config.Default().Index
		cfg.AffectedByReresolveMax = 4
		f := newParityFixture(t, symmetricTree(6), cfg)
		parent, root := f.addCheckout(t, "parent")
		writeBranch(t, root, 16)
		builderGit(t, root, "add", "-A")
		builderGit(t, root, "commit", "-m", "parent")
		p := parent.reconcile(ctx)
		if p.Err != nil || !p.CommitBuilt {
			t.Fatalf("parent reconcile: %+v", p)
		}

		for _, tc := range []struct {
			name, path, body string
			wantBase         int64
		}{
			{"borrowed", "leaf.go", "package sym\n\nfunc Leaf() int { return 1 }\n", p.CommitGenerationID},
			{"fallback", "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n", f.anchor},
		} {
			t.Run(tc.name, func(t *testing.T) {
				child, root := f.addCheckout(t, tc.name)
				writeBranch(t, root, 16)
				builderWriteFile(t, root, tc.path, tc.body)
				builderGit(t, root, "add", "-A")
				builderGit(t, root, "commit", "-m", tc.name)

				yieldCtx, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				child.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
					if stage == commitStagePassDone {
						cancel(errBackgroundLaneYield)
					}
				}
				interrupted := child.reconcile(yieldCtx)
				child.builder.commitStageReached = nil
				rows := commitGenerationsForCheckout(t, f.catalog, child.checkoutID)
				if !errors.Is(interrupted.Err, context.Canceled) || len(rows) != 1 ||
					rows[0].State != store_sqlite.ViewGenerationBuilding || rows[0].BaseGenerationID != tc.wantBase {
					t.Fatalf("interrupted build = %+v, generations = %+v, want suspended over %d", interrupted, rows, tc.wantBase)
				}
				out := child.reconcile(ctx)
				if out.Err != nil || !out.CommitBuilt || out.CommitGenerationID != rows[0].GenerationID || out.BasePinned != (tc.wantBase != f.anchor) {
					t.Fatalf("resumed build = %+v, want same generation %d over %d", out, rows[0].GenerationID, tc.wantBase)
				}
			})
		}
	})

	t.Run("both_plans_truncate_publishes_truthful_incomplete", func(t *testing.T) {
		cfg := config.Default().Index
		cfg.AffectedByReresolveMax = 4
		f := newParityFixture(t, symmetricTree(6), cfg)
		anchor := f.anchor
		p1, p1Root := f.addCheckout(t, "p1")
		writeBranch(t, p1Root, 16)
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1ID := f.routeOf(t, p1.checkoutID).CommitGenerationID

		child, childRoot := f.addCheckout(t, "child")
		writeBranch(t, childRoot, 16)
		builderWriteFile(t, childRoot, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "target")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("child reconcile: %+v", out)
		}
		if got := countGenerationsWithBase(t, f, p1ID, ""); got != 0 {
			t.Fatalf("declined parent allocated %d generations, want 0", got)
		}
		row, _ := f.generation(f.routeOf(t, child.checkoutID).CommitGenerationID)
		if row.BaseGenerationID != anchor {
			t.Fatalf("fallback base = %d, want anchor %d", row.BaseGenerationID, anchor)
		}
		states, err := f.store.AtGeneration(row.GenerationID).ProducerStates()
		if err != nil {
			t.Fatal(err)
		}
		for _, capID := range []graphview.CapabilityID{graphview.CapResolutionLocal, graphview.CapIncomingEdges} {
			matched := false
			for _, st := range states {
				if st.Producer == string(capID) {
					matched = true
					if st.State != store_sqlite.ProducerStateIncomplete || !strings.Contains(st.Reason, "4") || !strings.Contains(st.Reason, "index.affected_by_reresolve_max") {
						t.Fatalf("%s state = %+v, want incomplete naming cap 4 and operator source", capID, st)
					}
				}
			}
			if !matched {
				t.Fatalf("missing producer state for %s", capID)
			}
		}
	})

	t.Run("pinned_after_primary_advance_authoritative_anchor_cap", func(t *testing.T) {
		tree := closureBudgetDependentTree(560, false)
		tree["go.mod"] = "module example.invalid/anchorcap\n\ngo 1.24\n"
		f := newParityFixture(t, tree, config.Default().Index)
		anchorCommit := builderGit(t, f.primary, "rev-parse", "HEAD")

		p1, p1Root := f.addCheckout(t, "p1")
		for i := range 20 {
			builderWriteFile(t, p1Root, fmt.Sprintf("pb%02d.go", i), fmt.Sprintf("package dedicated\n\nfunc PB%02d() int { return %d }\n", i, i))
		}
		builderWriteFile(t, p1Root, "hub.go", "package dedicated\n\nfunc Hub(x, y int) int { return x + y }\n")
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1-21-changes")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1ID := f.routeOf(t, p1.checkoutID).CommitGenerationID
		p1Head := builderGit(t, p1Root, "rev-parse", "HEAD")

		type childSpec struct {
			name       string
			anchorDiff int
			c          *CheckoutCoordinator
			root       string
		}
		children := []*childSpec{{name: "diff0", anchorDiff: 0}, {name: "diff1", anchorDiff: 1}, {name: "diff16", anchorDiff: 16}}
		for _, ch := range children {
			ch.c, ch.root = f.addCheckout(t, ch.name)
			builderGit(t, ch.root, "reset", "--hard", p1Head)
			builderWriteFile(t, ch.root, ch.name+"_init.go", "package dedicated\n\nfunc "+ch.name+"Init() int { return 1 }\n")
			builderGit(t, ch.root, "add", "-A")
			builderGit(t, ch.root, "commit", "-m", ch.name+"-init")
			if out := ch.c.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
				t.Fatalf("%s initial reconcile: %+v", ch.name, out)
			}
			if row, _ := f.generation(f.routeOf(t, ch.c.checkoutID).CommitGenerationID); row.BaseGenerationID != p1ID {
				t.Fatalf("%s did not borrow p1: %+v", ch.name, row)
			}
		}

		// Every child's next commit is much closer to the replaced base than to
		// this one, so none of them moves here.
		for i := range 90 {
			builderWriteFile(t, f.primary, fmt.Sprintf("adv%02d.go", i), fmt.Sprintf("package dedicated\n\nfunc Adv%02d() int { return %d }\n", i, i))
		}
		builderGit(t, f.primary, "add", "-A")
		builderGit(t, f.primary, "commit", "-m", "advance-90")
		if advanced := f.publishBase(t); advanced == f.anchor {
			t.Fatal("the primary's advance published no new base")
		}

		for _, ch := range children {
			builderGit(t, ch.root, "reset", "--hard", anchorCommit)
			// Files that P1 has too, but not its change to the hub. With 16 of them
			// P1 is close enough to be tried. Undoing its change reaches all 560
			// callers: more than the 512 files that 16 changes from the anchor allow,
			// but fewer than the 106 from the advanced primary would.
			for i := range ch.anchorDiff {
				name := fmt.Sprintf("pb%02d.go", i)
				builderGit(t, ch.root, "checkout", p1Head, "--", name)
			}
			if ch.anchorDiff > 0 {
				builderGit(t, ch.root, "commit", "-m", "part of p1")
			}
			core, logs := observer.New(zapcore.InfoLevel)
			ch.c.logger = zap.New(core)
			declined := 0
			if ch.anchorDiff >= minCommittedParentChanges {
				declined = 1
			}
			t1Tree := builderGit(t, ch.root, "rev-parse", "HEAD^{tree}")
			beforeLeases := f.leases.Held()
			if out := ch.c.reconcile(ctx); out.Err != nil || !out.CommitBuilt || !out.BasePinned {
				t.Fatalf("%s post-advance reconcile: %+v", ch.name, out)
			}
			if got := logs.FilterMessageSnippet("due to truncated closure").Len(); got != declined {
				t.Fatalf("%s declined P1 for its closure %d times, want %d: %+v", ch.name, got, declined, logs.All())
			}
			if got := countGenerationsWithBase(t, f, p1ID, t1Tree); got != 0 {
				t.Fatalf("%s authoritative anchor cap failed to decline P1 pre-write: allocated %d", ch.name, got)
			}
			if got := countAllCommitGenerations(t, f, ch.c.checkoutID, t1Tree); got != 1 {
				t.Fatalf("%s allocated %d commit generations for %s, want 1 single rebuild over the anchor", ch.name, got, t1Tree)
			}
			row, _ := f.generation(f.routeOf(t, ch.c.checkoutID).CommitGenerationID)
			if row.BaseGenerationID != f.anchor || ch.c.PinnedBaseGeneration() != f.anchor {
				t.Fatalf("%s fallback row = %+v pin=%d, want the anchor %d", ch.name, row, ch.c.PinnedBaseGeneration(), f.anchor)
			}
			assertCompleteCommitProducers(t, f.store, row.GenerationID)
			if f.leases.Held() != beforeLeases {
				t.Fatalf("%s leaked leases: before=%d after=%d", ch.name, beforeLeases, f.leases.Held())
			}
		}
	})

	t.Run("legacy_incomplete_stored_and_cached_child_replaced", func(t *testing.T) {
		cfg := config.Default().Index
		f := newParityFixture(t, symmetricTree(3), cfg)
		p1, p1Root := f.addCheckout(t, "p1")
		writeBranch(t, p1Root, 16)
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1ID := f.routeOf(t, p1.checkoutID).CommitGenerationID
		p1Row, _ := f.generation(p1ID)
		p1Head := builderGit(t, p1Root, "rev-parse", "HEAD")

		child, childRoot := f.addCheckout(t, "child")
		builderGit(t, childRoot, "reset", "--hard", p1Head)
		builderWriteFile(t, childRoot, "healthy.go", "package sym\n\nfunc Healthy() int { return 1 }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "healthy")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("healthy reconcile: %+v", out)
		}
		healthyID := f.routeOf(t, child.checkoutID).CommitGenerationID

		// Build a pre-PR truncated generation over P1 for T1 and put it in both catalog and cache.
		builderWriteFile(t, childRoot, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "t1")
		t1Tree := builderGit(t, childRoot, "rev-parse", "HEAD^{tree}")
		p1Base, p1View, ok := child.openCommittedParent(ctx, f.graphID, p1Row)
		if !ok {
			t.Fatal("openCommittedParent(p1) failed")
		}
		truncBuilder := f.newBuilder()
		truncBuilder.Config.AffectedByReresolveMax = 1
		legacyID, _, err := truncBuilder.BuildCommitLayer(ctx, CommitLayerRequest{
			Identity: child.commitIdentity(p1Base, t1Tree), Base: child.ancestryLayerBase(p1View),
			RepoDir: childRoot, RootPath: childRoot, BaseTreeOID: p1Base.treeOID, TargetTreeOID: t1Tree,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		p1View.Close()
		if err != nil {
			t.Fatalf("build legacy truncated child: %v", err)
		}
		t1Key := generationIdentityKey(child.commitIdentity(p1Base, t1Tree))
		child.retainCommit(ctx, t1Key, legacyID)

		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("reconcile replacing legacy incomplete: %+v", out)
		}
		freshID := f.routeOf(t, child.checkoutID).CommitGenerationID
		if freshID == legacyID {
			t.Fatalf("adopted legacy incomplete generation %d instead of rebuilding", legacyID)
		}
		freshRow, _ := f.generation(freshID)
		if freshRow.BaseGenerationID != p1ID {
			t.Fatalf("fresh child base = %d, want p1 %d", freshRow.BaseGenerationID, p1ID)
		}
		assertCompleteCommitProducers(t, f.store, freshID)
		child.mu.Lock()
		var retainedIDs []int64
		for _, entry := range child.retained {
			retainedIDs = append(retainedIDs, entry.generationID)
		}
		child.mu.Unlock()
		if slices.Contains(retainedIDs, legacyID) || !slices.Contains(retainedIDs, healthyID) {
			t.Fatalf("retained = %v, want legacy %d displaced and healthy %d preserved", retainedIDs, legacyID, healthyID)
		}
		// Seed a higher-ID incomplete row over P1 for the same inputs so shared
		// adoption must skip it by completeness rather than picking highest ID.
		other, _ := f.addCheckout(t, "other-incomplete")
		p1Base2, p1View2, ok := other.openCommittedParent(ctx, f.graphID, p1Row)
		if !ok {
			t.Fatal("openCommittedParent(p1) for other failed")
		}
		newerLegacyID, _, err := truncBuilder.BuildCommitLayer(ctx, CommitLayerRequest{
			Identity: other.commitIdentity(p1Base2, t1Tree), Base: other.ancestryLayerBase(p1View2),
			RepoDir: childRoot, RootPath: childRoot, BaseTreeOID: p1Base2.treeOID, TargetTreeOID: t1Tree,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		p1View2.Close()
		if err != nil {
			t.Fatalf("build higher-ID incomplete shared row: %v", err)
		}
		if newerLegacyID <= freshID {
			t.Fatalf("newerLegacyID %d <= freshID %d; test precondition failed", newerLegacyID, freshID)
		}
		// Shared adoption on a sibling must skip higher-ID newerLegacyID and adopt freshID.
		sib, sibRoot := f.addCheckout(t, "sib")
		builderGit(t, sibRoot, "reset", "--hard", builderGit(t, childRoot, "rev-parse", "HEAD"))
		if out := sib.reconcile(ctx); out.Err != nil || !out.CommitReused || out.CommitGenerationID != freshID {
			t.Fatalf("sibling shared adoption = %+v, want reused %d (skipping higher incomplete %d)", out, freshID, newerLegacyID)
		}
	})

	t.Run("producer_state_read_error_counts_as_reuse_miss", func(t *testing.T) {
		f := newParityFixture(t, symmetricTree(3), config.Default().Index)
		p1, p1Root := f.addCheckout(t, "p1")
		writeBranch(t, p1Root, 16)
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1ID := f.routeOf(t, p1.checkoutID).CommitGenerationID
		p1Head := builderGit(t, p1Root, "rev-parse", "HEAD")

		child, childRoot := f.addCheckout(t, "child")
		builderGit(t, childRoot, "reset", "--hard", p1Head)
		builderWriteFile(t, childRoot, "c1.go", "package sym\n\nfunc C1() int { return 1 }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "t1")
		t1Head := builderGit(t, childRoot, "rev-parse", "HEAD")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("t1 reconcile: %+v", out)
		}
		cachedID := f.routeOf(t, child.checkoutID).CommitGenerationID
		if row, _ := f.generation(cachedID); row.BaseGenerationID != p1ID {
			t.Fatalf("t1 did not borrow p1: %+v", row)
		}
		// Move to T2 so T1 stays in both child's cache and catalog while child stays pinned to P1.
		builderWriteFile(t, childRoot, "c2.go", "package sym\n\nfunc C2() int { return 2 }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "t2")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("t2 reconcile: %+v", out)
		}

		// Switch back to T1 and inject a transient ProducerStates error on cachedID.
		builderGit(t, childRoot, "reset", "--hard", t1Head)
		core, logs := observer.New(zapcore.DebugLevel)
		child.logger = zap.New(core)
		child.committedLayerProducers = func(id int64) ([]store_sqlite.ProducerCompleteness, error) {
			if id == cachedID {
				return nil, errors.New("simulated SQLITE_BUSY")
			}
			return f.store.AtGeneration(id).ProducerStates()
		}
		out := child.reconcile(ctx)
		if out.Err != nil || !out.CommitBuilt || out.CommitReused {
			t.Fatalf("reconcile with ProducerStates error = %+v, want clean rebuild without error", out)
		}
		if child.failedCycles.Load() != 0 {
			t.Fatalf("failedCycles = %d, want 0", child.failedCycles.Load())
		}
		if logs.FilterMessage("checkout coordinator: committed layer completeness check failed").Len() == 0 {
			t.Fatalf("expected debug completeness failure log, got %v", logs.All())
		}
		rebuiltID := f.routeOf(t, child.checkoutID).CommitGenerationID
		if rebuiltID == cachedID {
			t.Fatalf("reused errored generation %d instead of rebuilding", cachedID)
		}
		if row, _ := f.generation(rebuiltID); row.BaseGenerationID != p1ID {
			t.Fatalf("rebuilt base = %d, want p1 %d", row.BaseGenerationID, p1ID)
		}
		assertCompleteCommitProducers(t, f.store, rebuiltID)
	})

	t.Run("head_move_during_declined_planning_reschedules_before_reused_primary", func(t *testing.T) {
		cfg := config.Default().Index
		cfg.AffectedByReresolveMax = 10
		f := newParityFixture(t, symmetricTree(6), cfg)
		anchor := f.anchor
		p1, p1Root := f.addCheckout(t, "p1")
		writeBranch(t, p1Root, 16)
		builderWriteFile(t, p1Root, "hub1.go", "package sym\n\nfunc Hub1(x, y int) int { return x + y }\n")
		builderGit(t, p1Root, "add", "-A")
		builderGit(t, p1Root, "commit", "-m", "p1")
		if out := p1.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("p1 reconcile: %+v", out)
		}
		p1Head := builderGit(t, p1Root, "rev-parse", "HEAD")

		// Establish an already-pinned child over P1.
		child, childRoot := f.addCheckout(t, "child")
		builderGit(t, childRoot, "reset", "--hard", p1Head)
		builderWriteFile(t, childRoot, "t0.go", "package sym\n\nfunc T0() int { return 1 }\n")
		builderGit(t, childRoot, "add", "-A")
		builderGit(t, childRoot, "commit", "-m", "t0")
		if out := child.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
			t.Fatalf("child t0 reconcile: %+v", out)
		}
		t0CommitGen := f.routeOf(t, child.checkoutID).CommitGenerationID

		// A sibling publishes an exact primary generation for T1 while the child
		// plans: one published before is found without any planning.
		sib, sibRoot := f.addCheckout(t, "sib")
		writeBranch(t, sibRoot, 16)
		builderWriteFile(t, sibRoot, "hub2.go", "package sym\n\nfunc Hub2(x, y int) int { return x + y }\n")
		builderGit(t, sibRoot, "add", "-A")
		builderGit(t, sibRoot, "commit", "-m", "t1")
		t1Commit := builderGit(t, sibRoot, "rev-parse", "HEAD")
		builderWriteFile(t, sibRoot, "t2.go", "package sym\n\nfunc T2() int { return 2 }\n")
		builderGit(t, sibRoot, "add", "-A")
		builderGit(t, sibRoot, "commit", "-m", "t2")
		t2Commit := builderGit(t, sibRoot, "rev-parse", "HEAD")
		builderGit(t, sibRoot, "reset", "--hard", t1Commit)
		sib.RequestBaseRelease(anchor, "build exact direct T1")

		builderGit(t, childRoot, "reset", "--hard", t1Commit)
		core, _ := observer.New(zapcore.DebugLevel)
		var once sync.Once
		child.builder.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
			if entry.Message == "indexer: sparse generation closure truncated (declined before write)" {
				once.Do(func() {
					if out := sib.reconcile(ctx); out.Err != nil || !out.CommitBuilt {
						t.Errorf("sib t1 reconcile: %+v", out)
					}
					builderGit(t, childRoot, "reset", "--hard", t2Commit)
				})
			}
			return nil
		}))
		beforeLeases := f.leases.Held()
		out := child.reconcile(ctx)
		if out.Err != nil || !out.Rescheduled || out.rescheduledBy != stallReasonHeadMoved {
			t.Fatalf("declined planning HEAD move = %+v, want Rescheduled(%s)", out, stallReasonHeadMoved)
		}
		if got := f.routeOf(t, child.checkoutID).CommitGenerationID; got != t0CommitGen {
			t.Fatalf("route flipped to stale %d, want preserved %d", got, t0CommitGen)
		}
		if f.leases.Held() != beforeLeases {
			t.Fatalf("leaked leases on HEAD move reschedule: before=%d after=%d", beforeLeases, f.leases.Held())
		}
		if out2 := child.reconcile(ctx); out2.Err != nil || !out2.CommitBuilt {
			t.Fatalf("recovery reconcile to T2: %+v", out2)
		}
	})
}

// BenchmarkCommittedParentParity uses only origin/main-compatible coordinator
// and reader APIs so the same benchmark runs identically on baseline and candidate.
func BenchmarkCommittedParentParity(b *testing.B) {
	ctx := context.Background()
	makeTree := func(callers int) map[string]string {
		tree := map[string]string{
			"go.mod":  "module example.invalid/benchparity\n\ngo 1.24\n",
			"hub1.go": "package benchp\n\nfunc Hub1(x int) int { return x }\n",
			"hub2.go": "package benchp\n\nfunc Hub2(x int) int { return x }\n",
		}
		for i := range callers {
			tree[fmt.Sprintf("c1_%03d.go", i)] = fmt.Sprintf("package benchp\n\nfunc C1_%03d() int { return Hub1(%d) }\n", i, i)
			tree[fmt.Sprintf("c2_%03d.go", i)] = fmt.Sprintf("package benchp\n\nfunc C2_%03d() int { return Hub2(%d) }\n", i, i)
		}
		return tree
	}

	b.Run("ExactHitUnchanged", func(b *testing.B) {
		f := newParityFixture(b, makeTree(8), config.Default().Index)
		p, pRoot := f.addCheckout(b, "p")
		for i := range 20 {
			parityWriteFile(b, pRoot, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package benchp\n\nfunc B%02d() int { return Hub1(%d) }\n", i, i))
		}
		builderGit(b, pRoot, "add", "-A")
		builderGit(b, pRoot, "commit", "-m", "p")
		if out := p.reconcile(ctx); out.Err != nil {
			b.Fatal(out.Err)
		}
		c, cRoot := f.addCheckout(b, "c")
		builderGit(b, cRoot, "reset", "--hard", builderGit(b, pRoot, "rev-parse", "HEAD"))
		parityWriteFile(b, cRoot, "child.go", "package benchp\n\nfunc Child() int { return B00() }\n")
		builderGit(b, cRoot, "add", "-A")
		builderGit(b, cRoot, "commit", "-m", "c")
		if out := c.reconcile(ctx); out.Err != nil {
			b.Fatal(out.Err)
		}
		for b.Loop() {
			if out := c.reconcile(ctx); out.Err != nil || out.CommitBuilt {
				b.Fatalf("unchanged reconcile: %+v", out)
			}
		}
	})

	b.Run("ChooseParent8Candidates", func(b *testing.B) {
		f := newParityFixture(b, makeTree(4), config.Default().Index)
		anchor := f.anchor
		var bestRoot string
		for k := range 8 {
			p, pRoot := f.addCheckout(b, fmt.Sprintf("p%d", k))
			for i := range 16 + k {
				parityWriteFile(b, pRoot, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package benchp\n\nfunc B%02d() int { return %d }\n", i, i))
			}
			builderGit(b, pRoot, "add", "-A")
			builderGit(b, pRoot, "commit", "-m", fmt.Sprintf("p%d", k))
			p.RequestBaseRelease(anchor, "direct candidate")
			if out := p.reconcile(ctx); out.Err != nil {
				b.Fatal(out.Err)
			}
			bestRoot = pRoot
		}
		c, cRoot := f.addCheckout(b, "probe")
		builderGit(b, cRoot, "reset", "--hard", builderGit(b, bestRoot, "rev-parse", "HEAD"))
		parityWriteFile(b, cRoot, "probe.go", "package benchp\n\nfunc Probe() int { return B00() }\n")
		builderGit(b, cRoot, "add", "-A")
		builderGit(b, cRoot, "commit", "-m", "probe")
		base, err := c.primaryBase(ctx)
		if err != nil {
			b.Fatal(err)
		}
		target := builderGit(b, cRoot, "rev-parse", "HEAD^{tree}")
		for b.Loop() {
			_, release, ok := c.chooseCommittedParent(ctx, base, target)
			if !ok {
				b.Fatal("expected committed parent selection")
			}
			release()
		}
	})

	b.Run("AdmissionAndComposedQuery", func(b *testing.B) {
		f := newParityFixture(b, makeTree(8), config.Default().Index)
		p, pRoot := f.addCheckout(b, "p")
		for i := range 20 {
			parityWriteFile(b, pRoot, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package benchp\n\nfunc B%02d() int { return Hub1(%d) }\n", i, i))
		}
		parityWriteFile(b, pRoot, "parent_token.go", "package benchp\n\nconst BenchToken = \"BENCH_PARENT_WITNESS\"\n")
		builderGit(b, pRoot, "add", "-A")
		builderGit(b, pRoot, "commit", "-m", "p")
		if out := p.reconcile(ctx); out.Err != nil {
			b.Fatal(out.Err)
		}
		pHead := builderGit(b, pRoot, "rev-parse", "HEAD")
		mat := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
		for i := 0; b.Loop(); i++ {
			b.StopTimer()
			c, cRoot := f.addCheckout(b, fmt.Sprintf("c%d", i))
			builderGit(b, cRoot, "reset", "--hard", pHead)
			parityWriteFile(b, cRoot, fmt.Sprintf("child_%d.go", i), fmt.Sprintf("package benchp\n\nfunc Child%d() int { return Hub2(%d) }\n", i, i))
			builderGit(b, cRoot, "add", "-A")
			builderGit(b, cRoot, "commit", "-m", "c")
			b.StartTimer()
			if out := c.reconcile(ctx); out.Err != nil {
				b.Fatal(out.Err)
			}
			view, err := mat.MaterializeCheckout(ctx, c.checkoutID)
			if err != nil {
				b.Fatal(err)
			}
			_ = view.Reader.GetFileNodes(builderRepoPrefix + "/hub2.go")
			searcher, err := c.textSearcher(ctx)
			if err != nil {
				view.Close()
				b.Fatal(err)
			}
			_ = searcher.Grep("BENCH_PARENT_WITNESS", 0)
			view.Close()
		}
	})

	b.Run("DeclinedPlanningFallback", func(b *testing.B) {
		cfg := config.Default().Index
		cfg.AffectedByReresolveMax = 10
		f := newParityFixture(b, makeTree(6), cfg)
		p, pRoot := f.addCheckout(b, "p")
		for i := range 16 {
			parityWriteFile(b, pRoot, fmt.Sprintf("b%02d.go", i), fmt.Sprintf("package benchp\n\nfunc B%02d() int { return %d }\n", i, i))
		}
		parityWriteFile(b, pRoot, "hub1.go", "package benchp\n\nfunc Hub1(x, y int) int { return x + y }\n")
		builderGit(b, pRoot, "add", "-A")
		builderGit(b, pRoot, "commit", "-m", "p")
		if out := p.reconcile(ctx); out.Err != nil {
			b.Fatal(out.Err)
		}
		for i := 0; b.Loop(); i++ {
			b.StopTimer()
			c, cRoot := f.addCheckout(b, fmt.Sprintf("d%d", i))
			for j := range 16 {
				parityWriteFile(b, cRoot, fmt.Sprintf("b%02d.go", j), fmt.Sprintf("package benchp\n\nfunc B%02d() int { return %d }\n", j, j))
			}
			parityWriteFile(b, cRoot, "hub2.go", fmt.Sprintf("package benchp\n\nfunc Hub2(x, y int) int { return x + y + %d }\n", i))
			builderGit(b, cRoot, "add", "-A")
			builderGit(b, cRoot, "commit", "-m", "d")
			b.StartTimer()
			if out := c.reconcile(ctx); out.Err != nil {
				b.Fatal(out.Err)
			}
		}
	})
}
