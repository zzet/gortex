//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// foldReading is what a fold must not change: what the served view reads of
// each capability, and what the checkout owes a follow-up.
type foldReading struct {
	view graphview.Completeness
	owed map[graphview.CapabilityID][]string
}

func readFold(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) foldReading {
	t.Helper()
	view := chainMaterialize(t, f)
	defer view.Close()
	debt, _, err := c.PendingDerived(t.Context())
	require.NoError(t, err)
	out := foldReading{view: view.Completeness, owed: map[graphview.CapabilityID][]string{}}
	for producer, d := range debt {
		out.owed[producer] = d.Paths
	}
	return out
}

// foldAtAnyDepth lets the compactor fold any chain above one layer, by its
// stepped copy or by the one-shot copy.
func foldAtAnyDepth(t *testing.T, stepped bool) {
	t.Helper()
	wasStepped, wasPaths := steppedChainFoldEnabled, dirtyChainFoldPaths
	steppedChainFoldEnabled, dirtyChainFoldPaths = stepped, 0
	t.Cleanup(func() { steppedChainFoldEnabled, dirtyChainFoldPaths = wasStepped, wasPaths })
}

// foldRoutedChain has the compactor fold the whole routed chain into one layer.
func foldRoutedChain(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) {
	t.Helper()
	ctx, route := t.Context(), f.route()
	depth := len(c.dirtyChainMembers(ctx, route.DirtyGenerationID))
	require.Greater(t, depth, 1)
	report := c.compactDirtyChain(ctx, CheckoutCycle{
		DirtyGenerationID: route.DirtyGenerationID, CommitGenerationID: route.CommitGenerationID, DirtyChainDepth: depth,
	})
	require.Equal(t, dirtyChainCompactionFlipped, report.Outcome, "%+v", report)
	require.Len(t, c.dirtyChainMembers(ctx, f.route().DirtyGenerationID), 1)
}

