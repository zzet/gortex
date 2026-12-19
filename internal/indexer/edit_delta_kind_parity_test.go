//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Parity by kind over a chain.
//
// An edit that re-derives a file restates the rows the parse and the resolver
// produce for it; rows another producer wrote for that file must be restated
// too, or a chain masks the lower copy and they disappear. These tests compare
// the composed view of a chain with a clean whole index of the same working
// tree for every node kind and every edge kind, over a fixture whose one file
// (prod/producers.go) carries rows of every producer and is re-derived, never
// changed, by edits of its package siblings: a body edit, a signature change,
// a rename and a deletion — on a clean checkout, and at every depth of a
// chain up to the bound.
//
// Comparison rules (the clean index is not deterministic in one place): a
// node is its ID, kind, file, name and span; an edge its source, target,
// kind, recording file and line; metadata is compared separately and
// reported, not failed on. The source of an owner edge (provides, consumes,
// handles_route) into a contract ID that owner edges recorded in two or more
// files share is the registry's pick among them, which differs between two
// whole indexes of one tree; for those edges alone the source is left out.

// Each sibling edit, and a direct edit of the producers' own file, alone on a
// clean checkout. Every case is one build, one clean index and one primary
// per-save store, and the view is compared by kind; the sibling edits also by
// side table (edit_delta_side_table_parity_test.go); and the edits that shift
// lines also by the older oracle (TestEditDeltaMatchesPrimaryPerSave's
// triangulation over whole rendered rows: a row may differ from the primary
// per-save path only where it matches a whole index), over this fixture,
// whose function values, interface and clone pair the seeded repositories of
// that property do not carry.
//
// A same-line body edit of the producers' own file is inert to the primary
// per-save path, which then keeps its prior rows and no longer tells an engine
// residual from a delta defect; only the line-shifting edit of that file, which
// the primary path re-derives as the delta does, is held to the whole-row
// oracle.
func TestKindParityCleanCheckout(t *testing.T) {
	src := kindParityTree()["prod/producers.go"]
	ownFile := func(name, from, to string) kindParityEdit {
		return kindParityEdit{name: name, write: map[string]string{"prod/producers.go": strings.Replace(src, from, to, 1)}}
	}
	edits := kindParityEdits()
	cases := []struct {
		edit kindParityEdit
		// sideTables adds the side-table comparison, wholeRows the
		// triangulation of whole rendered rows.
		sideTables, wholeRows bool
	}{
		{edits[0], true, false},
		{edits[1], true, true},
		{edits[2], true, true},
		{edits[3], true, true},
		{ownFile("own_file_same_line", "func Env() string { return", "func Env() string { _ = 1; return"), false, false},
		{ownFile("own_file_line_shift", "func Env() string { return", "func Env() string {\n\t_ = 1\n\treturn"), false, true},
	}
	for _, c := range cases {
		t.Run(c.edit.name, func(t *testing.T) {
			repoDir, store := kindParityRepo(t, "kind-parity-clean-"+c.edit.name)
			builder := builderNewBuilder(store)
			h := newDirtyChainBuilder(t, builder, store, repoDir, false)
			applyKindParityEdit(t, repoDir, c.edit)
			id, _, err := builder.BuildDirtyLayer(context.Background(), h.request())
			if err != nil {
				t.Fatal(err)
			}
			chain := []int64{id}
			view := dirtyChainComposed(t, store, chain)
			label := "clean/" + c.edit.name
			clean := kindParityClean(t, label, repoDir, builderIndex)
			var primary *store_sqlite.Store
			primaryOf := func() *store_sqlite.Store {
				if primary == nil {
					primary = primaryPerSaveOf(t, repoDir, c.edit.paths(), config.Default().Index)
				}
				return primary
			}
			kindParityCheckAgainst(t, label, view, clean, generationCovered(t, store, id), func() graph.Reader { return primaryOf() })
			if c.sideTables {
				sideTableCheckAgainst(t, label, view, sideSourcesOfChain(t, store, chain), clean, primaryOf())
			}
			if c.wholeRows {
				if bad := editDeltaTriangulate(fingerprintNeutralReader{view}, fingerprintNeutralReader{primaryOf()}, fingerprintNeutralReader{clean}); len(bad) > 0 {
					t.Errorf("%s: rows where the delta differs from the primary AND from a whole index:\n  %s", c.edit.name, strings.Join(bad, "\n  "))
				}
			}
		})
	}
}

