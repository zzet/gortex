//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

const derivedRowsBox = `package sample

import "os/exec"

type Box struct {
	Base
	n int
}

func (b *Box) Area() int { return b.n }

func (b *Box) Set(v int) { b.n = v }

func (b *Box) Grow() { b.Set(1) }

func List() error { return exec.Command("ls").Run() }

func handle() {}

func Wire() {
	fn := handle
	register(fn)
}
`

const derivedRowsEnv = "package sample\n\nimport \"os\"\n\nfunc Home() string { return os.Getenv(\"SAMPLE_HOME\") }\n"

func derivedRowsFiles() map[string]string {
	return map[string]string{
		// Environment reads are derived only with this domain on.
		".gortex.yaml": "index:\n  coverage:\n    configs:\n      enabled: true\n",
		"go.mod":       "module sample.test/sample\n",
		"shape.go":     "package sample\n\ntype Shape interface{ Area() int }\n\ntype Base struct{}\n\nfunc (Base) Area() int { return 0 }\n\nfunc register(func()) {}\n",
		"box.go":       derivedRowsBox,
		"extra.go":     "package sample\n\ntype Wide interface{ Set(int) }\n\nfunc Clear(b *Box) { b.n = 0 }\n",
		// An environment read is a contract, and a save of a file with one is
		// never handed over before its resolve step.
		"env.go": derivedRowsEnv,
	}
}

// allEdges is every edge of the store, with what tells derived rows apart.
func allEdges(g graph.Store) []string {
	var out []string
	for _, edge := range g.AllEdges() {
		via, _ := edge.Meta["via"].(string)
		out = append(out, fmt.Sprintf("%s -%s-> %s @%s:%d %s", edge.From, edge.Kind, edge.To, edge.FilePath, edge.Line, via))
	}
	sort.Strings(out)
	return out
}

// requireFactsOfEdges checks that the stored reference facts are the ones the
// stored edges give.
func requireFactsOfEdges(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	stored := storedFacts(t, store)
	require.NoError(t, store.RebuildRefFactsForRepos([]string{"repo"}))
	require.Equal(t, storedFacts(t, store), stored)
}

// A declaration binds a call that waits in a file no save touched. That file's
// facts are written with the catch-up, also when it was parked before or after
// the resolver ran, or a later save joined it.
func TestParkedCatchupWritesReboundFacts(t *testing.T) {
	const declared = "package sample\n\nfunc Added() {}\n"
	for name, tc := range map[string]struct {
		saves  []string
		stages int
	}{
		"parked once":            {saves: []string{declared}},
		"joined":                 {saves: []string{declared, declared + "\n// note\n"}},
		"parked after resolving": {saves: []string{declared}, stages: 1},
		"parked before facts":    {saves: []string{declared}, stages: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{
				"main.go":  "package sample\n",
				"other.go": "package sample\n\nfunc Use() { Added() }\n\nfunc Again() { Use() }\n",
			})
			var hold *catchupHold
			for _, content := range tc.saves {
				hold = f.park(t, "main.go", content)
			}
			for range tc.stages {
				parked, err := f.idx.resumeCatchup(hold)
				require.NoError(t, err)
				require.True(t, parked)
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Contains(t, catchupEdges(f.store), "repo/other.go::Use -calls-> repo/main.go::Added @3")
			requireFactsOfEdges(t, f.store)
		})
	}
}

// A parent rebind can be parked before the derived hierarchy is refreshed.
// Finishing the catch-up must repair the unchanged child before another edit.
func TestParkedParentRebindSurvivesLaterSave(t *testing.T) {
	const base = "export class Base { run() { return 1; } }\n"
	const old = "export function helper() { return 0; }\n"
	const newFile = "export const other = 'x';\n"
	const child = "import { Base } from './old';\nexport class Sub extends Base { run() { return 3; } }\n"
	files := map[string]string{"old.ts": base + old, "new.ts": newFile, "sub.ts": child}
	f := newCatchupCarryFixtureFor(t, builderRegistry(), files)
	files["new.ts"] = newFile + base
	f.park(t, "new.ts", files["new.ts"])
	_, err := f.idx.resumeCatchup(nil)
	require.NoError(t, err)
	files["old.ts"] = old
	hold := f.park(t, "old.ts", files["old.ts"])
	parked, err := f.idx.resumeCatchup(hold)
	require.NoError(t, err)
	require.True(t, parked)
	parked, err = f.idx.resumeCatchup(nil)
	require.NoError(t, err)
	require.False(t, parked)
	var overrides []string
	for edge := range f.store.EdgesByKind(graph.EdgeOverrides) {
		overrides = append(overrides, edge.From+" -> "+edge.To)
	}
	require.Contains(t, overrides, "repo/sub.ts::Sub.run -> repo/new.ts::Base.run")
	var want []string
	for edge := range newCatchupCarryFixtureFor(t, builderRegistry(), files).store.EdgesByKind(graph.EdgeOverrides) {
		want = append(want, edge.From+" -> "+edge.To)
	}
	require.ElementsMatch(t, want, overrides)
}

