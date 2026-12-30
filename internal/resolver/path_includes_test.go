package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// TestPathInclude_CQuotedInclude pins the C11 C-include resolution:
// a quoted `#include "bar.h"` (Meta include_kind=quoted) lands on the local
// header file node; a system include is left external.
func TestPathInclude_CQuotedInclude(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "src/bar.h", "c")

	quoted := &graph.Edge{
		From: "src/main.c", To: "unresolved::import::bar.h", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "quoted"},
	}
	system := &graph.Edge{
		From: "src/main.c", To: "unresolved::import::stdio.h", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "system"},
	}
	g.AddEdge(quoted)
	g.AddEdge(system)

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "src/bar.h", quoted.To, "quoted include resolves to the local header")
	assert.Equal(t, "external::stdio.h", system.To, "system include stays external")
}

// cInclude builds a quoted #include import edge for the C-include tests.
func cInclude(g graph.Store, from, rel string) *graph.Edge {
	e := &graph.Edge{
		From: from, FilePath: from, To: "unresolved::import::" + rel, Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "quoted"},
	}
	g.AddEdge(e)
	return e
}

// TestPathInclude_CIncludeViaIncludeRoot pins the -I include-dir
// search: a multi-segment include `foo/bar.h` not relative to the including
// file still resolves to the uniquely-matching header reachable via an include
// root.
func TestPathInclude_CIncludeViaIncludeRoot(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "include/foo/bar.h", "c") // only reachable via `-Iinclude`
	e := cInclude(g, "src/main.c", "foo/bar.h")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "include/foo/bar.h", e.To, "non-relative include resolves via include root")
}

// TestPathInclude_CIncludeAmbiguousRefused pins that an include
// matching more than one root header is refused (no false edge).
func TestPathInclude_CIncludeAmbiguousRefused(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "a/foo/bar.h", "c")
	seedFile(g, "b/foo/bar.h", "c")
	e := cInclude(g, "src/main.c", "foo/bar.h")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "external::foo/bar.h", e.To, "ambiguous include must stay unresolved")
}

// TestPathInclude_CIncludeBareHeaderNotProbed pins the multi-segment
// restriction: a single-segment `bar.h` not in the including dir is NOT
// resolved via the include-root search (too ambiguous), staying external.
func TestPathInclude_CIncludeBareHeaderNotProbed(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "vendor/bar.h", "c") // elsewhere, single-segment
	e := cInclude(g, "src/main.c", "bar.h")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "external::bar.h", e.To, "bare header is not probed across roots")
}

// TestPathInclude_CIncludeViaCompileDB pins the compile_commands.json
// path: a generated header reachable only via a declared `-I` dir binds to that
// file and records the include dir it was found under.
func TestPathInclude_CIncludeViaCompileDB(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "gen/include/proj/api.h", "c") // generated, reachable via -Igen/include
	e := cInclude(g, "src/main.c", "proj/api.h")

	r := New(g)
	r.SetCppIncludeDirs(map[string][]string{"src/main.c": {"gen/include"}})
	r.ResolveAll()

	assert.Equal(t, "gen/include/proj/api.h", e.To, "include binds via the declared -I dir")
	assert.Equal(t, "gen/include", e.Meta["include_dir"])
	assert.Equal(t, "compile_db", e.Meta["resolved_via"])
}

// TestPathInclude_CIncludeCollisionFirstIncludeWins pins that a
// basename collision the suffix search would refuse is broken deterministically
// by the translation unit's `-I` order (authoritative): the first declared dir
// containing the header wins.
func TestPathInclude_CIncludeCollisionFirstIncludeWins(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/app.c", "c")
	seedFile(g, "inc1/config.h", "c")
	seedFile(g, "inc2/config.h", "c")
	e := cInclude(g, "src/app.c", "config.h")

	r := New(g)
	r.SetCppIncludeDirs(map[string][]string{"src/app.c": {"inc1", "inc2"}})
	r.ResolveAll()

	assert.Equal(t, "inc1/config.h", e.To, "first -I dir wins the basename collision")
	assert.Equal(t, "compile_db", e.Meta["resolved_via"])
}

// TestPathInclude_CIncludeFallbackToSuffix pins that when the
// importing TU is absent from compile_commands.json the resolver falls back to
// the suffix-unique behavior — resolving without stamping a compile-DB origin.
func TestPathInclude_CIncludeFallbackToSuffix(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "gen/include/proj/api.h", "c")
	e := cInclude(g, "src/main.c", "proj/api.h")

	r := New(g)
	// compile_commands.json present, but this source has no TU entry of its own;
	// the union dir does not contain the header → suffix-unique fallback resolves.
	r.SetCppIncludeDirs(map[string][]string{"other/x.c": {"third/inc"}})
	r.ResolveAll()

	assert.Equal(t, "gen/include/proj/api.h", e.To, "falls back to suffix-unique match")
	assert.Nil(t, e.Meta["resolved_via"], "suffix fallback is not stamped compile_db")
}

