package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestPythonModuleFileMatches(t *testing.T) {
	cases := []struct {
		path, module string
		want         bool
	}{
		{"shop/pricing.py", "shop.pricing", true},
		{"shop/pricing.pyi", "shop.pricing", true},
		{"shop/pricing/__init__.py", "shop.pricing", true},
		{"src/shop/pricing.py", "shop.pricing", true},
		{"repo/src/shop/pricing.py", "shop.pricing", true},
		{"pricing.py", "pricing", true},
		{"shop/pricing.py", "pricing", true}, // module reachable from a nested source root
		{"shop/mypricing.py", "shop.pricing", false},
		{"shop/pricing_util.py", "shop.pricing", false},
		{"other/pricing.py", "shop.pricing", false},
		{"shop/pricing.go", "shop.pricing", false},
		{"", "shop.pricing", false},
		{"shop/pricing.py", "", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, pythonModuleFileMatches(c.path, c.module), "%s vs %s", c.path, c.module)
	}
}

// seedPythonExternGraph builds a caller in tests/test_pricing.py plus the
// given definition nodes, and returns a resolver with the lookup cache warm.
func seedPythonExternGraph(t *testing.T, defs []*graph.Node, edges ...*graph.Edge) *Resolver {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: "tests/test_pricing.py::test_it", Kind: graph.KindFunction, Name: "test_it",
		FilePath: "tests/test_pricing.py", Language: "python"})
	for _, d := range defs {
		if d.Language == "" {
			d.Language = "python"
		}
		g.AddNode(d)
	}
	r := New(g)
	require.NoError(t, r.warmLookupCache(edges))
	return r
}

func pyCall(target string) *graph.Edge {
	return &graph.Edge{From: "tests/test_pricing.py::test_it", To: "unresolved::" + target,
		Kind: graph.EdgeCalls, FilePath: "tests/test_pricing.py", Line: 5}
}

func resolvePyExtern(r *Resolver, e *graph.Edge) *ResolveStats {
	stats := &ResolveStats{}
	r.resolveExtern(e, graph.UnresolvedName(e.To)[len("extern::"):], stats)
	return stats
}

