//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
)

// The dependents of a working-tree delta are planned from the pass's own rows:
// a body edit introduces no name, so the plan walks (and parses) nothing and
// re-derives no file; an edit that adds a function a caller elsewhere already
// references plans that caller, still without extracting anything again.
// Every plan is also held to the closure walk's (the comparison walk is the
// test's own; the report says whether the delta walked).
func TestEditDeltaDependentsPlanParsesNothingWithoutAnIntroducedName(t *testing.T) {
	tree := map[string]string{
		"go.mod":   "module example.com/deps\n\ngo 1.22\n",
		"a/a.go":   "package a\n\n// Old is here.\nfunc Old() int {\n\treturn 1\n}\n",
		"b/b.go":   "package b\n\nimport \"example.com/deps/a\"\n\nfunc Use() int {\n\treturn a.Old() + a.Fresh()\n}\n",
		"a/use.go": "package a\n\nfunc Twice() int {\n\treturn helper() * 2\n}\n",
	}
	compared := editDeltaCompareDependentsWithTheWalk(t)
	f := newCoordinatorFixtureWithTree(t, tree)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	c.compaction.quiet = -1
	coordinatorReconcile(t, c)
	full := filepath.Join(f.worktree, "a", "a.go")
	write := func(body string) *EditDeltaReport {
		t.Helper()
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if out := coordinatorReconcile(t, c); !out.DirtyBuilt {
			t.Fatalf("no dirty build: %+v", out)
		}
		delta := LastEditDeltaReport()
		if delta == nil || !slices.Equal(delta.Paths, []string{"a/a.go"}) {
			t.Fatalf("the edit was not built as a delta of a/a.go: %+v", delta)
		}
		return delta
	}

	body := write("package a\n\n// Old is still here.\nfunc Old() int {\n\treturn 2\n}\n")
	if body.DependentsWalked || len(body.Dependents) != 0 {
		t.Fatalf("a body edit walked the closure (walked=%v) or planned dependents %v", body.DependentsWalked, body.Dependents)
	}

	local := write("package a\n\n// Old is still here.\nfunc Old() int {\n\treturn 2\n}\n\nfunc helper() int {\n\treturn 4\n}\n")
	if local.DependentsWalked || !slices.Contains(local.Dependents, "a/use.go") || slices.Contains(local.Dependents, "b/b.go") {
		t.Fatalf("adding an unexported name a/use.go calls must plan a/use.go alone: walked=%v dependents=%v", local.DependentsWalked, local.Dependents)
	}

	added := write("package a\n\n// Old is still here.\nfunc Old() int {\n\treturn 2\n}\n\nfunc helper() int {\n\treturn 4\n}\n\n// Fresh is new.\nfunc Fresh() int {\n\treturn 3\n}\n")
	if added.DependentsWalked || !slices.Contains(added.Dependents, "b/b.go") {
		t.Fatalf("adding a name b/b.go references must plan b/b.go without the walk: walked=%v dependents=%v", added.DependentsWalked, added.Dependents)
	}
	compared.requireCompared(t)
}

// A new export has the importers that spell it read again, in a round of its own. They
// have not changed, so the round binds no call of another file again. A save that puts
// two declarations of one name in another order does. Neither derives anything anew,
// and the layer still equals a clean index.
func TestEditDeltaDerivesNothingForFilesReadOrBoundAgain(t *testing.T) {
	// The name area stands for several shapes in web/sheet.ts, which are not in
	// the order the store returns them.
	const (
		square = "export class Square {\n  side = 1\n  area(size: number): number { return size * this.side }\n}\n"
		dot    = "export class Dot extends Square {\n  area(): number { return 0 }\n}\n"
		size   = "import { width } from './size' // and no height\n"
		rest   = "export function area(): number { return width() }\nexport function watch(f: () => number) { return f }\nexport function ping(): number { return 1 }\nexport function start() { watch(ping) }\n"
	)
	tree := map[string]string{
		"web/size.ts":  "export function width(): number { return 1 }\n",
		"web/sheet.ts": size + square + dot + rest,
		"web/draw.ts":  "import { area } from './sheet'\nexport function draw(): number { return area() }\n",
	}
	w := newTypeScriptWorktree(t, tree)
	rounds := func(name, content string) ([]string, []observer.LoggedEntry) {
		w.logs.TakeAll()
		delta, _ := w.save(t, name, content)
		return delta.Dependents, w.logs.FilterMessage("incremental derived passes complete").All()
	}
	derivesNothing := func(round observer.LoggedEntry, files int, label string) {
		t.Helper()
		require.EqualValues(t, files, round.ContextMap()["files"], label)
		flags, logged := round.ContextMap()["flags"].(uint32)
		require.True(t, logged)
		require.Zero(t, DerivedInvalidationFlags(flags)&(DerivedInvalidatesDeclarations|DerivedInvalidatesImports|DerivedInvalidatesRuntime), "families were derived again")
	}

	dependents, passes := rounds("web/size.ts", tree["web/size.ts"]+"export function height(): number { return 2 }\n")
	require.Equal(t, []string{"web/sheet.ts"}, dependents)
	require.Len(t, passes, 2, "the saved file, then the file importing it")
	derivesNothing(passes[1], 1, "the call in web/draw.ts was bound again")
	w.requireOneOverride(t, "a new export")

	dependents, passes = rounds("web/sheet.ts", size+dot+square+rest)
	require.Empty(t, dependents)
	require.Len(t, passes, 1)
	derivesNothing(passes[0], 2, "fixture: the save must bind the call in web/draw.ts again")
	w.requireOneOverride(t, "another order")
}