// A not-yet-started catch-up may pass resolver evidence to the next apply.
// The carried child must invalidate hierarchy inference even when that next
// source edit by itself would only republish the prior hierarchy.
func TestCarriedParentRebindAddsDerivedFrontier(t *testing.T) {
	prior := &reparsePendingEnrichmentBatch{}
	prior.recordResolveStats(&resolver.ResolveStats{ReboundParentTypes: []string{"repo/sub.ts::Sub"}})
	next := &reparsePendingEnrichmentBatch{}
	next.takeCarriedEvidence(prior)
	plan := DerivedInvalidationPlan{
		Files: []string{"repo/extra.ts"}, TypeIDs: []string{"repo/extra.ts::Extra"},
		HierarchyUnchanged: []string{"repo/extra.ts"},
	}
	next.includeParentRebinds(&plan)
	require.ElementsMatch(t, []string{"repo/extra.ts::Extra", "repo/sub.ts::Sub"}, plan.TypeIDs)
	require.True(t, plan.Flags.Has(DerivedInvalidatesDeclarations))
	require.Empty(t, plan.HierarchyUnchanged)
}

// A re-parse evicts the rows derived from a file. A save that changes nothing
// they are derived from flags none of their passes, so they come back from the
// state read before the eviction, or by deriving them again when a later save
// or a retry joined the mutation.
func TestDerivedRowsSurviveJoinedSaves(t *testing.T) {
	comment := func(n int) string { return derivedRowsBox + fmt.Sprintf("\n// note %d\n", n) }
	shifted := "// moved down\n" + derivedRowsBox
	twice := "// moved\n// further\n// down\n" + derivedRowsBox
	body := func(box string) string { return strings.Replace(box, "return b.n", "return b.n + 1", 1) }
	// Another type of the same shape above Box.
	joined := func(box string) string {
		return strings.Replace(box, "type Box struct", "type Crate struct{ Base }\n\nfunc (Crate) Area() int { return 3 }\n\ntype Box struct", 1)
	}
	extra := derivedRowsFiles()["extra.go"]
	// Passed by name, handle is also a plain read on the registration's line.
	byName := strings.Replace(derivedRowsBox, "fn := handle\n	register(fn)", "register(handle)", 1)
	require.NotEqual(t, derivedRowsBox, byName)
	type save struct{ name, content string } // empty content deletes the file
	for name, tc := range map[string]struct {
		box   string            // box.go before the saves, derivedRowsBox if empty
		more  map[string]string // files beside the sample
		saves []save
		retry func(*Indexer)
	}{
		"callback moves out of the call, then a comment": {box: byName, saves: []save{{"box.go", derivedRowsBox}, {"box.go", comment(1)}}},
		"a comment, then callback moves out of the call": {box: byName, saves: []save{{"box.go", byName + "\n// note\n"}, {"box.go", derivedRowsBox}}},
		"callback moves out of the call and back":        {box: byName, saves: []save{{"box.go", derivedRowsBox}, {"box.go", byName}}},
		"callback moves into the call and back":          {saves: []save{{"box.go", byName}, {"box.go", derivedRowsBox}}},
		"two comments":                                   {saves: []save{{"box.go", comment(1)}, {"box.go", comment(2)}}},
		"three comments":                                 {saves: []save{{"box.go", comment(1)}, {"box.go", shifted}, {"box.go", comment(3)}}},
		"moved twice":                                    {saves: []save{{"box.go", shifted}, {"box.go", twice}}},
		"moved and back":                                 {saves: []save{{"box.go", shifted}, {"box.go", derivedRowsBox}}},
		"moved, then a body changed":                     {saves: []save{{"box.go", shifted}, {"box.go", body(shifted)}}},
		"moved, then moved with a body changed":          {saves: []save{{"box.go", shifted}, {"box.go", body(twice)}}},
		"a body changed, then moved":                     {saves: []save{{"box.go", body(derivedRowsBox)}, {"box.go", body(twice)}}},
		"moved, then a type added above":                 {saves: []save{{"box.go", shifted}, {"box.go", joined(shifted)}}},
		"a type added above, then moved":                 {saves: []save{{"box.go", joined(derivedRowsBox)}, {"box.go", joined(twice)}}},
		"two files":                                      {saves: []save{{"box.go", comment(1)}, {"extra.go", extra + "\n// note\n"}}},
		"second removes a method": {saves: []save{{"box.go", comment(1)}, {"box.go", `package sample

type Box struct {
	Base
	n int
}

func (b *Box) Set(v int) { b.n = v }

func (b *Box) Grow() { b.Set(1) }

func handle() {}

func Wire() {
	fn := handle
	register(fn)
}
`}}},
		"second undoes the first": {saves: []save{{"box.go", "package sample\n\ntype Box struct{ n int }\n"}, {"box.go", derivedRowsBox}}},
		// The row read before the type's save says that it implements Shape.
		"a type saved, then its method's file deleted": {more: map[string]string{
			"crate.go":      "package sample\n\ntype Crate struct{}\n\nfunc Crates() any { return nil }\n",
			"crate_area.go": "package sample\n\nfunc (Crate) Area() int { return 3 }\n",
		}, saves: []save{{"crate.go", "package sample\n\ntype Crate struct{}\n\nfunc Crates() any { return Crate{} }\n"}, {"crate_area.go", ""}}},
		"one save": {saves: []save{{"box.go", comment(1)}}},
		"a retry joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/box.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/box.go"}})
		}},
		"a retry joins an environment read": {saves: []save{{"env.go", derivedRowsEnv + "\n// note\n"}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/env.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/env.go"}})
		}},
		"a retry of another file joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/extra.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/extra.go"}})
		}},
		"a full retry joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry(nil, true, DerivedInvalidationPlan{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			files := derivedRowsFiles()
			if tc.box != "" {
				files["box.go"] = tc.box
			}
			maps.Copy(files, tc.more)
			f := newCatchupCarryFixture(t, files)
			before := allEdges(f.store)
			for _, kind := range []graph.EdgeKind{graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess, graph.EdgeImplements, graph.EdgeOverrides} {
				require.Contains(t, fmt.Sprint(before), fmt.Sprintf(" -%s-> ", kind), "the sample derives no such row")
			}
			if tc.box == "" {
				require.Contains(t, fmt.Sprint(before), "callback_registration")
			}
			if tc.more != nil {
				require.Contains(t, fmt.Sprint(before), "::Crate -implements-> ")
			}

			for _, s := range tc.saves {
				files[s.name] = s.content
				if tc.retry == nil && s.content != "" {
					f.park(t, s.name, s.content)
					continue
				}
				path := filepath.Join(f.root, s.name)
				if s.content == "" {
					delete(files, s.name)
					require.NoError(t, os.Remove(path))
				} else {
					tc.retry(f.idx)
					require.NoError(t, os.WriteFile(path, []byte(s.content), 0600))
				}
				_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
				require.NoError(t, err)
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Equal(t, allEdges(newCatchupCarryFixture(t, files).store), allEdges(f.store))
		})
	}
}

