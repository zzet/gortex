//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// importersCase is one save, and the unchanged files it has to derive again.
type importersCase struct {
	name       string
	tree       map[string]string
	file       string
	content    string
	remove     string // another file the save deletes
	dependents []string
}

// runImportersCases saves each case in a worktree. The save has to derive
// exactly the named files again, and the links of every file it did not change
// have to be those of an index of the whole tree. Each plan is also held to the
// closure walk's.
func runImportersCases(t *testing.T, registry func() *parser.Registry, cases []importersCase) {
	t.Helper()
	compared := editDeltaCompareDependentsWithTheWalk(t)
	ran := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ran++
			f, co, mgr := semanticChainFixtureOver(t, c.tree, true, registry)
			coordinatorReconcile(t, co)
			builderWriteFile(t, f.worktree, c.file, c.content)
			if c.remove != "" {
				require.NoError(t, os.Remove(filepath.Join(f.worktree, filepath.FromSlash(c.remove))))
			}
			recordLastEditDelta(nil)
			require.True(t, coordinatorReconcile(t, co).DirtyBuilt)
			delta := LastEditDeltaReport()
			require.NotNil(t, delta)
			require.Equal(t, c.remove != "", delta.DependentsWalked)
			require.Equal(t, c.dependents, delta.Dependents)

			view := chainMaterialize(t, f)
			defer view.Close()
			clean := builderOpenStore(t, "clean")
			semanticIndexOver(mgr, registry)(t, clean, f.worktree)
			require.Equal(t, linksOfOtherFiles(clean, c.file), linksOfOtherFiles(view.Reader, c.file))
		})
	}
	if ran == len(cases) {
		compared.requireCompared(t)
	}
}

// linksOfOtherFiles renders the links recorded at every file but saved. What a
// placeholder without a file has is left out.
func linksOfOtherFiles(r graph.Reader, saved string) []string {
	var out []string
	for _, e := range r.AllEdges() {
		if e.FilePath != "" && e.FilePath != builderRepoPrefix+"/"+saved {
			out = append(out, fmt.Sprintf("%s:%d %s %s -> %s", e.FilePath, e.Line, e.Kind, e.From, e.To))
		}
	}
	slices.Sort(out)
	return out
}

// importedBy adds files that import the saved file and use nothing new of it.
func importedBy(tree map[string]string, name, body string) map[string]string {
	out := maps.Clone(tree)
	for i := range 3 {
		out[fmt.Sprintf(name, i)] = strings.ReplaceAll(body, "%d", fmt.Sprint(i))
	}
	return out
}

