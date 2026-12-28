//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// commitMain commits what the test has written into the primary and publishes
// the base for it.
func commitMain(t *testing.T, f *committedBaseFixture, message string) int64 {
	t.Helper()
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", message)
	return f.publishBase(t)
}

// moveMainOn gives main 40 more files, so that a small branch that has merged
// them is much closer to the base this publishes than to the one before.
func moveMainOn(t *testing.T, f *committedBaseFixture) int64 {
	t.Helper()
	for i := range 40 {
		builderWriteFile(t, f.primary, fmt.Sprintf("Main%03d.go", i),
			fmt.Sprintf("package fixture\n\nfunc Main%03d() {\n\tHelper()\n}\n", i))
	}
	return commitMain(t, f, "main moves")
}

func (b *nextCommitCheckout) mergeMain(t *testing.T) string {
	t.Helper()
	builderGit(t, b.root, "merge", "-q", "--no-edit", builderGit(t, b.f.primary, "rev-parse", "HEAD"))
	return builderGit(t, b.root, "rev-parse", "HEAD")
}

// withView runs read on what a reader of the checkout is served.
func (b *nextCommitCheckout) withView(t *testing.T, read func(view *graphview.RepoView)) {
	t.Helper()
	view, err := (&graphview.Materializer{Store: b.f.store, Catalog: b.f.catalog, Leases: b.f.leases}).
		MaterializeCheckout(t.Context(), b.c.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	read(view)
}

// A base that missed callers when it was built hands the gap on to every layer
// over it. A branch that merges main then stays on the base that has them, even
// when the new one is closer.
func TestABranchKeepsItsBaseWhileTheNewOneMissesCallers(t *testing.T) {
	const callers = 12 // of Hub, and a build looks at 8 of them at most
	for _, tc := range []struct {
		name string
		// later puts a complete base over the incomplete one.
		later bool
		// parent starts the checkout on a committed layer over the old base.
		parent bool
		// sibling lets another checkout build the merged commit first, over
		// the new base.
		sibling bool
	}{
		{name: "the new base is incomplete"},
		{name: "a base beneath the new one is incomplete", later: true},
		{name: "from a committed parent", parent: true},
		{name: "another checkout has the merged commit", sibling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnpublishedCommittedBaseFixture(t)
			cfg := config.Default().Index
			cfg.AffectedByReresolveMax = 8
			f.newBuilder = func(store *store_sqlite.Store) *SparseGenerationBuilder {
				b := builderNewBuilder(store)
				b.Config = cfg
				return b
			}
			builderWriteFile(t, f.primary, "hub.go", "package fixture\n\nfunc Hub() {\n}\n")
			for i := range callers {
				builderWriteFile(t, f.primary, fmt.Sprintf("Caller%03d.go", i),
					fmt.Sprintf("package fixture\n\nfunc Caller%03d() {\n\tHub()\n}\n", i))
			}
			replaced := commitMain(t, f, "a function with 12 callers")

			// Seven callers belong to the branch, so its own build over the old
			// base has only the other five to look at.
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Caller", 0, 7, "Hub()\n\tHelper()")
			if tc.parent {
				b.write(t, "Branch", 0, 20, "Helper()")
			}
			b.commit(t, "a branch")
			first := b.build(t)
			if tc.parent {
				b.write(t, "Next", 0, 1, "Branch000()")
				b.commit(t, "the next commit")
				if row := b.build(t); row.BaseGenerationID != first.GenerationID {
					t.Fatalf("built over %d, want the first commit's layer %d", row.BaseGenerationID, first.GenerationID)
				}
			}

			builderGit(t, f.primary, "mv", "hub.go", "moved.go")
			if tc.parent {
				for i := range 40 { // enough for the branch to outgrow its parent
					builderWriteFile(t, f.primary, fmt.Sprintf("Main%03d.go", i),
						fmt.Sprintf("package fixture\n\nfunc Main%03d() {\n\tHelper()\n}\n", i))
				}
			}
			incomplete := commitMain(t, f, "move the function")
			current := incomplete
			if tc.later {
				builderWriteFile(t, f.primary, "README.md", "# fixture\n")
				current = commitMain(t, f, "documentation")
				if row, _ := f.generation(current); row.BaseGenerationID != incomplete || truncatedClosureProducers(f.store.AtGeneration(current)) {
					t.Fatalf("the documentation did not make a complete base over %d: %+v", incomplete, row)
				}
			}
			if !truncatedClosureProducers(f.store.AtGeneration(incomplete)) || truncatedClosureProducers(f.store.AtGeneration(replaced)) {
				t.Fatalf("want an incomplete base %d over a complete one %d", incomplete, replaced)
			}

			merged := b.mergeMain(t)
			if tc.sibling {
				sibling := newNextCommitCheckout(t, f, "sibling")
				sibling.moveTo(t, merged)
				if row := sibling.build(t); row.BaseGenerationID != current {
					t.Fatalf("the sibling built over %d, want the current base %d", row.BaseGenerationID, current)
				}
			}
			_, row := b.settle(t)
			var found []string
			b.withView(t, func(view *graphview.RepoView) {
				for _, edge := range view.Reader.GetInEdges(builderRepoPrefix + "/moved.go::Hub") {
					if edge.Kind == graph.EdgeCalls {
						found = append(found, edge.From)
					}
				}
			})
			if len(found) != callers {
				t.Errorf("the merged branch has %d callers of the moved function, want %d: %v", len(found), callers, found)
			}
			if got := b.c.PinnedBaseGeneration(); got != replaced {
				t.Fatalf("layer %d stands on %d with pin %d, want the complete base %d, not %d",
					row.GenerationID, row.BaseGenerationID, got, replaced, current)
			}
			// Every file records a hash of the configuration it was indexed under,
			// so the index to compare with needs the same limit.
			flat := builderOpenStore(t, "oracle")
			idx := New(flat, builderRegistry(), cfg, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			if _, err := idx.Index(b.root); err != nil {
				t.Fatal(err)
			}
			b.withView(t, func(view *graphview.RepoView) {
				builderAssertReadersAgree(t, view.Reader, flat.AtGeneration(0))
			})
			if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
				t.Fatalf("the checkout did not settle: %+v", out)
			}
		})
	}
}