// A file can have several functions of one name, and which of them a value is
// linked to depends on the order of the rows: the store's isn't the one of the
// index in memory. So a save must keep the choice it finds, also when the saves
// of several files join, unless one of them changed the functions of that name.
func TestFunctionValuesKeepTheirTargetWhenSavesJoin(t *testing.T) {
	const view = "import { list } from './list'\nexport interface Options {\n  remove(el: any): void\n  add(el: any): void\n}\n\nfunction use(f: any) {}\n\nexport function move(el: any) {\n" +
		"  const remove = () => {\n    el.x = 1\n  }\n  use(remove)\n  const add = () => {\n    el.x = list()\n  }\n  use(add)\n}\n"
	files := map[string]string{"view.ts": view, "tree.ts": view, "list.ts": "export function list() {\n  return 1\n}\n"}
	renamed := strings.Replace(view, "const remove =", "const detach =", 1)
	deleted := strings.Replace(view, "  const remove = () => {\n    el.x = 1\n  }\n", "\n\n\n", 1)
	type save struct{ name, content string }
	more := func(name string, lines int) save { return save{name, files[name] + strings.Repeat("\n", lines)} }
	for name, tc := range map[string]struct {
		saves   []save
		both    bool // then view.ts and tree.ts are saved at once
		apart   bool // each save is finished before the next one
		without bool // view.ts has no function remove any more
	}{
		"one file":                              {saves: []save{more("view.ts", 1)}},
		"one file twice":                        {saves: []save{more("view.ts", 1), more("view.ts", 2)}},
		"two files":                             {saves: []save{more("view.ts", 1), more("tree.ts", 1)}},
		"two files, the other way round":        {saves: []save{more("tree.ts", 1), more("view.ts", 1)}},
		"two files, one after the other":        {saves: []save{more("view.ts", 1), more("tree.ts", 1)}, apart: true},
		"a file they import has another export": {saves: []save{{"list.ts", "export function rows() {\n  return 1\n}\n"}}},
		"another export, then one of them":      {saves: []save{{"list.ts", "export function rows() {\n  return 1\n}\n"}, more("view.ts", 1)}},
		"three files":                           {saves: []save{more("view.ts", 1), more("list.ts", 1), more("tree.ts", 1)}},
		"one file, then two at once":            {saves: []save{more("view.ts", 1)}, both: true},
		"the first file again":                  {saves: []save{more("view.ts", 1), more("tree.ts", 1), more("view.ts", 2)}},
		"renamed, another file, renamed back":   {saves: []save{{"view.ts", renamed}, more("tree.ts", 1), more("view.ts", 1)}},
		"deleted, another file, back":           {saves: []save{{"view.ts", deleted}, more("tree.ts", 1), more("view.ts", 1)}},
		"renamed, then another file":            {saves: []save{{"view.ts", renamed}, more("tree.ts", 1)}, without: true},
		"another file, then renamed":            {saves: []save{more("tree.ts", 1), {"view.ts", renamed}}, without: true},
		"deleted, then another file":            {saves: []save{{"view.ts", deleted}, more("tree.ts", 1)}, without: true},
		"another file, then deleted":            {saves: []save{more("tree.ts", 1), {"view.ts", deleted}}, without: true},
	} {
		t.Run(name, func(t *testing.T) {
			registry := parser.NewRegistry()
			registry.Register(languages.NewTypeScriptExtractor())
			f := newCatchupCarryFixtureFor(t, registry, files)
			links := func() map[string][]string {
				out := make(map[string][]string)
				for _, row := range allEdges(f.store) {
					if strings.HasSuffix(row, " callback_registration") {
						_, of, _ := strings.Cut(row, "@repo/")
						out[of[:strings.Index(of, " ")]] = append(out[of[:strings.Index(of, " ")]], row)
					}
				}
				return out
			}
			// The index in memory can take the function in move.
			chosen := 0
			for _, edge := range f.store.AllEdges() {
				target, member, ok := strings.Cut(edge.To, "::Options.")
				if ok && edge.Meta["via"] == "callback_registration" && strings.HasSuffix(edge.From, "::move") {
					require.True(t, f.store.RemoveEdge(edge.From, edge.To, edge.Kind))
					edge.To = target + "::" + member
					f.store.AddEdge(edge)
					chosen++
				}
			}
			require.Equal(t, 4, chosen)
			want := links()
			for _, s := range tc.saves {
				f.park(t, s.name, s.content)
				if tc.apart {
					_, err := f.idx.resumeCatchup(nil)
					require.NoError(t, err)
				}
			}
			if tc.both {
				writeFile(t, filepath.Join(f.root, "tree.ts"), more("tree.ts", 1).content)
				f.park(t, "view.ts", more("view.ts", 2).content, "tree.ts")
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			got := links()
			if tc.without {
				// Only the values called remove are linked anew.
				require.NotEmpty(t, got["view.ts:13"])
				require.NotContains(t, fmt.Sprint(got), "view.ts::remove ")
				for _, place := range []string{"view.ts:10", "view.ts:13"} {
					delete(got, place)
					delete(want, place)
				}
			}
			require.Equal(t, want, got)
		})
	}
}

// A Go file's values lead only to packages that it imports. When two saves of it
// join, the links of before the first one hold only if the import is still as it
// was before the first one.
func TestGoFunctionValuesFollowAnImportThatAJoinedSaveChanges(t *testing.T) {
	const (
		body    = "\nfunc title(e entry) { show(e.Caption) }\n\nfunc show(any) {}\n"
		without = "package report\n\n\n\ntype entry struct{ Caption string }\n" + body
		with    = "package report\n\nimport \"example.com/p/shapes\"\n\ntype entry = shapes.Shape\n" + body
	)
	index := func(report string) *catchupCarryFixture {
		return newCatchupCarryFixture(t, map[string]string{
			"go.mod":           "module example.com/p\n\ngo 1.22\n",
			"shapes/shape.go":  "package shapes\n\ntype Shape struct{}\n\nfunc (Shape) Caption() string { return \"\" }\n",
			"report/report.go": report,
		})
	}
	values := func(g graph.Store) (rows []string) {
		for _, row := range allEdges(g) {
			if strings.Contains(row, "repo/report/report.go::title -references-> ") {
				rows = append(rows, row)
			}
		}
		return rows
	}
	linked, open := values(index(with).store), values(index(without).store)
	require.Contains(t, fmt.Sprint(linked), "repo/shapes/shape.go::Shape.Caption")
	require.NotContains(t, fmt.Sprint(open), "repo/shapes/shape.go::Shape.Caption")
	for name, tc := range map[string]struct {
		start, first, second string
		want                 []string
	}{
		"added in the first save":    {without, with, with + "\n", linked},
		"added in the second save":   {without, without + "\n", with, linked},
		"removed in the first save":  {with, without, without + "\n", open},
		"removed in the second save": {with, with + "\n", without, open},
	} {
		t.Run(name, func(t *testing.T) {
			f := index(tc.start)
			f.park(t, "report/report.go", tc.first)
			f.park(t, "report/report.go", tc.second)
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, values(f.store))
		})
	}
}