var (
	applyDiscountFn = &graph.Node{ID: "src/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "src/shop/pricing.py"}
	cartType        = &graph.Node{ID: "src/shop/pricing.py::Cart", Kind: graph.KindType, Name: "Cart", FilePath: "src/shop/pricing.py"}
)

// `from shop.pricing import apply_discount; apply_discount()` lands on the
// function, including under a src/ layout.
func TestResolveExtern_PythonFromImportFunction(t *testing.T) {
	e := pyCall("extern::shop.pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::apply_discount", e.To)
	assert.Equal(t, 1, stats.Resolved)
	assert.Zero(t, stats.External)
}

// `from shop.pricing import apply_discount as discount; discount()` — the
// local alias is not the definition's name, so only the import path can find
// it.
func TestResolveExtern_PythonFromImportAlias(t *testing.T) {
	e := pyCall("extern::shop.pricing.apply_discount::discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::apply_discount", e.To)
}

// `from shop.pricing import Cart; Cart()` lands on the class.
func TestResolveExtern_PythonFromImportClass(t *testing.T) {
	e := pyCall("extern::shop.pricing.Cart::Cart")
	r := seedPythonExternGraph(t, []*graph.Node{cartType}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::Cart", e.To)
}

// `import shop.pricing as p; p.apply_discount()` and `from shop import pricing;
// pricing.apply_discount()` both carry the module path and the attribute.
func TestResolveExtern_PythonModuleAttributeCall(t *testing.T) {
	e := pyCall("extern::shop.pricing::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::apply_discount", e.To)
}

// A package's __init__.py is the module for `from pkg import helper`.
func TestResolveExtern_PythonPackageInit(t *testing.T) {
	helper := &graph.Node{ID: "pkg/__init__.py::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "pkg/__init__.py"}
	e := pyCall("extern::pkg.helper::helper")
	r := seedPythonExternGraph(t, []*graph.Node{helper}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "pkg/__init__.py::helper", e.To)
}

// An import binds module attributes, never class members: a method with the
// imported name must not be picked.
func TestResolveExtern_PythonIgnoresMethods(t *testing.T) {
	method := &graph.Node{ID: "src/shop/pricing.py::Cart.apply_discount", Kind: graph.KindMethod, Name: "apply_discount", FilePath: "src/shop/pricing.py"}
	e := pyCall("extern::shop.pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{method}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "dep::shop.pricing.apply_discount::apply_discount", e.To)
}

// A same-named function in an unrelated module is not the import's target;
// the edge keeps its external classification.
func TestResolveExtern_PythonWrongModuleStaysExternal(t *testing.T) {
	other := &graph.Node{ID: "src/shop/other.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "src/shop/other.py"}
	e := pyCall("extern::shop.pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{other}, e)

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "dep::shop.pricing.apply_discount::apply_discount", e.To)
	assert.Equal(t, 1, stats.External)
}

// Third-party imports with no first-party module stay external.
func TestResolveExtern_PythonThirdPartyStaysExternal(t *testing.T) {
	e := pyCall("extern::numpy.array::array")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "dep::numpy.array::array", e.To)
}

// Two same-repo files that both match the module path (e.g. a src/ copy and a
// build/ copy) are ambiguous: leave the edge rather than guess.
func TestResolveExtern_PythonAmbiguousModuleNotGuessed(t *testing.T) {
	copyFn := &graph.Node{ID: "build/lib/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "build/lib/shop/pricing.py"}
	e := pyCall("extern::shop.pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn, copyFn}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "dep::shop.pricing.apply_discount::apply_discount", e.To)
}

// When the module exists in the caller's repo and in another tracked repo,
// the caller's own copy wins and the edge is not marked cross-repo.
func TestResolveExtern_PythonPrefersCallerRepo(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "app/tests/test_pricing.py::test_it", Kind: graph.KindFunction, Name: "test_it",
		FilePath: "app/tests/test_pricing.py", RepoPrefix: "app", Language: "python"})
	g.AddNode(&graph.Node{ID: "app/src/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount",
		FilePath: "app/src/shop/pricing.py", RepoPrefix: "app", Language: "python"})
	g.AddNode(&graph.Node{ID: "fork/src/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount",
		FilePath: "fork/src/shop/pricing.py", RepoPrefix: "fork", Language: "python"})
	e := &graph.Edge{From: "app/tests/test_pricing.py::test_it", To: "unresolved::extern::shop.pricing.apply_discount::apply_discount",
		Kind: graph.EdgeCalls, FilePath: "app/tests/test_pricing.py", Line: 5}
	r := New(g)
	require.NoError(t, r.warmLookupCache([]*graph.Edge{e}))

	resolvePyExtern(r, e)
	assert.Equal(t, "app/src/shop/pricing.py::apply_discount", e.To)
	assert.False(t, e.CrossRepo)
}

// Non-Python callers keep the Go-shaped directory match untouched.
func TestResolveExtern_PythonStepSkipsOtherLanguages(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "cmd/main.go::main", Kind: graph.KindFunction, Name: "main", FilePath: "cmd/main.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "internal/shop/pricing.go::ApplyDiscount", Kind: graph.KindFunction, Name: "ApplyDiscount", FilePath: "internal/shop/pricing.go", Language: "go"})
	e := &graph.Edge{From: "cmd/main.go::main", To: "unresolved::extern::example.com/app/shop::ApplyDiscount",
		Kind: graph.EdgeCalls, FilePath: "cmd/main.go", Line: 3}
	r := New(g)
	require.NoError(t, r.warmLookupCache([]*graph.Edge{e}))

	resolvePyExtern(r, e)
	require.Equal(t, "internal/shop/pricing.go::ApplyDiscount", e.To)
}

func pyImport(target string) *graph.Edge {
	return &graph.Edge{From: "tests/test_pricing.py", To: "unresolved::" + target,
		Kind: graph.EdgeImports, FilePath: "tests/test_pricing.py", Line: 1}
}

// The per-name import edge of `from shop.pricing import apply_discount`
// lands on the definition, so find_usages and rename_symbol see the import
// line, not only the calls below it.
func TestResolveExtern_PythonFromImportEdgeLandsOnDefinition(t *testing.T) {
	e := pyImport("extern::shop.pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::apply_discount", e.To)
	assert.Equal(t, 1, stats.Resolved)
}

// A sibling script imported by its bare module name (`from pricing import
// apply_discount`, the script's own directory on sys.path) resolves too.
func TestResolveExtern_PythonSiblingModuleImportEdge(t *testing.T) {
	e := pyImport("extern::pricing.apply_discount::apply_discount")
	r := seedPythonExternGraph(t, []*graph.Node{applyDiscountFn}, e)

	resolvePyExtern(r, e)
	assert.Equal(t, "src/shop/pricing.py::apply_discount", e.To)
}

// A per-name import of a third-party name falls back to its module like
// the statement-level import edge, instead of a per-name `dep::` stub.
func TestResolveExtern_PythonUnresolvedFromImportEdgeFallsBackToModule(t *testing.T) {
	e := pyImport("extern::numpy.linalg.norm::norm")
	r := seedPythonExternGraph(t, nil, e)
	r.buildDirIndexes()

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "external::numpy.linalg", e.To)
	assert.Equal(t, 1, stats.External)

	// Calls keep their per-symbol stub.
	c := pyCall("extern::numpy.linalg.norm::norm")
	r = seedPythonExternGraph(t, nil, c)
	r.buildDirIndexes()
	resolvePyExtern(r, c)
	assert.Equal(t, "dep::numpy.linalg.norm::norm", c.To)
}

// A per-name import of a first-party name that is not a module-level
// function or class stays unresolved: `external::<mod>` would become
// `module::pypi:<top>` and record the package as a third-party dependency.
func TestResolveExtern_PythonLocalPackageNameStaysOffExternal(t *testing.T) {
	file := func(p string) *graph.Node {
		return &graph.Node{ID: p, Kind: graph.KindFile, Name: p, FilePath: p}
	}
	defs := []*graph.Node{
		file("app/main.py"),
		file("pkg/__init__.py"),
		file("pkg/submodule.py"),
		file("pkg/consts.py"),
		file("pkg/widgets.py"),
		file("scripts/common.py"),
		file("scripts/tool.py"),
		{ID: "pkg/consts.py::MAX_SIZE", Kind: graph.KindVariable, Name: "MAX_SIZE", FilePath: "pkg/consts.py"},
		// pkg/__init__.py re-exports it: `from .widgets import Widget`.
		{ID: "pkg/widgets.py::Widget", Kind: graph.KindType, Name: "Widget", FilePath: "pkg/widgets.py"},
		{ID: "scripts/common.py::LIMIT", Kind: graph.KindVariable, Name: "LIMIT", FilePath: "scripts/common.py"},
	}
	imp := func(from, target string) *graph.Edge {
		return &graph.Edge{From: from, To: "unresolved::" + target, Kind: graph.EdgeImports, FilePath: from, Line: 1}
	}
	for _, c := range []struct{ name, from, target string }{
		{"submodule", "app/main.py", "extern::pkg.submodule::submodule"},
		{"module-level constant", "app/main.py", "extern::pkg.consts.MAX_SIZE::MAX_SIZE"},
		{"class re-exported by __init__.py", "app/main.py", "extern::pkg.Widget::Widget"},
		{"sibling script constant", "scripts/tool.py", "extern::common.LIMIT::LIMIT"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := imp(c.from, c.target)
			r := seedPythonExternGraph(t, defs, e)
			r.buildDirIndexes()

			stats := resolvePyExtern(r, e)
			assert.Equal(t, "unresolved::"+c.target, e.To)
			assert.Equal(t, 1, stats.Unresolved)
		})
	}
}

func TestPythonFromImportModule(t *testing.T) {
	imp := &graph.Edge{Kind: graph.EdgeImports, FilePath: "app/x.py"}
	call := &graph.Edge{Kind: graph.EdgeCalls, FilePath: "app/x.py"}
	goImp := &graph.Edge{Kind: graph.EdgeImports, FilePath: "app/x.go"}

	mod, ok := pythonFromImportModule(imp, "a.b.f", "f")
	assert.True(t, ok)
	assert.Equal(t, "a.b", mod)
	_, ok = pythonFromImportModule(imp, "a.b.f", "g") // aliased call shape, not a per-name import
	assert.False(t, ok)
	_, ok = pythonFromImportModule(imp, "f", "f")
	assert.False(t, ok)
	_, ok = pythonFromImportModule(call, "a.b.f", "f")
	assert.False(t, ok)
	_, ok = pythonFromImportModule(goImp, "a.b.f", "f")
	assert.False(t, ok)
}

// A module with PEP 484 `@t.overload` declarations followed by the real
// implementation resolves to the implementation with the body (issue #2970).
func TestResolveExtern_PythonOverloadPicksImplementationBody(t *testing.T) {
	g := graph.New()
	ext := languages.NewPythonExtractor()
	files := map[string]string{
		"src/flask/cli.py": `import typing as t

@t.overload
def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = True) -> object: ...

@t.overload
def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = False) -> object | None: ...

def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = True) -> object | None:
    return (module_name, app_name, raise_if_not_found)
`,
		"tests/test_cli.py": `from flask.cli import locate_app

def test_locate():
    return locate_app("notanapp.py", None)
`,
	}
	for fp, code := range files {
		res, err := ext.Extract(fp, []byte(code))
		require.NoError(t, err)
		for _, n := range res.Nodes {
			g.AddNode(n)
		}
		for _, e := range res.Edges {
			g.AddEdge(e)
		}
	}

	r := New(g)
	r.ResolveAll()

	var callTargets []string
	for _, e := range g.GetOutEdges("tests/test_cli.py::test_locate") {
		if e.Kind == graph.EdgeCalls {
			callTargets = append(callTargets, e.To)
		}
	}
	require.Len(t, callTargets, 1)
	target := g.GetNode(callTargets[0])
	require.NotNil(t, target, "locate_app must resolve to an indexed node, got %q", callTargets[0])
	assert.Equal(t, "src/flask/cli.py", target.FilePath)
	assert.Equal(t, "locate_app", target.Name)
	assert.Equal(t, 9, target.StartLine, "must bind to the real implementation body, not an @t.overload stub")
}

// An overload-only file (such as a `.pyi` stub with no implementation body)
// must stay ambiguous rather than picking one of the overload stubs.
func TestResolveExtern_PythonOverloadOnlyStubStaysAmbiguous(t *testing.T) {
	t.Run("multiple overload stubs", func(t *testing.T) {
		stub1 := &graph.Node{ID: "src/pkg/mod.pyi::parse", Kind: graph.KindFunction, Name: "parse", FilePath: "src/pkg/mod.pyi", Meta: map[string]any{"py_overload": true}}
		stub2 := &graph.Node{ID: "src/pkg/mod.pyi::parse@L5", Kind: graph.KindFunction, Name: "parse", FilePath: "src/pkg/mod.pyi", Meta: map[string]any{"py_overload": true}}
		e := pyCall("extern::pkg.mod.parse::parse")
		r := seedPythonExternGraph(t, []*graph.Node{stub1, stub2}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "dep::pkg.mod.parse::parse", e.To)
		assert.Zero(t, stats.Resolved)
	})

	t.Run("single overload stub", func(t *testing.T) {
		stub := &graph.Node{ID: "src/pkg/mod.pyi::parse", Kind: graph.KindFunction, Name: "parse", FilePath: "src/pkg/mod.pyi", Meta: map[string]any{"py_overload": true}}
		e := pyCall("extern::pkg.mod.parse::parse")
		r := seedPythonExternGraph(t, []*graph.Node{stub}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "dep::pkg.mod.parse::parse", e.To)
		assert.Zero(t, stats.Resolved)
	})
}

// Multiple non-overload definitions in the same file, or definitions spread
// across distinct files matching the same module, stay ambiguous.
func TestResolveExtern_PythonOverloadAmbiguousCasesStayUnresolved(t *testing.T) {
	t.Run("multiple non-overload implementations in same file", func(t *testing.T) {
		stub := &graph.Node{ID: "src/pkg/mod.py::pick", Kind: graph.KindFunction, Name: "pick", FilePath: "src/pkg/mod.py", Meta: map[string]any{"py_overload": true}}
		impl1 := &graph.Node{ID: "src/pkg/mod.py::pick@L5", Kind: graph.KindFunction, Name: "pick", FilePath: "src/pkg/mod.py"}
		impl2 := &graph.Node{ID: "src/pkg/mod.py::pick@L9", Kind: graph.KindFunction, Name: "pick", FilePath: "src/pkg/mod.py"}
		e := pyCall("extern::pkg.mod.pick::pick")
		r := seedPythonExternGraph(t, []*graph.Node{stub, impl1, impl2}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "dep::pkg.mod.pick::pick", e.To)
		assert.Zero(t, stats.Resolved)
	})

	t.Run("distinct files in same repo stay ambiguous even with overload stub", func(t *testing.T) {
		stub := &graph.Node{ID: "src/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "src/shop/pricing.py", Meta: map[string]any{"py_overload": true}}
		impl := &graph.Node{ID: "src/shop/pricing.py::apply_discount@L6", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "src/shop/pricing.py"}
		copyFn := &graph.Node{ID: "build/lib/shop/pricing.py::apply_discount", Kind: graph.KindFunction, Name: "apply_discount", FilePath: "build/lib/shop/pricing.py"}
		e := pyCall("extern::shop.pricing.apply_discount::apply_discount")
		r := seedPythonExternGraph(t, []*graph.Node{stub, impl, copyFn}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "dep::shop.pricing.apply_discount::apply_discount", e.To)
		assert.Zero(t, stats.Resolved)
	})
}

// When both the caller's repo and another tracked repo define an overloaded
// function, the caller's own implementation body wins without CrossRepo.
func TestResolveExtern_PythonOverloadPrefersCallerRepo(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "app/tests/test_cli.py::test_it", Kind: graph.KindFunction, Name: "test_it",
		FilePath: "app/tests/test_cli.py", RepoPrefix: "app", Language: "python"})
	g.AddNode(&graph.Node{ID: "app/src/flask/cli.py::locate_app", Kind: graph.KindFunction, Name: "locate_app",
		FilePath: "app/src/flask/cli.py", RepoPrefix: "app", Language: "python", Meta: map[string]any{"py_overload": true}})
	g.AddNode(&graph.Node{ID: "app/src/flask/cli.py::locate_app@L10", Kind: graph.KindFunction, Name: "locate_app",
		FilePath: "app/src/flask/cli.py", RepoPrefix: "app", Language: "python"})
	g.AddNode(&graph.Node{ID: "fork/src/flask/cli.py::locate_app", Kind: graph.KindFunction, Name: "locate_app",
		FilePath: "fork/src/flask/cli.py", RepoPrefix: "fork", Language: "python"})
	e := &graph.Edge{From: "app/tests/test_cli.py::test_it", To: "unresolved::extern::flask.cli.locate_app::locate_app",
		Kind: graph.EdgeCalls, FilePath: "app/tests/test_cli.py", Line: 5}
	r := New(g)
	require.NoError(t, r.warmLookupCache([]*graph.Edge{e}))

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "app/src/flask/cli.py::locate_app@L10", e.To)
	assert.Equal(t, 1, stats.Resolved)
	assert.False(t, e.CrossRepo)
}