// TestPathInclude_CIncludeStdlibAngleGuard pins the basename-collision
// guard: a standard-library angle include never binds to an in-tree file that
// shares its basename, even when a declared -I dir would otherwise resolve it.
func TestPathInclude_CIncludeStdlibAngleGuard(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.cpp", "cpp")
	seedFile(g, "lib/vector", "cpp") // in-tree file whose basename collides with <vector>
	e := &graph.Edge{
		From: "src/main.cpp", To: "unresolved::import::vector", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "system"},
	}
	g.AddEdge(e)

	r := New(g)
	// -Ilib would bind lib/vector were it not for the stdlib guard.
	r.SetCppIncludeDirs(map[string][]string{"src/main.cpp": {"lib"}})
	r.ResolveAll()

	assert.Equal(t, "external::vector", e.To, "stdlib <vector> must not bind to in-tree lib/vector")
}

// TestPathInclude_CIncludeSystemNonStdlibResolves pins that a
// non-stdlib angle include now resolves through the -I search path.
func TestPathInclude_CIncludeSystemNonStdlibResolves(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "include/proj/api.h", "c")
	e := &graph.Edge{
		From: "src/main.c", To: "unresolved::import::proj/api.h", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "system"},
	}
	g.AddEdge(e)

	r := New(g)
	r.SetCppIncludeDirs(map[string][]string{"src/main.c": {"include"}})
	r.ResolveAll()

	assert.Equal(t, "include/proj/api.h", e.To, "non-stdlib angle include resolves via -I dir")
	assert.Equal(t, "include", e.Meta["include_dir"])
}

// TestPathInclude_CIncludeViaHeuristicDir pins the no-compile-DB
// fallback: an angle include resolves through the heuristic include root and is
// stamped with its provenance.
func TestPathInclude_CIncludeViaHeuristicDir(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "include/proj/api.h", "c")
	e := &graph.Edge{
		From: "src/main.c", To: "unresolved::import::proj/api.h", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "system"},
	}
	g.AddEdge(e)

	r := New(g)
	// No compile DB; the heuristic include/ root drives the ordered probe.
	r.SetCppFallbackIncludeDirs([]string{"include"})
	r.ResolveAll()

	assert.Equal(t, "include/proj/api.h", e.To, "angle include resolves via the heuristic include root")
	assert.Equal(t, "include", e.Meta["include_dir"])
	assert.Equal(t, "heuristic", e.Meta["resolved_via"])
}

// TestPathInclude_CIncludeAngleSuffixFallback pins that with no
// compile DB and no heuristic dirs, a single-match multi-segment angle include
// still resolves through the suffix-unique net, unstamped.
func TestPathInclude_CIncludeAngleSuffixFallback(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/main.c", "c")
	seedFile(g, "weird/place/widget.h", "c") // non-conventional dir, single match
	e := &graph.Edge{
		From: "src/main.c", To: "unresolved::import::place/widget.h", Kind: graph.EdgeImports,
		Meta: map[string]any{"include_kind": "system"},
	}
	g.AddEdge(e)

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "weird/place/widget.h", e.To, "single-match header resolves via suffix-unique net")
	assert.Nil(t, e.Meta["resolved_via"], "suffix fallback is not stamped")
}

// phpImport builds a PHP require/include or use import edge for the tests.
func phpImport(g graph.Store, from, target string) *graph.Edge {
	e := &graph.Edge{From: from, FilePath: from, To: "unresolved::import::" + target, Kind: graph.EdgeImports}
	g.AddEdge(e)
	return e
}

// TestPathInclude_PhpLiteralInclude pins a literal require path
// binding to the repo-relative file.
func TestPathInclude_PhpLiteralInclude(t *testing.T) {
	g := graph.New()
	seedFile(g, "app.php", "php")
	seedFile(g, "lib/helpers.php", "php")
	e := phpImport(g, "app.php", "lib/helpers.php")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "lib/helpers.php", e.To)
	assert.Equal(t, graph.OriginASTResolved, e.Origin)
}

// TestPathInclude_PhpDirInclude pins the `__DIR__ . '/lib/x.php'`
// form (lowered to a leading-slash target) resolving relative to the file dir.
func TestPathInclude_PhpDirInclude(t *testing.T) {
	g := graph.New()
	seedFile(g, "app.php", "php")
	seedFile(g, "lib/helpers.php", "php")
	e := phpImport(g, "app.php", "/lib/helpers.php")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "lib/helpers.php", e.To, "__DIR__-relative include resolves relative to the file dir")
}