// The state of the second file is read while the links derived from the first
// one are missing. A value that is a function of the first file keeps its link.
func TestFunctionValuesOfAnotherFileStayWhenSavesJoin(t *testing.T) {
	files := map[string]string{"handler.c": "void handler(int n) {}\n", "setup.c": "void setup(void) {\n  install(&handler);\n}\n"}
	for _, order := range [][]string{{"handler.c", "setup.c"}, {"setup.c", "handler.c"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			registry := parser.NewRegistry()
			registry.Register(languages.NewCExtractor())
			f := newCatchupCarryFixtureFor(t, registry, files)
			before := allEdges(f.store)
			require.Contains(t, fmt.Sprint(before), "repo/setup.c::setup -references-> repo/handler.c::handler @repo/setup.c:2 callback_registration")
			for _, name := range order {
				f.park(t, name, files[name]+"\n")
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Equal(t, before, allEdges(f.store))
		})
	}
}

// A go.mod can rebind edges of files nothing names, so the impact index must
// not be told a frontier when a later save took the work over.
func TestGoModuleChangeSurvivesAJoinedSave(t *testing.T) {
	f := newCatchupCarryFixture(t, derivedRowsFiles())
	f.park(t, "go.mod", "module sample.test/renamed\n")
	f.park(t, "box.go", derivedRowsBox+"\n// note\n")
	topology := &catchupTopology{}
	parked, err := f.idx.runCatchup(nil, true, topology)
	require.NoError(t, err)
	require.False(t, parked)
	require.True(t, topology.changed)
	require.Nil(t, topology.repoFrontier())
}