func TestEditDeltaGoImportersThatSpellTheNewName(t *testing.T) {
	const (
		goMod = "module example.com/deps\n\ngo 1.22\n"
		old   = "package a\n\n// Old is here.\nfunc Old() int {\n\treturn 1\n}\n"
		fresh = "\n// Fresh is new.\nfunc Fresh() int {\n\treturn 3\n}\n"
		types = "package a\n\n// T1 is one.\ntype T1 struct{}\n\n// Do does.\nfunc (T1) Do() int { return 1 }\n\n// Old is here.\nfunc Old() T1 { return T1{} }\n"
		shape = "package a\n\n// Shape is a shape.\ntype Shape interface {\n\tArea() int\n}\n"
		use   = "package b\n\nimport \"example.com/deps/a\"\n\n// Use waits for Fresh.\nfunc Use() int {\n\tv := a.Fresh()\n\treturn v\n}\n"
	)
	tree := func(files map[string]string) map[string]string {
		files["go.mod"] = goMod
		return importedBy(files, "f%d/f.go", "package f%d\n\nimport \"example.com/deps/a\"\n\n// F%d keeps it.\nfunc F%d() any { return a.Keep }\n")
	}
	const keep = "package a\n\n// Keep is what the others use.\nconst Keep = 1\n"
	runImportersCases(t, builderGoRegistry, []importersCase{
		{
			name: "a waiting caller",
			tree: tree(map[string]string{"a/a.go": old, "a/keep.go": keep, "b/b.go": use}),
			file: "a/a.go", content: old + fresh, dependents: []string{"b/b.go"},
		},
		{
			name: "a new file of the package",
			tree: tree(map[string]string{"a/a.go": old, "a/keep.go": keep, "b/b.go": use}),
			file: "a/new.go", content: "package a\n" + fresh, dependents: []string{"b/b.go"},
		},
		{
			name: "a file deleted in the same save",
			tree: tree(map[string]string{"a/a.go": old, "a/keep.go": keep, "b/b.go": use, "z/z.go": "package z\n"}),
			file: "a/a.go", content: old + fresh, remove: "z/z.go", dependents: []string{"b/b.go"},
		},
		{
			name: "the declarations move to a new file",
			tree: tree(map[string]string{"a/old.go": old, "a/keep.go": keep, "b/b.go": use}),
			file: "a/new.go", content: old + fresh, remove: "a/old.go", dependents: []string{"b/b.go"},
		},
		{
			name: "a helper only the body uses",
			tree: tree(map[string]string{"a/a.go": old, "a/keep.go": keep, "b/b.go": strings.ReplaceAll(use, "Fresh", "Old")}),
			file: "a/a.go", content: strings.Replace(old, "return 1", "return Fresh()", 1) + fresh,
		},
		{
			name: "a known function returns the new type",
			tree: tree(map[string]string{"a/a.go": types, "a/keep.go": keep,
				"b/b.go": "package b\n\nimport \"example.com/deps/a\"\n\n// Use calls Do.\nfunc Use() int {\n\tv := a.Old()\n\treturn v.Do()\n}\n"}),
			file:       "a/a.go",
			content:    strings.Replace(types, "Old() T1 { return T1{}", "Old() T2 { return T2{}", 1) + "\n// T2 is two.\ntype T2 struct{}\n\n// Do does.\nfunc (T2) Do() int { return 2 }\n",
			dependents: []string{"b/b.go"},
		},
		{
			name: "a method hides an embedded one",
			tree: tree(map[string]string{"a/a.go": types, "a/keep.go": keep, "a/d.go": "package a\n\n// D embeds T1.\ntype D struct{ T1 }\n",
				"b/b.go": "package b\n\nimport \"example.com/deps/a\"\n\n// Use calls Do.\nfunc Use(d a.D) int { return d.Do() }\n"}),
			file: "a/d.go", content: "package a\n\n// D embeds T1.\ntype D struct{ T1 }\n\n// Do hides it.\nfunc (D) Do() int { return 2 }\n",
			dependents: []string{"b/b.go"},
		},
		{
			// Square stops satisfying Shape. The method is no name of its own, so
			// no importer is taken, and the links have to be right without one.
			name: "an interface gains a method",
			tree: tree(map[string]string{"a/a.go": shape, "a/keep.go": keep,
				"s/s.go": "package s\n\n// Square is one.\ntype Square struct{}\n\n// Area is its area.\nfunc (Square) Area() int { return 1 }\n",
				"b/b.go": "package b\n\nimport \"example.com/deps/a\"\n\n// Use asks a shape.\nfunc Use(s a.Shape) int { return s.Area() }\n"}),
			file: "a/a.go", content: strings.Replace(shape, "Area() int", "Area() int\n\tPerimeter() int", 1),
		},
		{
			name: "a test file reaches the package's external tests alone",
			tree: tree(map[string]string{"a/keep.go": keep, "a/export_test.go": "package a\n",
				"a/x_test.go": strings.Replace(use, "package b", "package a_test", 1),
				"b/b.go":      "package b\n\nimport \"example.com/deps/a\"\n\n// Use has nothing to do with Fresh.\nfunc Use() any { return a.Keep }\n"}),
			file: "a/export_test.go", content: "package a\n" + fresh, dependents: []string{"a/x_test.go"},
		},
	})
}

func TestEditDeltaTypeScriptImportersThatSpellTheNewName(t *testing.T) {
	const (
		old   = "export function old(): number { return 1 }\n"
		fresh = "export function fresh(): number { return 2 }\n"
		shape = "export interface Shape {\n  area(): number\n}\nexport function side(): number { return 1 }\n"
	)
	tree := func(files map[string]string) map[string]string {
		files["web/a.ts"] = old
		return importedBy(files, "web/f%d.ts", "import { old } from './a'\nexport function f%d(): number { return old() }\n")
	}
	use := func(statement, call string) string {
		return statement + "\nexport function use(): number { return " + call + "() }\n"
	}
	runImportersCases(t, goTSRegistry, []importersCase{
		{
			name: "a waiting caller",
			tree: tree(map[string]string{"web/b.ts": use("import { fresh } from './a'", "fresh"), "web/n.ts": use("import * as a from './a'", "a.old")}),
			file: "web/a.ts", content: old + fresh, dependents: []string{"web/b.ts"},
		},
		{
			name: "through export *",
			tree: tree(map[string]string{"web/index.ts": "export * from './a'\n", "lib/b.ts": use("import { fresh } from '../web/index'", "fresh")}),
			file: "web/a.ts", content: old + fresh, dependents: []string{"lib/b.ts", "web/index.ts"},
		},
		{
			name: "through a barrel that renames it",
			tree: tree(map[string]string{"web/index.ts": "export { fresh as nice } from './a'\n", "lib/b.ts": use("import { nice } from '../web/index'", "nice")}),
			file: "web/a.ts", content: old + fresh, dependents: []string{"lib/b.ts", "web/index.ts"},
		},
		{
			name: "an interface gains a method",
			tree: tree(map[string]string{"web/s.ts": "import { Shape } from './shape'\nexport class Square implements Shape {\n  area(): number { return 1 }\n}\n",
				"web/n.ts": "import { side } from './shape'\nexport function twice(): number { return 2 * side() }\n", "web/shape.ts": shape}),
			file: "web/shape.ts", content: strings.Replace(shape, "area(): number\n", "area(): number\n  perimeter(): number\n", 1),
		},
		{
			name: "a default export takes every importer",
			tree: tree(map[string]string{"web/b.ts": use("import nice from './a'", "nice")}),
			file: "web/a.ts", content: old + "export default function fresh(): number { return 2 }\n",
			dependents: []string{"web/b.ts", "web/f0.ts", "web/f1.ts", "web/f2.ts"},
		},
	})
}