// seedPythonExternGraphWithFiles builds a caller in callerPath (plus KindFile
// nodes so resolvePythonDottedImport / dirIndex see the indexed layout) and
// returns a resolver with both dirIndex and lookup cache warm.
func seedPythonExternGraphWithFiles(t *testing.T, callerPath, repoPrefix string, files []string, defs []*graph.Node, edges ...*graph.Edge) *Resolver {
	t.Helper()
	g := graph.New()
	callerID := callerPath + "::test_it"
	g.AddNode(&graph.Node{ID: callerPath, Kind: graph.KindFile, Name: callerPath, FilePath: callerPath, RepoPrefix: repoPrefix, Language: "python"})
	g.AddNode(&graph.Node{ID: callerID, Kind: graph.KindFunction, Name: "test_it", FilePath: callerPath, RepoPrefix: repoPrefix, Language: "python"})
	for _, fp := range files {
		g.AddNode(&graph.Node{ID: fp, Kind: graph.KindFile, Name: fp, FilePath: fp, RepoPrefix: repoPrefix, Language: "python"})
	}
	for _, d := range defs {
		if d.Language == "" {
			d.Language = "python"
		}
		if d.RepoPrefix == "" {
			d.RepoPrefix = repoPrefix
		}
		g.AddNode(d)
	}
	r := New(g)
	r.buildDirIndexes()
	require.NoError(t, r.warmLookupCache(edges))
	return r
}