// A file can declare methods and no type. What it changes about them belongs
// to a type declared in another file, whose hierarchy must follow.
func TestMethodsOnlyFileUpdatesItsTypesHierarchy(t *testing.T) {
	const add = "package sample\n\nfunc (b *Box) Area() int { return 2 }\n"
	for name, tc := range map[string]struct{ before, after string }{
		"adds a method":            {"package sample\n\nfunc (b *Box) Other() {}\n", add},
		"changes a method's shape": {add, "package sample\n\nfunc (b *Box) Area(int) int { return 2 }\n"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":   "module sample.test/sample\n",
				"shape.go": "package sample\n\ntype Shape interface{ Area() int }\n\ntype Base struct{}\n\nfunc (Base) Area() int { return 0 }\n",
				"box.go":   "package sample\n\ntype Box struct{ Base }\n\ntype Plain struct{}\n",
				"area.go":  tc.before,
			}
			f := newCatchupCarryFixture(t, files)
			files["area.go"] = tc.after
			path := filepath.Join(f.root, "area.go")
			require.NoError(t, os.WriteFile(path, []byte(tc.after), 0600))
			_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
			require.NoError(t, err)
			hierarchy := func(g graph.Store) (out []string) {
				for _, edge := range allEdges(g) {
					if strings.Contains(edge, " -implements-> ") || strings.Contains(edge, " -overrides-> ") {
						out = append(out, edge)
					}
				}
				return out
			}
			require.Equal(t, hierarchy(newCatchupCarryFixture(t, files).store), hierarchy(f.store))
		})
	}
}