// The newest base says it is type-checked because it changed no Go file. What
// its branch reads is still the untyped base beneath.
func TestABranchKeepsItsTypedBaseWhileTheNewOneHasAGap(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	for _, sibling := range []bool{false, true} {
		t.Run(fmt.Sprintf("merged commit already built over the new base=%t", sibling), func(t *testing.T) {
			f := newUnpublishedCommittedBaseFixture(t)
			manager := goTypesManager(t)
			typed := func(store *store_sqlite.Store) *SparseGenerationBuilder {
				b := builderNewBuilder(store)
				b.Semantic = manager
				return b
			}
			f.newBuilder = typed
			builderWriteFile(t, f.primary, "go.mod", "module example.invalid/replacedbase\n\ngo 1.24\n")
			replaced := commitMain(t, f, "module base")
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 3, "Helper()")
			b.commit(t, "a branch")
			b.build(t)

			f.newBuilder = nil // main's next commit is refused the compiler
			builderWriteFile(t, f.primary, "typed.go",
				"package fixture\n\nimport \"fmt\"\n\nfunc Typed() error {\n\treturn fmt.Errorf(\"typed\")\n}\n")
			untyped := commitMain(t, f, "a call only the compiler binds")
			f.newBuilder = typed
			builderWriteFile(t, f.primary, "README.md", "# fixture\n")
			current := commitMain(t, f, "documentation")
			for id, want := range map[int64]bool{replaced: true, untyped: false, current: true} {
				states, err := f.store.AtGeneration(id).ProducerStates()
				got := slices.ContainsFunc(states, func(state store_sqlite.ProducerCompleteness) bool {
					return state.Producer == string(graphview.CapSemantic) && state.State == store_sqlite.ProducerStateComplete
				})
				if err != nil || got != want {
					t.Fatalf("base %d is type-checked: %t, want %t (err %v)", id, !want, want, err)
				}
			}
			if row, _ := f.generation(current); row.BaseGenerationID != untyped {
				t.Fatalf("the current base stands on %d, want the untyped base %d", row.BaseGenerationID, untyped)
			}

			merged := b.mergeMain(t)
			if sibling {
				other := newNextCommitCheckout(t, f, "sibling")
				other.moveTo(t, merged)
				if row := other.build(t); row.BaseGenerationID != current {
					t.Fatalf("the sibling built over %d, want the current base %d", row.BaseGenerationID, current)
				}
			}
			_, row := b.settle(t)
			b.withView(t, func(view *graphview.RepoView) {
				var calls []string
				for _, edge := range view.Reader.GetOutEdges(builderRepoPrefix + "/typed.go::Typed") {
					if edge.Kind == graph.EdgeCalls {
						calls = append(calls, edge.To)
					}
				}
				if got := strings.Join(calls, " "); got != "ext::go:fmt::Errorf" {
					t.Errorf("Typed calls %q, want the compiler's ext::go:fmt::Errorf", got)
				}
			})
			if got := b.c.PinnedBaseGeneration(); got != replaced {
				t.Fatalf("layer %d stands on %d with pin %d, want the typed base %d, not %d",
					row.GenerationID, row.BaseGenerationID, got, replaced, current)
			}
		})
	}
}