// `import flask; flask.json.dumps(dt)` carries Meta["py_attr_path"]="json" on
// `extern::flask::dumps` and resolves to `dumps` in `src/flask/json/__init__.py`
// (directly or via __init__.py re-export).
func TestResolveExtern_PythonSubmoduleAttrPath(t *testing.T) {
	t.Run("direct definition in submodule package", func(t *testing.T) {
		dumps := &graph.Node{ID: "src/flask/json/__init__.py::dumps", Kind: graph.KindFunction, Name: "dumps", FilePath: "src/flask/json/__init__.py"}
		e := &graph.Edge{
			From: "tests/test_json.py::test_it", To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: "tests/test_json.py", Line: 5,
			Meta: map[string]any{"py_import_path": "flask", "py_attr_path": "json"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_json.py", "",
			[]string{"src/flask/__init__.py", "src/flask/json/__init__.py"},
			[]*graph.Node{dumps}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "src/flask/json/__init__.py::dumps", e.To)
		assert.Equal(t, 1, stats.Resolved)
	})

	t.Run("re-exported definition in submodule package", func(t *testing.T) {
		dumps := &graph.Node{ID: "src/flask/json/provider.py::dumps", Kind: graph.KindFunction, Name: "dumps", FilePath: "src/flask/json/provider.py"}
		e := &graph.Edge{
			From: "tests/test_json.py::test_it", To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: "tests/test_json.py", Line: 5,
			Meta: map[string]any{"py_import_path": "flask", "py_attr_path": "json"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_json.py", "",
			[]string{"src/flask/__init__.py", "src/flask/json/provider.py"},
			[]*graph.Node{dumps}, e)
		r.graph.AddNode(&graph.Node{
			ID: "src/flask/json/__init__.py", Kind: graph.KindFile, Name: "src/flask/json/__init__.py",
			FilePath: "src/flask/json/__init__.py", Language: "python",
			Meta: map[string]any{graph.PyReexportsMeta: map[string]any{"dumps": "./src/flask/json/provider#dumps"}},
		})
		r.buildDirIndexes()

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "src/flask/json/provider.py::dumps", e.To)
		assert.Equal(t, 1, stats.Resolved)
	})
}

// `pkg.Cls.method()` and `models.User.create()` must never bind to class Cls /
// User via the `from a.b import f` second reading, and outside chains like
// `datetime.datetime.now()`, `os.path.join()`, and `pd.DataFrame.from_dict()`
// keep their original classification.
func TestResolveExtern_PythonAttrPathGuards(t *testing.T) {
	t.Run("pkg.Cls.method does not bind to class Cls", func(t *testing.T) {
		cls := &graph.Node{ID: "pkg/__init__.py::Cls", Kind: graph.KindType, Name: "Cls", FilePath: "pkg/__init__.py"}
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::pkg::method",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
			Meta: map[string]any{"py_import_path": "pkg", "py_attr_path": "Cls"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "",
			[]string{"pkg/__init__.py"},
			[]*graph.Node{cls}, e)

		stats := resolvePyExtern(r, e)
		assert.NotEqual(t, "pkg/__init__.py::Cls", e.To)
		assert.Equal(t, "unresolved::extern::pkg::method", e.To)
		assert.Zero(t, stats.Resolved)
		assert.Equal(t, 1, stats.Unresolved)
	})

	t.Run("models.User.create does not bind to class User", func(t *testing.T) {
		user := &graph.Node{ID: "app/models.py::User", Kind: graph.KindType, Name: "User", FilePath: "app/models.py"}
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::app.models::create",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
			Meta: map[string]any{"py_import_path": "app.models", "py_attr_path": "User"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "",
			[]string{"app/__init__.py", "app/models.py"},
			[]*graph.Node{user}, e)

		stats := resolvePyExtern(r, e)
		assert.NotEqual(t, "app/models.py::User", e.To)
		assert.Equal(t, "unresolved::extern::app.models::create", e.To)
		assert.Zero(t, stats.Resolved)
		assert.Equal(t, 1, stats.Unresolved)
	})

	t.Run("datetime.datetime.now stays stdlib", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::datetime::now",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
			Meta: map[string]any{"py_import_path": "datetime", "py_attr_path": "datetime"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "", nil, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "stdlib::datetime::now", e.To)
		assert.Equal(t, 1, stats.External)
	})

	t.Run("os.path.join stays stdlib", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::os::join",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
			Meta: map[string]any{"py_import_path": "os", "py_attr_path": "path"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "", nil, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "stdlib::os::join", e.To)
		assert.Equal(t, 1, stats.External)
	})

	t.Run("pd.DataFrame.from_dict keeps pandas module", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::pandas::from_dict",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
			Meta: map[string]any{"py_import_path": "pandas", "py_attr_path": "DataFrame"},
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "", nil, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "stdlib::pandas::from_dict", e.To)
		assert.Equal(t, 1, stats.External)
	})
}