// TestPathInclude_PhpSubdirRelativeInclude pins a `./`-relative
// include from a file in a subdirectory.
func TestPathInclude_PhpSubdirRelativeInclude(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/app.php", "php")
	seedFile(g, "src/helpers.php", "php")
	e := phpImport(g, "src/app.php", "./helpers.php")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "src/helpers.php", e.To)
}

// TestPathInclude_PhpExtensionlessInclude pins that `.php` is
// appended when the include omits the extension.
func TestPathInclude_PhpExtensionlessInclude(t *testing.T) {
	g := graph.New()
	seedFile(g, "src/app.php", "php")
	seedFile(g, "src/config.php", "php")
	e := phpImport(g, "src/app.php", "./config")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "src/config.php", e.To, ".php is appended when the include omits it")
}

// TestPathInclude_PhpSuffixNet pins a project-root-relative include
// reaching a uniquely-matching deeper file.
func TestPathInclude_PhpSuffixNet(t *testing.T) {
	g := graph.New()
	seedFile(g, "public/index.php", "php")
	seedFile(g, "app/lib/helpers.php", "php")
	e := phpImport(g, "public/index.php", "lib/helpers.php")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "app/lib/helpers.php", e.To, "project-root include resolves via the unique suffix net")
}

// TestPathInclude_PhpNamespaceUseUntouched pins that a `use`
// namespace import (lowered to `App/Foo` with no `.php`) is not treated as a
// path include — even when a same-named file exists — and stays for the main
// import sweep to resolve.
func TestPathInclude_PhpNamespaceUseUntouched(t *testing.T) {
	g := graph.New()
	seedFile(g, "app.php", "php")
	seedFile(g, "src/Foo.php", "php")
	e := phpImport(g, "app.php", "App/Foo")

	r := New(g)
	r.ResolveAll()

	assert.Equal(t, "external::App/Foo", e.To, "namespace use is not treated as a path include")
}

// A bare header that two include folders have stays external, and one that a single folder has
// is linked, also for a header, which has no entry in a compile_commands.json.
func TestPathInclude_CIncludeFromSharedFolders(t *testing.T) {
	for _, compileDB := range []bool{false, true} {
		g := graph.New()
		seedFile(g, "src/app.h", "c")
		seedFile(g, "inc1/one.h", "c")
		seedFile(g, "inc1/both.h", "c")
		seedFile(g, "inc2/both.h", "c")
		seedFile(g, "inc1/config.h", "c")
		one, both := cInclude(g, "src/app.h", "one.h"), cInclude(g, "src/app.h", "both.h")
		config := cInclude(g, "src/app.h", "config.h")

		r := New(g)
		if compileDB {
			r.SetCppIncludeDirs(map[string][]string{"src/app.c": {"inc1", "inc2"}})
		} else {
			r.SetCppFallbackIncludeDirs([]string{"inc1", "inc2"})
		}
		r.ResolveAll()

		assert.Equal(t, "inc1/one.h", one.To)
		assert.Equal(t, "external::both.h", both.To)
		// Without a compile_commands.json, this could be the config.h of another part.
		want := "external::config.h"
		if compileDB {
			want = "inc1/config.h"
		}
		assert.Equal(t, want, config.To)
	}
}

// An import never leads to a file of another repository or of another language.
func TestPathInclude_StaysInItsRepositoryAndLanguage(t *testing.T) {
	g := graph.New()
	for _, file := range []struct{ path, repo, language string }{
		{"a/src/main.c", "a", "c"},
		{"a/src/own.h", "a", "c"},
		{"a/src/tool.php", "a", "php"},
		{"b/src/other.h", "b", "c"},
		{"b/lib/deep/other.h", "b", "c"},
	} {
		g.AddNode(&graph.Node{ID: file.path, Kind: graph.KindFile, Name: file.path, FilePath: file.path, RepoPrefix: file.repo, Language: file.language})
	}
	own := cInclude(g, "a/src/main.c", "own.h")
	parent := cInclude(g, "a/src/main.c", "../../b/src/other.h")
	deep := cInclude(g, "a/src/main.c", "deep/other.h")
	php := cInclude(g, "a/src/main.c", "tool.php")

	New(g).ResolveAll()

	assert.Equal(t, "a/src/own.h", own.To)
	assert.Equal(t, "external::../../b/src/other.h", parent.To)
	assert.Equal(t, "external::deep/other.h", deep.To)
	assert.Equal(t, "external::tool.php", php.To)
}