// Main's mark for a missing extended config keeps a branch on the old base only
// if the branch has removed the cause: otherwise it is marked over any base.
func TestAConfigMarkOnTheNewBaseCountsOnceItsCauseIsGone(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("the branch deletes the scripts=%t", gone), func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 3, "Helper()")
			b.commit(t, "a branch")
			want := b.build(t).BaseGenerationID

			builderWriteFile(t, f.primary, ".gitignore", "generated.json\n")
			builderWriteFile(t, f.primary, "tsconfig.json", `{"extends":"./generated.json"}`+"\n")
			builderWriteFile(t, f.primary, "app.ts", "import { greet } from '$lib/util';\nexport function run() { greet(); }\n")
			current := moveMainOn(t, f)
			b.mergeMain(t)
			if gone {
				builderGit(t, b.root, "rm", "-q", "tsconfig.json", "app.ts")
				b.commit(t, "without scripts")
			} else {
				want = current
			}
			if row := b.build(t); row.BaseGenerationID != want {
				t.Fatalf("built over %d, want %d (the current base is %d)", row.BaseGenerationID, want, current)
			}
			if got := viewIsMarkedForItsConfig(t, b); got == gone {
				t.Fatalf("the view is marked: %t, want %t", got, !gone)
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
		})
	}
}

// A checkout does not leave its base over a question the store cannot answer,
// neither from a layer on that base nor from one over a committed parent.
func TestUnknownCompletenessKeepsTheReplacedBase(t *testing.T) {
	for _, parent := range []bool{false, true} {
		t.Run(fmt.Sprintf("over a committed parent=%t", parent), func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			b := newNextCommitCheckout(t, f, "alpha")
			b.write(t, "Branch", 0, 20, "Helper()")
			b.commit(t, "a branch")
			replaced := b.build(t).BaseGenerationID
			if parent {
				b.write(t, "Next", 0, 1, "Branch000()")
				b.commit(t, "the next commit")
				b.build(t)
			}
			current := moveMainOn(t, f)
			b.mergeMain(t)

			primary, err := b.c.primaryBase(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			route := f.routeOf(t, b.c.checkoutID)
			routed, _ := b.c.pinRoutedBase(t.Context(), primary, route)
			if routed.retirementAnchor() != replaced || (routed.pinAnchor > 0) != parent {
				t.Fatalf("the checkout stands on %+v, want the replaced base %d", routed, replaced)
			}
			target := builderGit(t, b.root, "rev-parse", "HEAD^{tree}")
			// chosen is the dedicated base beneath the choice.
			chosen := func() int64 {
				choice := b.c.chooseCommitBase(t.Context(), primary, routed, route, target)
				defer choice.close()
				return choice.base.retirementAnchor()
			}
			if got := chosen(); got != current {
				t.Fatalf("the choice stands on %d, want the current base %d", got, current)
			}
			for _, base := range []struct {
				name string
				id   int64
			}{{"replaced", replaced}, {"current", current}} {
				for _, capability := range []graphview.CapabilityID{graphview.CapResolutionLocal, graphview.CapIncomingEdges, graphview.CapSemantic} {
					t.Run(fmt.Sprintf("%s base without %s", base.name, capability), func(t *testing.T) {
						renameProducer(t, f, base.id, string(capability), "test.withheld")
						defer renameProducer(t, f, base.id, "test.withheld", string(capability))
						if got := chosen(); got != replaced {
							t.Fatalf("the choice stands on %d, want the base the checkout has, %d", got, replaced)
						}
					})
				}
				t.Run(base.name+" base unreadable", func(t *testing.T) {
					b.c.committedLayerProducers = func(id int64) ([]store_sqlite.ProducerCompleteness, error) {
						if id == base.id {
							return nil, errors.New("simulated SQLITE_BUSY")
						}
						return f.store.AtGeneration(id).ProducerStates()
					}
					defer func() { b.c.committedLayerProducers = nil }()
					if got := chosen(); got != replaced {
						t.Fatalf("the choice stands on %d, want the base the checkout has, %d", got, replaced)
					}
				})
			}
			if got := chosen(); got != current {
				t.Fatalf("with everything readable again the choice stands on %d, want %d", got, current)
			}
			if parent { // nor does a parent whose tree Git has pruned keep it on the old base
				routed.treeOID = strings.Repeat("1", 40)
				if got := chosen(); got != current {
					t.Fatalf("over a pruned parent the choice stands on %d, want %d", got, current)
				}
			}
		})
	}
}