// Narrow in-repo call check: unresolved calls into an indexed first-party
// package/module stay unresolved, while a `json/` package, a sibling
// `logging.py`, and `integrations/flask.py` keep their outside targets.
func TestResolveExtern_PythonCallInRepoNarrowCheck(t *testing.T) {
	t.Run("in-repo package call stays unresolved", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::flask.missing::missing",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "",
			[]string{"src/flask/__init__.py"}, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "unresolved::extern::flask.missing::missing", e.To)
		assert.Equal(t, 1, stats.Unresolved)
		assert.Zero(t, stats.External)
	})

	t.Run("in-repo single-file module call stays unresolved", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::mymod.missing::missing",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "",
			[]string{"mymod.py"}, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "unresolved::extern::mymod.missing::missing", e.To)
		assert.Equal(t, 1, stats.Unresolved)
		assert.Zero(t, stats.External)
	})

	t.Run("in-repo prefixed root-level single-file module stays unresolved", func(t *testing.T) {
		e := &graph.Edge{
			From: "repo/tests/test_use.py::test_it", To: "unresolved::extern::mymod.missing::missing",
			Kind: graph.EdgeCalls, FilePath: "repo/tests/test_use.py", Line: 5,
		}
		r := seedPythonExternGraphWithFiles(t, "repo/tests/test_use.py", "repo",
			[]string{"repo/mymod.py"}, nil, e)

		file, firstParty := r.resolvePythonDottedImport("mymod", "repo")
		assert.Equal(t, "repo/mymod.py", file)
		assert.True(t, firstParty)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "unresolved::extern::mymod.missing::missing", e.To)
		assert.Equal(t, 1, stats.Unresolved)
		assert.Zero(t, stats.External)
	})

	t.Run("negative: json/ package keeps stdlib json target", func(t *testing.T) {
		e := &graph.Edge{
			From: "tests/test_use.py::test_it", To: "unresolved::extern::json::dumps",
			Kind: graph.EdgeCalls, FilePath: "tests/test_use.py", Line: 5,
		}
		r := seedPythonExternGraphWithFiles(t, "tests/test_use.py", "",
			[]string{"json/__init__.py", "app/json/__init__.py"}, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "stdlib::json::dumps", e.To)
		assert.Equal(t, 1, stats.External)
	})

	t.Run("negative: sibling logging.py keeps stdlib logging target", func(t *testing.T) {
		e := &graph.Edge{
			From: "src/flask/app.py::test_it", To: "unresolved::extern::logging::getLogger",
			Kind: graph.EdgeCalls, FilePath: "src/flask/app.py", Line: 5,
		}
		r := seedPythonExternGraphWithFiles(t, "src/flask/app.py", "",
			[]string{"src/flask/__init__.py", "src/flask/logging.py"}, nil, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "stdlib::logging::getLogger", e.To)
		assert.Equal(t, 1, stats.External)
	})

	t.Run("negative: integrations/flask.py keeps outside flask target", func(t *testing.T) {
		eQual := &graph.Edge{
			From: "integrations/flask.py::test_it", To: "unresolved::extern::flask::Flask",
			Kind: graph.EdgeCalls, FilePath: "integrations/flask.py", Line: 5,
		}
		eFrom := &graph.Edge{
			From: "integrations/flask.py::test_it", To: "unresolved::extern::flask.redirect::redirect",
			Kind: graph.EdgeCalls, FilePath: "integrations/flask.py", Line: 6,
		}
		r := seedPythonExternGraphWithFiles(t, "integrations/flask.py", "",
			[]string{"integrations/__init__.py", "integrations/flask.py"}, nil, eQual, eFrom)

		stats := resolvePyExtern(r, eQual)
		assert.Equal(t, "stdlib::flask::Flask", eQual.To)
		assert.Equal(t, 1, stats.External)

		stats = resolvePyExtern(r, eFrom)
		assert.Equal(t, "dep::flask.redirect::redirect", eFrom.To)
		assert.Equal(t, 1, stats.External)
	})
}