func TestIncludedNow(t *testing.T) {
	r := New(graph.New())
	r.SetCppFallbackIncludeDirs([]string{"inc", "src"})
	files := []string{"src/a.h", "inc/b.h", "x/y/c.h", "lib/d.php", "inc/two.h", "src/two.h", "inc/stdio.h"}
	for _, tc := range []struct {
		importer, spec string
		want           string
	}{
		{"src/main.c", "a.h", "src/a.h"},
		{"other/main.c", "b.h", "inc/b.h"},
		{"other/main.c", "c.h", ""},
		{"other/main.c", "y/c.h", "x/y/c.h"},
		{"other/main.c", "two.h", ""},
		{"src/main.c", "two.h", "src/two.h"},
		{"other/main.c", "lib/d.php", ""},
		{"lib/run.php", "/d.php", "lib/d.php"},
		{"lib/run.php", "d", ""},
		{"other/run.php", "lib/d.php", "lib/d.php"},
		{"src/main.go", "a.h", ""},
	} {
		assert.Equal(t, tc.want, r.IncludedNow(files, "", tc.importer, tc.spec, true), "%s: %s", tc.importer, tc.spec)
	}
	assert.Empty(t, r.IncludedNow(files, "", "other/main.c", "stdio.h", false), "a standard header")
}

func TestIncludeNames(t *testing.T) {
	for file, want := range map[string][2][]string{
		"inc/a.h":     {{"a.h", "a"}, {"a", "a.h", "a.hpp", "a.hh", "a.hxx"}},
		"src/a.c":     {{"a.c"}, {"a.c"}},
		"web/run.php": {{"run.php", "run"}, {"run.php"}},
		"web/run.inc": {{"run.inc"}, {"run.inc"}},
		"main.go":     {nil, nil},
	} {
		names, rivals := IncludeNames(file)
		assert.Equal(t, want, [2][]string{names, rivals}, file)
	}
}

// A bare name says too little to take the only file of that name in another part of the repository.
func TestPathInclude_PhpBareNameStaysNear(t *testing.T) {
	g := graph.New()
	seedFile(g, "shop/run.php", "php")
	seedFile(g, "blog/config.php", "php")
	seedFile(g, "root.php", "php")
	far, root := phpImport(g, "shop/run.php", "config.php"), phpImport(g, "shop/run.php", "root.php")

	New(g).ResolveAll()

	assert.Equal(t, "external::config.php", far.To)
	assert.Equal(t, "root.php", root.To)
}

// A folder can have the name of a missing file, or of its folder.
func TestPathInclude_PhpMissingFileIsNoFolder(t *testing.T) {
	g := graph.New()
	seedFile(g, "run.php", "php")
	seedFile(g, "other/missing.php/decoy.php", "php")
	e := phpImport(g, "run.php", "missing.php")

	New(g).ResolveAll()

	assert.Equal(t, "external::missing.php", e.To)
}

// An import that was open before a save says nothing about an include next to it.
func TestPathInclude_AfterAnUnresolvedImport(t *testing.T) {
	for _, tc := range []struct{ file, language, missing, spec, want string }{
		{"src/main.c", "c", "missing.h", "util.h", "src/util.h"},
		{"src/run.php", "php", "missing.php", "util.php", "src/util.php"},
	} {
		g := graph.New()
		seedFile(g, tc.file, tc.language)
		seedFile(g, tc.want, tc.language)
		r := New(g)
		r.SetIncrementalSkip([]*graph.Edge{{From: tc.file, FilePath: tc.file, Kind: graph.EdgeImports, To: "unresolved::import::" + tc.missing}})
		add := cInclude
		if tc.language == "php" {
			add = phpImport
		}
		add(g, tc.file, tc.spec)
		r.ResolveFile(tc.file)
		assert.Equal(t, tc.want, g.GetOutEdges(tc.file)[0].To)
	}
}

// A file named .inc goes by the language that it was read in. In Pascal and assembly its calls keep
// all of their candidates, in PHP and C its own file comes first.
func TestIncGoesByItsLanguage(t *testing.T) {
	for language, own := range map[string]bool{"pascal": false, "assembly": false, "php": true, "c": true} {
		g := graph.New()
		seedFile(g, "app/run.inc", language)
		var candidates []*graph.Node
		for _, file := range []string{"app/run.inc", "app/near.x", "other/far.x"} {
			n := &graph.Node{ID: file + "::compute", Kind: graph.KindFunction, Name: "compute", FilePath: file, Language: language}
			g.AddNode(n)
			candidates = append(candidates, n)
		}
		call := &graph.Edge{From: "app/run.inc::compute", FilePath: "app/run.inc", To: "unresolved::compute", Kind: graph.EdgeCalls}
		want := candidates
		if own {
			want = candidates[:1]
		}
		r := New(g)
		assert.Equal(t, want, r.preferIncluded(call, candidates, false), language)
		if included := r.includedBy("app/run.inc"); own && assert.NotNil(t, included, language) {
			assert.Equal(t, language == "php", included.php, language)
		} else if !own {
			assert.Nil(t, included, language)
		}
	}
}
