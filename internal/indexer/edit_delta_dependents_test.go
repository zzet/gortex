//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

// A new export has the files that import it read again, in a round of its own.
// The round also names the callers whose calls it binds again. Nothing is
// derived anew for them, and the layer still equals a clean index.
func TestEditDeltaDependentsRoundDerivesNothingForReboundCallers(t *testing.T) {
	// The name area stands for several shapes in web/sheet.ts, which are not in
	// the order the store returns them, so reading the file again binds the call
	// in web/draw.ts again.
	tree := map[string]string{
		"web/size.ts": "export function width(): number { return 1 }\n",
		"web/sheet.ts": `import { width } from './size'
export class Square {
  side = 1
  area(size: number): number { return size * this.side }
}
export class Dot extends Square {
  area(): number { return 0 }
}
export function area(): number { return width() }
export function watch(f: () => number) { return f }
export function ping(): number { return 1 }
export function start() { watch(ping) }
`,
		"web/draw.ts": "import { area } from './sheet'\nexport function draw(): number { return area() }\n",
	}
	f := newCoordinatorFixtureIndexedBy(t, tree, func(t testing.TB, store *store_sqlite.Store, dir string) {
		indexWithRegistry(t, store, dir, goTSRegistry())
	})
	core, logs := observer.New(zap.InfoLevel)
	builder := builderWithRegistry(f.store, goTSRegistry())
	builder.Logger = zap.New(core)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: builder})
	c.compaction.quiet = -1
	coordinatorReconcile(t, c)

	logs.TakeAll()
	builderWriteFile(t, f.worktree, "web/size.ts", tree["web/size.ts"]+"export function height(): number { return 2 }\n")
	require.True(t, coordinatorReconcile(t, c).DirtyBuilt)
	delta := LastEditDeltaReport()
	require.NotNil(t, delta)
	require.Equal(t, []string{"web/size.ts"}, delta.Paths)
	require.Equal(t, []string{"web/sheet.ts"}, delta.Dependents)

	rounds := logs.FilterMessage("incremental derived passes complete").All()
	require.Len(t, rounds, 2, "the saved file, then the file importing it")
	round := rounds[1].ContextMap()
	require.EqualValues(t, 2, round["files"], "fixture: the round must bind the call in web/draw.ts again")
	flags, logged := round["flags"].(uint32)
	require.True(t, logged)
	require.Zero(t, DerivedInvalidationFlags(flags)&(DerivedInvalidatesDeclarations|DerivedInvalidatesImports|DerivedInvalidatesRuntime), "families were derived again")

	view := chainMaterialize(t, f)
	defer view.Close()
	clean := builderOpenStore(t, "clean")
	indexWithRegistry(t, clean, f.worktree, goTSRegistry())
	require.True(t, slices.ContainsFunc(clean.AllEdges(), func(e *graph.Edge) bool { return e.Kind == graph.EdgeOverrides }), "fixture: there is no derived row to keep")
	kindParityCheckAgainst(t, "a new export", view.Reader, clean, nil, func() graph.Reader { return nil })
}