func TestResolvePythonSubmoduleBelowLib(t *testing.T) {
	t.Run("package below lib/ resolves submodule function and re-export", func(t *testing.T) {
		resolveLambda := &graph.Node{
			ID: "repo/lib/sqlalchemy/testing/util.py::resolve_lambda", Kind: graph.KindFunction,
			Name: "resolve_lambda", FilePath: "repo/lib/sqlalchemy/testing/util.py", RepoPrefix: "repo",
		}
		skipTest := &graph.Node{
			ID: "repo/lib/sqlalchemy/testing/config_impl.py::skip_test", Kind: graph.KindFunction,
			Name: "skip_test", FilePath: "repo/lib/sqlalchemy/testing/config_impl.py", RepoPrefix: "repo",
		}
		configInit := &graph.Node{
			ID: "repo/lib/sqlalchemy/testing/config/__init__.py", Kind: graph.KindFile,
			Name: "__init__.py", FilePath: "repo/lib/sqlalchemy/testing/config/__init__.py", RepoPrefix: "repo",
			Meta: map[string]any{
				graph.PyReexportsMeta: map[string]any{
					"skip_test": "sqlalchemy.testing.config_impl#skip_test",
				},
			},
		}
		eUtil := &graph.Edge{
			From: "repo/test/test_suite.py::test_it", To: "unresolved::extern::sqlalchemy.testing::resolve_lambda",
			Kind: graph.EdgeCalls, FilePath: "repo/test/test_suite.py", Line: 5,
			Meta: map[string]any{"py_import_path": "sqlalchemy.testing", "py_attr_path": "util"},
		}
		eConfig := &graph.Edge{
			From: "repo/test/test_suite.py::test_it", To: "unresolved::extern::sqlalchemy.testing::skip_test",
			Kind: graph.EdgeCalls, FilePath: "repo/test/test_suite.py", Line: 6,
			Meta: map[string]any{"py_import_path": "sqlalchemy.testing", "py_attr_path": "config"},
		}
		r := seedPythonExternGraphWithFiles(t, "repo/test/test_suite.py", "repo",
			[]string{
				"repo/lib/sqlalchemy/__init__.py",
				"repo/lib/sqlalchemy/testing/__init__.py",
				"repo/lib/sqlalchemy/testing/util.py",
				"repo/lib/sqlalchemy/testing/config_impl.py",
			},
			[]*graph.Node{resolveLambda, skipTest, configInit}, eUtil, eConfig)

		stats := resolvePyExtern(r, eUtil)
		assert.Equal(t, resolveLambda.ID, eUtil.To)
		assert.Equal(t, 1, stats.Resolved)

		stats = resolvePyExtern(r, eConfig)
		assert.Equal(t, skipTest.ID, eConfig.To)
		assert.Equal(t, 1, stats.Resolved)
	})

	t.Run("negative: stdlib chain does not fall back to lib/ file", func(t *testing.T) {
		fakeJoin := &graph.Node{
			ID: "repo/lib/os/path/__init__.py::join", Kind: graph.KindFunction,
			Name: "join", FilePath: "repo/lib/os/path/__init__.py", RepoPrefix: "repo",
		}
		e := &graph.Edge{
			From: "repo/test/test_suite.py::test_it", To: "unresolved::extern::os::join",
			Kind: graph.EdgeCalls, FilePath: "repo/test/test_suite.py", Line: 5,
			Meta: map[string]any{"py_import_path": "os", "py_attr_path": "path"},
		}
		r := seedPythonExternGraphWithFiles(t, "repo/test/test_suite.py", "repo",
			[]string{"repo/lib/os/path/__init__.py"}, []*graph.Node{fakeJoin}, e)

		stats := resolvePyExtern(r, e)
		assert.Equal(t, "repo::stdlib::os::join", e.To)
		assert.Equal(t, 1, stats.External)
	})
}