// Hand-made chains, folded by both copies: what the view reads of
// graph.semantic is the same before and after, and so is the debt, except that
// one row stands for all files of the fold: a debt for one of them is a debt
// for all of them.
func TestChainFoldKeepsSemanticCompletenessAndDebt(t *testing.T) {
	const a, b = "repo/prod/a.go", "repo/prod/b.go"
	type layer struct {
		replaces, deletes []string
		state             store_sqlite.ProducerState
		reason            string
	}
	deferred := func(paths ...string) layer {
		return layer{replaces: paths, state: store_sqlite.ProducerStateIncomplete, reason: graphview.ReasonDeferredToFollowup}
	}
	complete := func(paths ...string) layer {
		return layer{replaces: paths, state: store_sqlite.ProducerStateComplete}
	}
	lasting := func(paths ...string) layer {
		return layer{replaces: paths, state: store_sqlite.ProducerStateIncomplete, reason: "the build ran no type checker's stage"}
	}
	failed := func(paths ...string) layer {
		return layer{replaces: paths, state: store_sqlite.ProducerStateIncomplete, reason: graphview.ReasonGoTypecheckFailed}
	}
	unchecked := func(paths ...string) layer {
		return layer{replaces: paths, state: store_sqlite.ProducerStateIncomplete, reason: graphview.ReasonGoTypecheckNotRun}
	}
	f, c, _ := semanticChainFixtureProduct(t, kindParityTree())
	coordinatorReconcile(t, c)
	commit, found := f.generation(f.route().CommitGenerationID)
	require.True(t, found)
	ctx := t.Context()
	reserved := 0
	reserve := func(t *testing.T, base int64) (int64, *store_sqlite.Store) {
		t.Helper()
		reserved++
		id, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind: commit.OwnerKind, GraphID: commit.GraphID, LayerID: "fold-debt", CheckoutID: f.checkoutID,
			GenerationKind: DirtyLayerGenerationKind, BaseGenerationID: base, TreeOID: commit.TreeOID,
			LowerViewFingerprint: fmt.Sprintf("fold-debt-%d", reserved), CreatedAt: time.Now().Unix(),
		})
		require.NoError(t, err)
		return id, handle
	}
	publish := func(t *testing.T, id int64) {
		t.Helper()
		require.NoError(t, f.store.PublishPayloadGeneration(ctx, id, time.Now().Unix()))
	}
	read := func(t *testing.T, top int64) (graphview.CapabilityState, []string) {
		t.Helper()
		route := f.route()
		require.NoError(t, c.flip(ctx, &route, store_sqlite.RouteSlotDirty, top))
		got := readFold(t, f, c)
		return got.view.State(graphview.CapSemantic), got.owed[graphview.CapSemantic]
	}
	for _, tc := range []struct {
		name         string
		layers       []layer // oldest first
		state        graphview.CapabilityState
		owed, folded []string // before and after the fold
	}{
		{name: "repaired", layers: []layer{deferred(a, b), complete(a), complete(b)}, state: graphview.StateComplete},
		{name: "repaired up to a deleted file", layers: []layer{deferred(a, b), complete(a), {deletes: []string{b}, state: store_sqlite.ProducerStateComplete}},
			state: graphview.StateComplete},
		{name: "partly covered", layers: []layer{deferred(a, b), complete(a)}, state: graphview.StateIncomplete,
			owed: []string{b}, folded: []string{a, b}},
		{name: "a new debt above a repaired row", layers: []layer{deferred(a), complete(a), deferred(b)}, state: graphview.StateIncomplete,
			owed: []string{b}, folded: []string{a, b}},
		{name: "a lasting reason", layers: []layer{lasting(a), complete(a)}, state: graphview.StateIncomplete},
		{name: "a lasting reason above an open debt", layers: []layer{deferred(a), lasting(b)}, state: graphview.StateIncomplete,
			owed: []string{a}, folded: []string{a, b}},
		{name: "a lasting reason above an open debt of the same file", layers: []layer{deferred(a), lasting(a)}, state: graphview.StateIncomplete,
			owed: []string{a}, folded: []string{a}},
		{name: "a lasting reason below an open debt", layers: []layer{lasting(b), deferred(a)}, state: graphview.StateIncomplete,
			owed: []string{a}, folded: []string{a, b}},
		{name: "a lasting reason above a paid debt", layers: []layer{deferred(a), complete(a), lasting(b)}, state: graphview.StateIncomplete},
		{name: "a lasting reason above a deleted debt", layers: []layer{deferred(a), {deletes: []string{a}, state: store_sqlite.ProducerStateComplete}, lasting(b)},
			state: graphview.StateIncomplete},
		{name: "a follow-up without a type checker", layers: []layer{deferred(a), unchecked(a)}, state: graphview.StateIncomplete},
		{name: "a follow-up without a type checker, then a checked edit", layers: []layer{deferred(a), unchecked(a), complete(a)},
			state: graphview.StateComplete},
		{name: "a new debt above a follow-up without a type checker", layers: []layer{deferred(a), unchecked(a), deferred(b)},
			state: graphview.StateIncomplete, owed: []string{b}, folded: []string{a, b}},
		{name: "a failed pass above an open debt", layers: []layer{deferred(a), failed(b)}, state: graphview.StateIncomplete,
			owed: []string{a}, folded: []string{a, b}},
		{name: "a failed pass above an open debt of the same file", layers: []layer{deferred(a), failed(a)}, state: graphview.StateIncomplete},
		{name: "a failed pass below an open debt", layers: []layer{failed(b), deferred(a)}, state: graphview.StateIncomplete,
			owed: []string{a}, folded: []string{a, b}},
	} {
		for name, copy := range map[string]chainCopier{"one-shot": c.copyChainAtOnce, "stepped": c.copyChainInline()} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				base := commit.GenerationID
				var chain []int64
				for _, l := range tc.layers {
					id, handle := reserve(t, base)
					var masks []store_sqlite.FileMask
					var files []*graph.Node // a replaced file needs a row in the layer
					for _, p := range l.replaces {
						files = append(files, &graph.Node{ID: p, Name: path.Base(p), Kind: graph.KindFile, FilePath: p, RepoPrefix: builderRepoPrefix, Language: "go"})
						masks = append(masks, store_sqlite.FileMask{RepoPrefix: builderRepoPrefix, FilePath: p, Mode: store_sqlite.OwnershipReplace})
					}
					for _, p := range l.deletes {
						masks = append(masks, store_sqlite.FileMask{RepoPrefix: builderRepoPrefix, FilePath: p, Mode: store_sqlite.OwnershipDelete})
					}
					require.NoError(t, handle.AddBatchChecked(files, nil))
					require.NoError(t, handle.SetFileMasks(masks))
					require.NoError(t, handle.SetProducerState(store_sqlite.ProducerCompleteness{Producer: string(graphview.CapSemantic), State: l.state, Reason: l.reason}))
					publish(t, id)
					chain, base = append(chain, id), id
				}
				state, owed := read(t, base)
				require.Equal(t, tc.state, state, "before the fold")
				require.Equal(t, tc.owed, owed, "before the fold")

				to, folded := reserve(t, commit.GenerationID)
				_, finish, err := copy(ctx, chain, to)
				require.NoError(t, err)
				require.NoError(t, c.carryOpenDebt(ctx, chain, folded))
				publish(t, to)
				finish(ctx, true)
				state, owed = read(t, to)
				require.Equal(t, tc.state, state, "after the fold")
				require.Equal(t, tc.folded, owed, "after the fold")
			})
		}
	}
}

