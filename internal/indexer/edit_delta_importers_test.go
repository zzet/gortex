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
	// implements is a save that moves implements links of other files. The walk
	// takes those files too, for the builds that need it; a delta works these
	// links out over the whole view.
	implements bool
}

// runImportersCases saves each case in a worktree. The save has to derive
// exactly the named files again, and the links of every file it did not change
// have to be those of an index of the whole tree. The plan is also held to the
// closure walk's.
func runImportersCases(t *testing.T, registry func() *parser.Registry, cases []importersCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.remove == "" && !c.implements {
				defer editDeltaCompareDependentsWithTheWalk(t).requireCompared(t)
			}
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
		two   = "package a\n\n// T1 is one.\ntype T1 struct{}\n\n// Do does.\nfunc (T1) Do() int { return 1 }\n\n// T2 is two.\ntype T2 struct{}\n\n// Do does.\nfunc (T2) Do() int { return 2 }\n"
		// current calls a method of what Current returns.
		current = "package b\n\nimport \"example.com/deps/a\"\n\n// Use calls Do.\nfunc Use() int {\n\tv := a.Current()\n\treturn v.Do()\n}\n"
		shape   = "package a\n\n// Shape is a shape.\ntype Shape interface {\n\tArea() int\n}\n"
		use     = "package b\n\nimport \"example.com/deps/a\"\n\n// Use waits for Fresh.\nfunc Use() int {\n\tv := a.Fresh()\n\treturn v\n}\n"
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
			implements: true,
		},
		{
			name: "an interface loses a method and an unchanged type fits it",
			tree: tree(map[string]string{"s/i.go": "package s\n\n// Shape is wide.\ntype Shape interface {\n\tArea() int\n\tSides() int\n}\n",
				"b/b.go": "package b\n\n// Square has an area.\ntype Square struct{}\n\n// Area is one.\nfunc (Square) Area() int { return 1 }\n"}),
			file: "s/i.go", content: "package s\n\n// Shape is wide.\ntype Shape interface {\n\tArea() int\n}\n",
			implements: true,
		},
		{
			name: "a method in another file than its type completes an interface",
			tree: tree(map[string]string{"s/i.go": "package s\n\n// Shape is wide.\ntype Shape interface {\n\tArea() int\n\tSides() int\n}\n",
				"b/b.go": "package b\n\n// Square has an area.\ntype Square struct{}\n", "b/m.go": "package b\n\n// Area is one.\nfunc (Square) Area() int { return 1 }\n"}),
			file: "b/m.go", content: "package b\n\n// Area is one.\nfunc (Square) Area() int { return 1 }\n\n// Sides is four.\nfunc (Square) Sides() int { return 4 }\n",
			implements: true,
		},
		{
			name: "an alias moves that another file of the package returns",
			tree: tree(map[string]string{"a/a.go": "package a\n\n// Chosen is one.\ntype Chosen = T1\n", "a/keep.go": keep, "a/t.go": two,
				"a/mid.go": "package a\n\n// Mid embeds it.\ntype Mid struct{ Chosen }\n",
				"a/z.go":   "package a\n\n// Current is here.\nfunc Current() Mid { return Mid{} }\n", "b/b.go": current}),
			file: "a/a.go", content: "package a\n\n// Fresh is two.\ntype Fresh = T2\n\n// Chosen is two.\ntype Chosen = Fresh\n",
			dependents: []string{"b/b.go"},
		},
		{
			name: "a type embeds a known one",
			tree: tree(map[string]string{"a/a.go": two + "\n// Mid is empty.\ntype Mid struct{}\n", "a/keep.go": keep,
				"a/z.go": "package a\n\n// Current is here.\nfunc Current() Mid { return Mid{} }\n", "b/b.go": current}),
			file: "a/a.go", content: two + "\n// Mid embeds it.\ntype Mid struct{ T1 }\n" + fresh,
			dependents: []string{"b/b.go"},
		},
		{
			name: "an import moves under the same name",
			tree: tree(map[string]string{"a/a.go": "package a\n\nimport x \"example.com/deps/x\"\n\n// Current is here.\nfunc Current() x.T1 { return x.T1{} }\n", "a/keep.go": keep, "b/b.go": current,
				"x/x.go": strings.Replace(two, "package a", "package x", 1), "y/y.go": strings.Replace(two, "package a", "package y", 1)}),
			file: "a/a.go", content: "package a\n\nimport x \"example.com/deps/y\"\n\n// Current is here.\nfunc Current() x.T1 { return x.T1{} }\n" + fresh,
			dependents: []string{"b/b.go"},
		},
		{
			name: "beside a name that is not ASCII",
			tree: tree(map[string]string{"a/a.go": old, "a/keep.go": keep, "b/b.go": use}),
			file: "a/new.go", content: "package a\n" + fresh + strings.ReplaceAll(fresh, "Fresh", "Ωmega"), dependents: []string{"b/b.go"},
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
			implements: true,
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
	const impl = "def alpha():\n    return 1\n\n\ndef beta():\n    return 2\n"
	runImportersCases(t, extractorsRegistry(languages.NewPythonExtractor()), []importersCase{
		{
			name: "the package takes a name from elsewhere",
			tree: map[string]string{"app/impl.py": impl, "app/__init__.py": "from .impl import alpha as run\n",
				"lib/b.py": "from app import run\n\n\ndef use():\n    return run()\n", "lib/n.py": "import app\n\n\ndef use():\n    return app\n"},
			file: "app/__init__.py", content: "from .impl import beta as run\n" + fresh, dependents: []string{"lib/b.py"},
		},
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

// The callers require the module: their calls are bound in the build of their
// own file only, so one that is not derived again keeps its old target.
func TestEditDeltaJavaScriptImportersThatSpellTheNewName(t *testing.T) {
	const (
		one   = "export function run() { return 1 }\n"
		two   = "export function run() { return 2 }\n"
		fresh = "export function fresh() { return 3 }\n"
	)
	use := func(name, file string) string {
		return fmt.Sprintf("const { %[1]s } = require('../web/%[2]s')\nfunction use() { return %[1]s() }\n", name, file)
	}
	runImportersCases(t, extractorsRegistry(languages.NewJavaScriptExtractor()), []importersCase{
		{
			name: "a wildcard takes another module",
			tree: map[string]string{"web/a.mjs": one, "web/b.mjs": two, "web/index.mjs": "export * from './a.mjs'\n",
				"web/top.mjs": "export { run as go } from './index.mjs'\n", "lib/c.cjs": use("run", "index.mjs"), "lib/d.cjs": use("go", "top.mjs")},
			file: "web/index.mjs", content: "export * from './b.mjs'\n" + fresh,
			dependents: []string{"lib/c.cjs", "lib/d.cjs", "web/top.mjs"},
		},
		{
			name: "an export takes another function of the file",
			tree: map[string]string{"web/index.mjs": "function a() { return 1 }\nfunction b() { return 2 }\nexport { a as run }\nexport { b as other }\n",
				"lib/c.cjs": use("run", "index.mjs"), "lib/n.cjs": use("other", "index.mjs")},
			file: "web/index.mjs", content: "function a() { return 1 }\nfunction b() { return 2 }\nexport { b as run }\nexport { b as other }\n" + fresh,
			dependents: []string{"lib/c.cjs"},
		},
		{
			name: "a required module moves",
			tree: map[string]string{"web/a.cjs": "function run() { return 1 }\nmodule.exports = { run }\n", "web/b.cjs": "function run() { return 2 }\nmodule.exports = { run }\n",
				"web/index.cjs": "const { run } = require('./a.cjs')\nmodule.exports = { run }\n", "web/top.cjs": "module.exports = require('./index.cjs')\n",
				"lib/c.cjs": use("run", "top.cjs")},
			file: "web/index.cjs", content: "const { run } = require('./b.cjs')\nfunction fresh() { return 3 }\nmodule.exports = { run }\n",
			dependents: []string{"lib/c.cjs", "web/top.cjs"},
		},
		{
			name: "a file gets two names on two ways",
			tree: map[string]string{"web/a.mjs": one, "web/left.mjs": "export { fresh as left } from './a.mjs'\n", "web/right.mjs": "export { fresh as right } from './a.mjs'\n",
				"web/both.mjs": "export { left as first } from './left.mjs'\nexport { right as second } from './right.mjs'\n",
				"lib/c.cjs":    use("first", "both.mjs"), "lib/d.cjs": use("second", "both.mjs")},
			file: "web/a.mjs", content: one + fresh,
			dependents: []string{"lib/c.cjs", "lib/d.cjs", "web/both.mjs", "web/left.mjs", "web/right.mjs"},
		},
	})
}

func extractorsRegistry(extractors ...parser.Extractor) func() *parser.Registry {
	return func() *parser.Registry {
		reg := parser.NewRegistry()
		for _, e := range extractors {
			reg.Register(e)
		}
		return reg
	}
}

// Under the cap a caller of the new name comes before a file that has it from
// another importer, and a file that only mentions it behind an importer that
// keeps it to itself is none of them. What the cap cuts makes the generation
// incomplete if it is known to use the name.
func TestEditDeltaImportersUnderTheCap(t *testing.T) {
	const (
		old     = "export function old(): number { return 1 }\n"
		fresh   = "export function fresh(): number { return 2 }\n"
		caller  = "import { fresh } from './a'\nexport function use(): number { return fresh() }\n"
		mention = "import { use } from './z'\n// Not fresh.\nexport function other(): number { return use() }\n"
	)
	for _, c := range []struct {
		name       string
		tree       map[string]string
		added      string
		dependents []string
		truncated  bool
		incomplete bool
	}{
		{"one caller", map[string]string{"web/z.ts": caller, "web/b.ts": mention}, fresh, []string{"web/z.ts"}, false, false},
		{"a barrel before its importer", map[string]string{"web/z.ts": "export { fresh as nice } from './a'\n", "web/b.ts": "import { nice } from './z'\nexport function use(): number { return nice() }\n"}, fresh, []string{"web/z.ts"}, true, true},
		{"two callers", map[string]string{"web/y.ts": caller, "web/z.ts": caller}, fresh, []string{"web/y.ts"}, true, true},
		{"every importer", map[string]string{"web/y.ts": "import { old } from './a'\nexport const y = old()\n", "web/z.ts": "import { old } from './a'\nexport const z = old()\n"},
			"export default " + strings.TrimPrefix(fresh, "export "), []string{"web/y.ts"}, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.tree["web/a.ts"] = old
			f, co, _ := semanticChainFixtureOver(t, c.tree, true, goTSRegistry)
			co.builder.Config.AffectedByReresolveMax = 1
			coordinatorReconcile(t, co)
			builderWriteFile(t, f.worktree, "web/a.ts", old+c.added)
			recordLastEditDelta(nil)
			out := coordinatorReconcile(t, co)
			delta := LastEditDeltaReport()
			require.NotNil(t, delta)
			require.Equal(t, c.dependents, delta.Dependents)
			require.Equal(t, c.truncated, delta.DependentsTruncated)
			require.Equal(t, c.incomplete, truncatedClosureProducers(f.store.AtGeneration(out.DirtyGenerationID)))
		})
	}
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

func TestExportsFreely(t *testing.T) {
	names := map[string]struct{}{"fresh": {}}
	for src, want := range map[string]bool{
		"export { fresh as nice }":                             false,
		"export default function fresh() {}":                   true,
		"export default connect(\n  fresh,\n)\n":               true,
		"export default other\n\nexport function fresh() {}\n": false,
		"module.exports = { nice: fresh }":                     true,
	} {
		require.Equal(t, want, exportsFreely([]byte(src), names), src)
	}
}