// renameProducer hides what one generation says about a capability, or shows it
// again.
func renameProducer(t *testing.T, f *committedBaseFixture, id int64, from, to string) {
	t.Helper()
	db, err := sql.Open("sqlite", f.storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	result, err := db.Exec(`UPDATE generation_producer_completeness SET producer = ? WHERE view_gen = ? AND producer = ?`, to, id, from)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("renamed %d rows of generation %d, want 1 (err %v)", n, id, err)
	}
}

// A commit from before a merge keeps its layer over the base the branch has
// left. Going back to it, and forward again, builds nothing.
func TestReturningToACommitFromBeforeTheMergeBuildsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// restart loses the coordinator's memory of its layers before each move.
		restart bool
		// crowded pushes the layers out of the bounded scan of the family.
		crowded bool
	}{
		{name: "same process"},
		{name: "after a restart", restart: true},
		{name: "in a busy family", restart: true, crowded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, commits, layers := mergedMainCheckout(t)
			f, replaced := b.f, layers[0].BaseGenerationID
			if tc.crowded {
				crowdCommitLayers(t, f)
			}
			// The first two commits are from before the merge, one over the old
			// base and one over the first commit's layer.
			for _, target := range []int{1, 2, 0, 3, 1} {
				b.moveTo(t, commits[target])
				if tc.restart {
					b.reopen(t)
				}
				out, row := b.settle(t)
				if out.CommitBuilt || row.GenerationID != layers[target].GenerationID {
					t.Errorf("commit %d is served by %d over %d (built %t), want its layer %d", target+1,
						row.GenerationID, row.BaseGenerationID, out.CommitBuilt, layers[target].GenerationID)
				}
				// A layer directly on the current base needs no pin.
				want := []int64{replaced, replaced, 0, layers[2].BaseGenerationID}[target]
				if got := b.c.PinnedBaseGeneration(); got != want {
					t.Errorf("commit %d reports pin %d, want %d", target+1, got, want)
				}
			}
			if t.Failed() {
				return
			}
			assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
			if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
				t.Fatalf("the checkout did not settle: %+v", out)
			}
		})
	}
}

// A base that a sweep wants back is not taken up again for an old layer on it.
func TestReturningToAnOldCommitLeavesAReleasedBaseAlone(t *testing.T) {
	b, commits, layers := mergedMainCheckout(t)
	b.c.RequestBaseRelease(layers[0].BaseGenerationID, "the sweep wants the base back")
	b.moveTo(t, commits[0])
	if row := b.build(t); row.BaseGenerationID != layers[2].BaseGenerationID || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("built over %d with pin %d, want the current base %d",
			row.BaseGenerationID, b.c.PinnedBaseGeneration(), layers[2].BaseGenerationID)
	}
	assertViewIsItsOwnTree(t, b.f, b.c.checkoutID, b.root)
}

// A layer that another checkout still has over a replaced base is no reason to
// take that base up: only the checkout's own layers show that it was there.
func TestACheckoutLeavesABaseItWasNeverOnAlone(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 3, "Helper()")
	branch := b.commit(t, "a branch")
	b.build(t)
	current := moveMainOn(t, f)

	late := newNextCommitCheckout(t, f, "late")
	late.moveTo(t, branch)
	if row := late.build(t); row.BaseGenerationID != current || late.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("built over %d with pin %d, want the current base %d",
			row.BaseGenerationID, late.c.PinnedBaseGeneration(), current)
	}
	assertViewIsItsOwnTree(t, f, late.c.checkoutID, late.root)
}

// Another checkout's whole layer of the commit serves a checkout on a replaced
// base too, even if that base is closer to the commit than the current one.
func TestAWholeLayerOverTheNewBaseServesACheckoutOnTheOldOne(t *testing.T) {
	f := newCommittedBaseFixture(t)
	b := newNextCommitCheckout(t, f, "alpha")
	b.write(t, "Branch", 0, 3, "Helper()")
	b.commit(t, "a branch")
	replaced := b.build(t).BaseGenerationID
	current := moveMainOn(t, f)

	b.write(t, "Next", 0, 1, "Branch000()")
	next := b.commit(t, "the next commit")
	sibling := newNextCommitCheckout(t, f, "sibling")
	sibling.moveTo(t, next)
	built := sibling.build(t)
	if built.BaseGenerationID != current || current == replaced {
		t.Fatalf("the sibling built over %d, want the current base %d", built.BaseGenerationID, current)
	}
	out, row := b.settle(t)
	if out.CommitBuilt || row.GenerationID != built.GenerationID || b.c.PinnedBaseGeneration() != 0 {
		t.Fatalf("the commit is served by %d (built %t) with pin %d, want the sibling's layer %d",
			row.GenerationID, out.CommitBuilt, b.c.PinnedBaseGeneration(), built.GenerationID)
	}
	assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
}