// Real edits and follow-ups: a chain whose debt is paid still reads complete
// and owes nothing once it is folded, by the compactor's stepped copy and by
// the one-shot copy. A debt that is still open survives the fold, and stays
// paid through the next fold once a follow-up has paid it.
func TestChainFoldKeepsPaidEnrichmentPaid(t *testing.T) {
	for _, stepped := range []bool{true, false} {
		t.Run(fmt.Sprintf("stepped=%t", stepped), func(t *testing.T) {
			t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
			foldAtAnyDepth(t, stepped)
			f, c, _ := semanticChainFixtureProduct(t, kindParityTree())
			c.followup.quiet, c.compaction.quiet = -1, -1
			coordinatorReconcile(t, c)
			ctx := t.Context()
			edit := func(e kindParityEdit) {
				t.Helper()
				applyKindParityEdit(t, f.worktree, e)
				coordinatorReconcile(t, c)
			}
			payDebt := func() {
				t.Helper()
				require.Equal(t, followupLanded, c.runEnrichmentFollowup(ctx))
			}
			fold := func() {
				t.Helper()
				foldRoutedChain(t, f, c)
			}
			edits := kindParityEdits()
			for _, e := range edits[:2] {
				edit(e)
				payDebt()
			}
			paid := readFold(t, f, c)
			require.Equal(t, graphview.StateComplete, paid.view.State(graphview.CapSemantic))
			require.Empty(t, paid.owed)
			fold()
			require.Equal(t, paid, readFold(t, f, c), "folding a paid chain")

			edit(edits[2])
			open := readFold(t, f, c)
			require.NotEmpty(t, open.owed[graphview.CapSemantic])
			fold()
			folded := readFold(t, f, c)
			require.Equal(t, open.view, folded.view, "folding a chain with an open debt")
			for producer, paths := range open.owed {
				require.Subset(t, folded.owed[producer], paths, "%s", producer)
			}

			payDebt()
			require.Equal(t, paid, readFold(t, f, c), "paying the fold's debt")
			fold()
			require.Equal(t, paid, readFold(t, f, c), "folding a paid fold")
		})
	}
}

// Real edits that leave a layer with a lasting gap above a layer that is owed
// to the follow-up. The fold keeps the debt, and the follow-up that pays it
// leaves the view equal to a clean index of the working tree.
func TestChainFoldKeepsDebtUnderALastingGap(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tree        map[string]string
		owing, then map[string]string // the edit that owes, and the one above it
		restart     bool              // the daemon restarts between them, and defers nothing after it
		producer    graphview.CapabilityID
	}{
		{name: "clones, then a comment", tree: cloneFollowupTree(cloneFollowupOtherBody), producer: graphview.CapSimilarity,
			owing: map[string]string{"prod/clone_b.go": cloneFollowupBSource(kindParityCloneBody)},
			then:  map[string]string{"prod/sib_b.go": "package prod\n\n// Other is reworded.\nfunc Other() int {\n\treturn Limit\n}\n"}},
		{name: "types, then a file without any", tree: kindParityTree(), producer: graphview.CapSemantic, restart: true,
			owing: kindParityEdits()[0].write,
			then:  map[string]string{"README.md": "# Title\n\nWords.\n"}},
	} {
		for _, stepped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stepped=%t", tc.name, stepped), func(t *testing.T) {
				t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "off")
				foldAtAnyDepth(t, stepped)
				f, c, mgr := semanticChainFixtureProduct(t, tc.tree)
				coordinatorReconcile(t, c)
				if tc.restart {
					c.noteBuildMotion() // the edit after it defers its type check
				}
				applyKindParityEdit(t, f.worktree, kindParityEdit{write: tc.owing})
				coordinatorReconcile(t, c)
				if tc.restart {
					c = f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: c.builder})
				}
				c.followup.quiet, c.compaction.quiet = -1, -1
				applyKindParityEdit(t, f.worktree, kindParityEdit{write: tc.then})
				coordinatorReconcile(t, c)

				open := readFold(t, f, c)
				layers, err := c.derivedDebtLayers(t.Context(), f.route().DirtyGenerationID)
				require.NoError(t, err)
				require.Len(t, layers, 2)
				top := layers[1].rows[string(tc.producer)]
				require.Equal(t, store_sqlite.ProducerStateIncomplete, top.State)
				require.NotEqual(t, graphview.ReasonDeferredToFollowup, top.Reason)
				require.NotEmpty(t, open.owed[tc.producer])

				foldRoutedChain(t, f, c)
				folded := readFold(t, f, c)
				require.Equal(t, open.view, folded.view)
				require.Subset(t, folded.owed[tc.producer], open.owed[tc.producer])

				require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
				require.Empty(t, readFold(t, f, c).owed)
				view := chainMaterialize(t, f)
				defer view.Close()
				kindParityCheckIndexed(t, "the follow-up over the fold", f.worktree, view.Reader, nil,
					func() graph.Reader { return nil }, builderIndexSemantic(mgr))
			})
		}
	}
}