func TestEditDeltaPythonImportersThatSpellTheNewName(t *testing.T) {
	const (
		old   = "def old():\n    return 1\n"
		fresh = "\n\ndef fresh():\n    return 2\n"
	)
	tree := func(files map[string]string) map[string]string {
		files["app/a.py"] = old
		return importedBy(files, "app/f%d.py", "from app.a import old\n\n\ndef f%d():\n    return old()\n")
	}
	registry := func() *parser.Registry {
		reg := parser.NewRegistry()
		reg.Register(languages.NewPythonExtractor())
		return reg
	}
	runImportersCases(t, registry, []importersCase{
		{
			name: "through the package's import *",
			tree: tree(map[string]string{"app/__init__.py": "from app.a import *\n", "lib/b.py": "from app import fresh\n\n\ndef use():\n    return fresh()\n"}),
			file: "app/a.py", content: old + fresh, dependents: []string{"app/__init__.py", "lib/b.py"},
		},
		{
			name: "through a package that renames it",
			tree: tree(map[string]string{"app/__init__.py": "from app.a import fresh as nice\n", "lib/b.py": "from app import nice\n\n\ndef use():\n    return nice()\n"}),
			file: "app/a.py", content: old + fresh, dependents: []string{"app/__init__.py", "lib/b.py"},
		},
	})
}

// The line of a build counts the files the save derived again, and says how
// many it read to choose them.
func TestWorkingTreeBuildLogCountsTheDependents(t *testing.T) {
	const old = "export function old(): number { return 1 }\n"
	w := newTypeScriptWorktree(t, map[string]string{
		"web/a.ts": old,
		"web/b.ts": "import { fresh } from './a'\nexport function use(): number { return fresh() }\n",
		"web/c.ts": "import { old } from './a'\nexport function use(): number { return old() }\n",
	})
	w.logs.TakeAll()
	delta, _ := w.save(t, "web/a.ts", old+"export function fresh(): number { return 2 }\n")
	require.Equal(t, []string{"web/b.ts"}, delta.Dependents)
	require.Equal(t, 3, delta.ImportersRead)
	require.False(t, delta.DependentsTruncated)
	lines := w.logs.FilterMessage("indexer: working-tree build phases").All()
	require.Len(t, lines, 1)
	require.EqualValues(t, 1, lines[0].ContextMap()["dependents"])
}

func TestRenamedNames(t *testing.T) {
	names := map[string]struct{}{"fresh": {}}
	for src, want := range map[string]struct {
		names  []string
		chosen bool
	}{
		"export { fresh as nice, other as fine }":              {[]string{"fresh", "nice"}, false},
		"from a import fresh as nice\n":                        {[]string{"fresh", "nice"}, false},
		"export { fresh as default }":                          {nil, true},
		"export default function fresh() {}":                   {nil, true},
		"export default connect(\n  fresh,\n)\n":               {nil, true},
		"export default other\n\nexport function fresh() {}\n": {[]string{"fresh"}, false},
		"module.exports = { nice: fresh }":                     {nil, true},
		"refreshing as nice":                                   {[]string{"fresh"}, false},
	} {
		got, chosen := renamedNames([]byte(src), names)
		require.Equal(t, want.chosen, chosen, src)
		if !chosen {
			require.Equal(t, want.names, slices.Sorted(maps.Keys(got)), src)
		}
	}
}