func TestResolvePythonNestedClassInModule(t *testing.T) {
	collector := &graph.Node{
		ID: "repo/src/_pytest/nodes.py::Collector", Kind: graph.KindType,
		Name: "Collector", FilePath: "repo/src/_pytest/nodes.py", RepoPrefix: "repo",
		StartLine: 10, EndLine: 30,
	}
	collectError := &graph.Node{
		ID: "repo/src/_pytest/nodes.py::CollectError", Kind: graph.KindType,
		Name: "CollectError", FilePath: "repo/src/_pytest/nodes.py", RepoPrefix: "repo",
		StartLine: 12, EndLine: 15,
	}
	otherCls := &graph.Node{
		ID: "repo/src/_pytest/nodes.py::Other", Kind: graph.KindType,
		Name: "Other", FilePath: "repo/src/_pytest/nodes.py", RepoPrefix: "repo",
		StartLine: 35, EndLine: 45,
	}
	collectMethod := &graph.Node{
		ID: "repo/src/_pytest/nodes.py::Collector.collect", Kind: graph.KindMethod,
		Name: "collect", FilePath: "repo/src/_pytest/nodes.py", RepoPrefix: "repo",
		StartLine: 18, EndLine: 22,
	}

	eNested := &graph.Edge{
		From: "repo/testing/test_nodes.py::test_it", To: "unresolved::extern::_pytest.nodes::CollectError",
		Kind: graph.EdgeCalls, FilePath: "repo/testing/test_nodes.py", Line: 5,
		Meta: map[string]any{"py_import_path": "_pytest.nodes", "py_attr_path": "Collector"},
	}
	eWrongOuter := &graph.Edge{
		From: "repo/testing/test_nodes.py::test_it", To: "unresolved::extern::_pytest.nodes::CollectError",
		Kind: graph.EdgeCalls, FilePath: "repo/testing/test_nodes.py", Line: 6,
		Meta: map[string]any{"py_import_path": "_pytest.nodes", "py_attr_path": "Other"},
	}
	eMethod := &graph.Edge{
		From: "repo/testing/test_nodes.py::test_it", To: "unresolved::extern::_pytest.nodes::collect",
		Kind: graph.EdgeCalls, FilePath: "repo/testing/test_nodes.py", Line: 7,
		Meta: map[string]any{"py_import_path": "_pytest.nodes", "py_attr_path": "Collector"},
	}
	r := seedPythonExternGraphWithFiles(t, "repo/testing/test_nodes.py", "repo",
		[]string{"repo/src/_pytest/__init__.py", "repo/src/_pytest/nodes.py"},
		[]*graph.Node{collector, collectError, otherCls, collectMethod},
		eNested, eWrongOuter, eMethod)

	stats := resolvePyExtern(r, eNested)
	assert.Equal(t, collectError.ID, eNested.To)
	assert.Equal(t, 1, stats.Resolved)

	stats = resolvePyExtern(r, eWrongOuter)
	assert.Equal(t, "unresolved::extern::_pytest.nodes::CollectError", eWrongOuter.To)
	assert.Equal(t, 1, stats.Unresolved)

	stats = resolvePyExtern(r, eMethod)
	assert.Equal(t, "unresolved::extern::_pytest.nodes::collect", eMethod.To)
	assert.Equal(t, 1, stats.Unresolved)
}