// A follow-up that ran no type checker doesn't vouch for the Go files it
// carries, among them the lasting gap a fold put in its debt: the view stays
// incomplete. It isn't tried again either, and a later edit of the files that
// is type-checked completes them.
func TestFollowupWithoutTypeCheckerStaysIncomplete(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "off")
	foldAtAnyDepth(t, true)
	f, c, mgr := semanticChainFixtureProduct(t, kindParityTree())
	coordinatorReconcile(t, c)
	c.noteBuildMotion() // the edit after it defers its type check
	applyKindParityEdit(t, f.worktree, kindParityEdits()[0])
	coordinatorReconcile(t, c)

	c = f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: c.builder})
	c.followup.quiet, c.compaction.quiet = -1, -1
	c.followup.manual.Store(true)
	const gap = "prod/sib_a.go"
	source, err := os.ReadFile(filepath.Join(f.worktree, filepath.FromSlash(gap)))
	require.NoError(t, err)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1000000") // no file is worth a type check
	applyKindParityEdit(t, f.worktree, kindParityEdit{write: map[string]string{gap: string(source) + "\n// Reworded.\n"}})
	coordinatorReconcile(t, c)
	foldRoutedChain(t, f, c)
	require.Contains(t, readFold(t, f, c).owed[graphview.CapSemantic], builderRepoPrefix+"/"+gap)

	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	left := readFold(t, f, c)
	require.Equal(t, graphview.StateIncomplete, left.view.State(graphview.CapSemantic))
	require.Empty(t, left.owed)
	require.Equal(t, followupNotNeeded, c.runEnrichmentFollowup(t.Context()))

	t.Setenv("GORTEX_ENRICH_MIN_NODES", "")
	again := map[string]string{gap: string(source) + "\n// Reworded again.\n"}
	for p, body := range kindParityEdits()[0].write {
		again[p] = body + "\n// Reworded.\n"
	}
	applyKindParityEdit(t, f.worktree, kindParityEdit{write: again})
	coordinatorReconcile(t, c)
	require.Equal(t, graphview.StateComplete, readFold(t, f, c).view.State(graphview.CapSemantic))
	view := chainMaterialize(t, f)
	defer view.Close()
	kindParityCheckIndexed(t, "the edit after it", f.worktree, view.Reader, nil,
		func() graph.Reader { return nil }, builderIndexSemantic(mgr))
}

// A follow-up over files without Go code has nothing to type-check: it
// completes their debt, although the repository and the layer below hold Go.
func TestFollowupWithoutGoCodeIsComplete(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	f, c, _ := semanticChainFixtureProduct(t, kindParityTree())
	c.followup.quiet = -1
	c.followup.manual.Store(true)
	coordinatorReconcile(t, c)
	applyKindParityEdit(t, f.worktree, kindParityEdits()[0])
	coordinatorReconcile(t, c)
	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	goLayer := f.route().DirtyGenerationID
	require.Equal(t, graphview.StateComplete, readFold(t, f, c).view.State(graphview.CapSemantic))

	applyKindParityEdit(t, f.worktree, kindParityEdit{write: map[string]string{"README.md": "# Title\n\nWords.\n"}})
	coordinatorReconcile(t, c)
	require.Equal(t, []string{builderRepoPrefix + "/README.md"}, readFold(t, f, c).owed[graphview.CapSemantic])
	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	require.True(t, carriesGo(f.store, builderRepoPrefix))
	require.True(t, carriesGo(f.store.AtGeneration(goLayer), builderRepoPrefix))
	require.False(t, carriesGo(f.store.AtGeneration(f.route().DirtyGenerationID), builderRepoPrefix))
	done := readFold(t, f, c)
	require.Empty(t, done.owed)
	require.Equal(t, graphview.StateComplete, done.view.State(graphview.CapSemantic))
}