// A commit that changes the Go modules is not built over a commit layer, however
// close one is. Of the two dedicated bases it then takes the closer one, also when
// the checkout stood on a committed parent over the replaced base.
func TestAGoModuleChangeIsBuiltOverTheCloserBase(t *testing.T) {
	for _, merge := range []bool{false, true} {
		for _, parent := range []bool{false, true} {
			t.Run(fmt.Sprintf("main brings the change=%t, over a committed parent=%t", merge, parent), func(t *testing.T) {
				f := newCommittedBaseFixture(t)
				b := newNextCommitCheckout(t, f, "alpha")
				b.write(t, "Branch", 0, 90, "Helper()")
				b.commit(t, "a branch")
				first := b.build(t)
				want := first.BaseGenerationID
				if parent {
					b.write(t, "Next", 0, 1, "Branch000()")
					b.commit(t, "the next commit")
					if row := b.build(t); row.BaseGenerationID != first.GenerationID {
						t.Fatalf("built over %d, want the first commit's layer %d", row.BaseGenerationID, first.GenerationID)
					}
				}
				const module = "module example.invalid/changed\n\ngo 1.24\n"
				if merge {
					builderWriteFile(t, f.primary, "go.mod", module)
				}
				current := moveMainOn(t, f)
				if merge {
					b.mergeMain(t)
					want = current
				} else {
					builderWriteFile(t, b.root, "go.mod", module)
					b.commit(t, "other modules")
				}
				if row := b.build(t); row.BaseGenerationID != want {
					t.Errorf("built over %d, want %d (replaced base %d, current base %d, first layer %d)",
						row.BaseGenerationID, want, first.BaseGenerationID, current, first.GenerationID)
				}
				assertViewIsItsOwnTree(t, f, b.c.checkoutID, b.root)
				if out, _ := b.settle(t); out.CommitBuilt || out.DirtyBuilt || out.Recomposed {
					t.Fatalf("the checkout did not settle: %+v", out)
				}
			})
		}
	}
}

// mergedMainCheckout builds four commits of one branch: two over the family's
// first base, the merge of a main that has moved on, and one after it. The
// merge moves the checkout to the new base.
func mergedMainCheckout(t *testing.T) (b *nextCommitCheckout, commits []string, layers []store_sqlite.ViewGeneration) {
	t.Helper()
	f := newCommittedBaseFixture(t)
	b = newNextCommitCheckout(t, f, "alpha")
	add := func(commit string) {
		commits, layers = append(commits, commit), append(layers, b.build(t))
	}
	b.write(t, "Branch", 0, 20, "Helper()")
	add(b.commit(t, "a branch"))
	b.write(t, "Next", 0, 1, "Branch000()")
	add(b.commit(t, "the next commit"))
	current := moveMainOn(t, f)
	add(b.mergeMain(t))
	b.write(t, "After", 0, 1, "Next000()")
	add(b.commit(t, "after the merge"))
	for i, want := range []int64{layers[0].BaseGenerationID, layers[0].GenerationID, current, layers[2].GenerationID} {
		if layers[i].BaseGenerationID != want || want == current && layers[0].BaseGenerationID == current {
			t.Fatalf("commit %d was built over %d, want %d", i+1, layers[i].BaseGenerationID, want)
		}
	}
	return b, commits, layers
}

// crowdCommitLayers gives another checkout so many newer layers that none of
// the family's real ones is left in the bounded scan.
func crowdCommitLayers(t *testing.T, f *committedBaseFixture) {
	t.Helper()
	busy, _ := f.pinDependent(t, "busy")
	for i := range maxSharedCommitLayerCandidates + 1 {
		id, err := f.catalog.CreateViewGeneration(t.Context(), store_sqlite.ViewGeneration{
			OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID,
			LayerID: fmt.Sprintf("noise-%d", i), CheckoutID: busy.checkoutID,
			GenerationKind: CommitLayerGenerationKind, TreeOID: fmt.Sprintf("%040x", i+1),
			ConfigHash: "unrelated", State: store_sqlite.ViewGenerationBuilding, CreatedAt: int64(i + 1),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.catalog.PublishViewGeneration(t.Context(), id, int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
}