func TestEdgeShapeSeparatesPythonAttrPath(t *testing.T) {
	r := New(graph.New())
	mk := func(attrPath string) *graph.Edge {
		meta := map[string]any{"py_import_path": "flask"}
		if attrPath != "" {
			meta["py_attr_path"] = attrPath
		}
		return &graph.Edge{
			From: "repo/app.py::use", To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: "repo/app.py", Line: 5, Meta: meta,
		}
	}
	sBare := r.edgeShape(mk(""))
	sJSON := r.edgeShape(mk("json"))
	sOther := r.edgeShape(mk("other"))
	assert.NotEqual(t, sBare, sJSON)
	assert.NotEqual(t, sJSON, sOther)
	assert.NotEqual(t, sBare, sOther)
}

func TestResolvePythonFirstPartySkipsSuffixFallback(t *testing.T) {
	// When the top-level package lives under an import root (`django/` at repo
	// root) and its submodule `checks.py` is absent, a suffix match under
	// `build/lib/` must not be bound, while nested classes in an existing module
	// still resolve.
	buildCopy := &graph.Node{
		ID: "repo/build/lib/django/contrib/admin/checks.py::check_dependencies", Kind: graph.KindFunction,
		Name: "check_dependencies", FilePath: "repo/build/lib/django/contrib/admin/checks.py", RepoPrefix: "repo",
	}
	e := &graph.Edge{
		From: "repo/tests/test_admin.py::test_it", To: "unresolved::extern::django.contrib.admin::check_dependencies",
		Kind: graph.EdgeCalls, FilePath: "repo/tests/test_admin.py", Line: 5,
		Meta: map[string]any{"py_import_path": "django.contrib.admin", "py_attr_path": "checks"},
	}
	r := seedPythonExternGraphWithFiles(t, "repo/tests/test_admin.py", "repo",
		[]string{
			"repo/django/__init__.py",
			"repo/django/contrib/__init__.py",
			"repo/django/contrib/admin/__init__.py",
			"repo/build/lib/django/contrib/admin/checks.py",
		},
		[]*graph.Node{buildCopy}, e)

	stats := resolvePyExtern(r, e)
	assert.Equal(t, "unresolved::extern::django.contrib.admin::check_dependencies", e.To)
	assert.Equal(t, 1, stats.Unresolved)
}

func TestImportedDirForSpecPython(t *testing.T) {
	t.Run("unique lib/ match returns dir and memoizes", func(t *testing.T) {
		r := seedPythonExternGraphWithFiles(t, "repo/test/test_suite.py", "repo",
			[]string{
				"repo/lib/sqlalchemy/__init__.py",
				"repo/lib/sqlalchemy/testing/__init__.py",
				"repo/lib/sqlalchemy/testing/util.py",
			}, nil)
		assert.Equal(t, "repo/lib/sqlalchemy/testing", r.importedDirForSpec("repo/test/test_suite.py", "sqlalchemy.testing.util"))
		v, ok := r.pythonImportedDirMemo.Load("repo\x00sqlalchemy.testing.util")
		require.True(t, ok)
		assert.Equal(t, "repo/lib/sqlalchemy/testing", v)

		// Third-party miss also memoizes empty result.
		assert.Equal(t, "", r.importedDirForSpec("repo/test/test_suite.py", "thirdparty.missing.mod"))
		v, ok = r.pythonImportedDirMemo.Load("repo\x00thirdparty.missing.mod")
		require.True(t, ok)
		assert.Equal(t, "", v)
	})

	t.Run("multiple suffix copies return empty instead of picking first", func(t *testing.T) {
		r := seedPythonExternGraphWithFiles(t, "repo/test/test_suite.py", "repo",
			[]string{
				"repo/lib/pkg/sub.py",
				"repo/tests/fixtures/pkg/sub.py",
			}, nil)
		assert.Equal(t, "", r.importedDirForSpec("repo/test/test_suite.py", "pkg.sub"))
	})

	t.Run("pyi stub beside module or __init__ in same folder is not ambiguous", func(t *testing.T) {
		r := seedPythonExternGraphWithFiles(t, "repo/test/test_suite.py", "repo",
			[]string{
				"repo/lib/pkg/sub.py",
				"repo/lib/pkg/sub.pyi",
				"repo/lib/pkg/subpkg/__init__.py",
				"repo/lib/pkg/subpkg/__init__.pyi",
			}, nil)
		assert.Equal(t, "repo/lib/pkg", r.importedDirForSpec("repo/test/test_suite.py", "pkg.sub"))
		assert.Equal(t, "repo/lib/pkg/subpkg", r.importedDirForSpec("repo/test/test_suite.py", "pkg.subpkg"))
	})

	t.Run("firstParty package misses do not fall back to build copy", func(t *testing.T) {
		r := seedPythonExternGraphWithFiles(t, "repo/tests/test_admin.py", "repo",
			[]string{
				"repo/django/__init__.py",
				"repo/django/contrib/__init__.py",
				"repo/django/contrib/admin/__init__.py",
				"repo/build/lib/django/contrib/admin/checks.py",
			}, nil)
		assert.Equal(t, "", r.importedDirForSpec("repo/tests/test_admin.py", "django.contrib.admin.checks"))
	})
}