// The sibling edits one after another as a chain, to the depth bound, each
// state compared by kind and by side table against one clean index.
func TestKindParityChain(t *testing.T) {
	repoDir, store := kindParityRepo(t, "kind-parity-chain")
	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, true)
	h.compact = false
	primary := newKindParityPrimary(t, repoDir)
	for i, edit := range kindParityEdits() {
		applyKindParityEdit(t, repoDir, edit)
		primary.save(edit.paths())
		id, report, chain := h.build()
		if i > 0 && report.ParentGenerationID == 0 {
			t.Fatalf("%s: built direct (%q), want chained", edit.name, report.ChainFallbackReason)
		}
		kindAndSideTableCheck(t, fmt.Sprintf("depth %d/%s", len(chain), edit.name), repoDir, dirtyChainComposed(t, store, chain),
			sideSourcesOfChain(t, store, chain), generationCovered(t, store, id), primary.store)
	}
}

// kindAndSideTableCheck compares view with ONE clean index of the working
// tree at repoDir, by kind (kindParityCheckAgainst) and by side table
// (sideTableCheckAgainst), both triangulated against the primary per-save
// store.
func kindAndSideTableCheck(t *testing.T, label, repoDir string, view graph.Reader, sources []sideSource, covered []string, primary *store_sqlite.Store) {
	t.Helper()
	clean := kindParityClean(t, label, repoDir, builderIndex)
	kindParityCheckAgainst(t, label, view, clean, covered, func() graph.Reader { return primary })
	sideTableCheckAgainst(t, label, view, sources, clean, primary)
}

// The same fixture through the checkout's MCP edits, with the stepped fold:
// four edits, a fold of them held before its first step, two edits above it,
// the landing (a re-base of the lowest layer above), and two edits after it.
// The served view is compared by kind and by side table after every edit and
// after the landing.
func TestKindParityFoldAndRebase(t *testing.T) {
	f, c, l := mcpChainFixture(t, kindParityTree(), false)
	edits := kindParityEdits()
	primary := newKindParityPrimary(t, f.worktree)
	check := func(label string) {
		t.Helper()
		view := chainMaterialize(t, f)
		defer view.Close()
		kindAndSideTableCheck(t, label, f.worktree, view.Reader, sideSourcesOfView(f.store, view), nil, primary.store)
	}
	var trigger CheckoutCycle
	for i := 0; i < 4; i++ {
		trigger = mcpEdit(t, l, f, func() { applyKindParityEdit(t, f.worktree, edits[i]) })
		primary.save(edits[i].paths())
		check(fmt.Sprintf("mcp depth %d/%s", trigger.DirtyChainDepth, edits[i].name))
	}
	if !trigger.CompactionScheduled {
		t.Fatalf("the fourth edit scheduled no fold (depth %d)", trigger.DirtyChainDepth)
	}
	proceed, result := startSteppedFold(t, c, trigger)
	for i := 4; i < 6; i++ {
		out := mcpEdit(t, l, f, func() { applyKindParityEdit(t, f.worktree, edits[i]) })
		primary.save(edits[i].paths())
		check(fmt.Sprintf("mcp over the running fold depth %d/%s", out.DirtyChainDepth, edits[i].name))
	}
	proceed()
	report := <-result
	if report.Outcome != dirtyChainCompactionFlipped {
		t.Fatalf("the fold did not land: %s (%v)", report.Outcome, report.Err)
	}
	check("after the landing (" + report.Landing + ")")
	for i := 6; i < 8; i++ {
		out := mcpEdit(t, l, f, func() { applyKindParityEdit(t, f.worktree, edits[i]) })
		primary.save(edits[i].paths())
		check(fmt.Sprintf("mcp after the landing depth %d/%s", out.DirtyChainDepth, edits[i].name))
	}
}

// A reproduction: six chained MCP edits of the builder fixture; the view
// differed from a clean index at depth 6 (clone_sig meta and 2 edges).
func TestKindParityBuilderFixtureSixEdits(t *testing.T) {
	f, _, l := mcpChainFixture(t, builderTreeA(), false)
	primary := newKindParityPrimary(t, f.worktree)
	for i := 0; i < 6; i++ {
		out := mcpEdit(t, l, f, func() { chainBurstEdit(t, f, i) })
		primary.save([]string{[]string{"island.go", "helper.go", "caller.go", "core.go"}[i%4]})
		view := chainMaterialize(t, f)
		kindParityCheckWith(t, fmt.Sprintf("builder depth %d", out.DirtyChainDepth), f.worktree, view.Reader, nil, func() graph.Reader { return primary.store })
		view.Close()
	}
}