// A method of the saved file is overridden in another one, which records the
// row. The save takes the row over, and one that is missing in the end would be
// published as removed. A later save of the other file starts from that view.
func TestEditDeltaKeepsTheOverridesRowOfAnotherFile(t *testing.T) {
	tree := map[string]string{
		"web/root.ts": "export class Root { label() { return 'root' } }\nexport function seed(): any { return null }\n",
		"web/leaf.ts": "import { Root } from './root'\nexport class Leaf extends Root { label() { return 'leaf' } }\nexport function sprout(): any { return null }\n",
	}
	w := newTypeScriptWorktree(t, tree)
	_, layer := w.save(t, "web/root.ts", strings.Replace(tree["web/root.ts"], "return null", "return new Root()", 1))
	sources, err := w.store.AtGeneration(layer).EdgeSourceMasks()
	require.NoError(t, err)
	for _, source := range sources {
		require.NotContains(t, source.SourceID, "web/leaf.ts", "the layer replaces the rows of a file that did not change")
	}
	w.requireOneOverride(t, "the overridden method's file")
	w.save(t, "web/leaf.ts", strings.Replace(tree["web/leaf.ts"], "return null", "return new Leaf()", 1))
	w.requireOneOverride(t, "then the overriding method's file")
}

// typeScriptWorktree is a linked worktree of a TypeScript project, and the log
// of the layers built for it.
type typeScriptWorktree struct {
	*coordinatorFixture
	reconciler *CheckoutCoordinator
	logs       *observer.ObservedLogs
}

func newTypeScriptWorktree(t *testing.T, tree map[string]string) *typeScriptWorktree {
	t.Helper()
	return newWorktreeReadBy(t, tree, goTSRegistry)
}

// newWorktreeReadBy is newTypeScriptWorktree for the languages of registry.
func newWorktreeReadBy(t *testing.T, tree map[string]string, registry func() *parser.Registry) *typeScriptWorktree {
	t.Helper()
	f := newCoordinatorFixtureIndexedBy(t, tree, func(t testing.TB, store *store_sqlite.Store, dir string) {
		indexWithRegistry(t, store, dir, registry())
	})
	core, logs := observer.New(zap.InfoLevel)
	builder := builderWithRegistry(f.store, registry())
	builder.Logger = zap.New(core)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: builder})
	c.compaction.quiet = -1
	coordinatorReconcile(t, c)
	return &typeScriptWorktree{coordinatorFixture: f, reconciler: c, logs: logs}
}

// save writes the file and returns how its layer was built, and the layer.
func (w *typeScriptWorktree) save(t *testing.T, name, content string) (*EditDeltaReport, int64) {
	t.Helper()
	builderWriteFile(t, w.worktree, name, content)
	out := coordinatorReconcile(t, w.reconciler)
	require.True(t, out.DirtyBuilt)
	delta := LastEditDeltaReport()
	require.NotNil(t, delta)
	require.Contains(t, delta.Paths, name)
	return delta, out.DirtyGenerationID
}

// requireOneOverride compares the view of the worktree with a clean index, which
// holds one overrides row.
func (w *typeScriptWorktree) requireOneOverride(t *testing.T, label string) {
	t.Helper()
	view := chainMaterialize(t, w.coordinatorFixture)
	defer view.Close()
	clean := builderOpenStore(t, "clean")
	indexWithRegistry(t, clean, w.worktree, goTSRegistry())
	for _, reader := range []graph.Reader{clean, view.Reader} {
		overrides := 0
		for _, edge := range reader.AllEdges() {
			if edge.Kind == graph.EdgeOverrides {
				overrides++
			}
		}
		require.Equal(t, 1, overrides, label)
	}
	kindParityCheckAgainst(t, label, view.Reader, clean, nil, func() graph.Reader { return nil })
}
