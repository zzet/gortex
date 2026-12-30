//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestIndex_PythonAbsoluteImportCallsResolve indexes a src/-layout package and
// a pytest file that imports from it by absolute module path. Calls through
// `from shop.pricing import ...` must land on the first-party definitions — not
// on `dep::` stubs — so get_callers, get_test_targets and the untested
// analysis see the test.
func TestIndex_PythonAbsoluteImportCallsResolve(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"src/shop/__init__.py": "",
		"src/shop/pricing.py": `def apply_discount(price):
    return price * 0.9


def full_price(price):
    return apply_discount(price) / 0.9


class Cart:
    def total(self):
        return 0
`,
		"tests/test_pricing.py": `import shop.pricing as pricing_mod
from shop.pricing import Cart, apply_discount
from shop.pricing import full_price as full


def test_discount():
    assert apply_discount(100) == 90


def test_full_price_alias():
    assert full(100) == 100


def test_module_attr():
    assert pricing_mod.apply_discount(100) == 90


def test_cart():
    assert Cart().total() == 0
`,
	}
	for rel, src := range files {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	hasEdge := func(from string, kind graph.EdgeKind, to string) bool {
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == kind && e.To == to {
				return true
			}
		}
		return false
	}
	cases := []struct{ test, target string }{
		{"tests/test_pricing.py::test_discount", "src/shop/pricing.py::apply_discount"},
		{"tests/test_pricing.py::test_full_price_alias", "src/shop/pricing.py::full_price"},
		{"tests/test_pricing.py::test_module_attr", "src/shop/pricing.py::apply_discount"},
		{"tests/test_pricing.py::test_cart", "src/shop/pricing.py::Cart"},
	}
	for _, c := range cases {
		require.True(t, hasEdge(c.test, graph.EdgeCalls, c.target), "%s must call %s", c.test, c.target)
		require.True(t, hasEdge(c.test, graph.EdgeTests, c.target), "%s must test %s", c.test, c.target)
	}
}

// `import shop.pricing` makes the package and the module available: a call
// through `shop` is one into __init__.py (#3183).
func TestIndex_PythonDottedImportReachesPackageAndModule(t *testing.T) {
	dir := t.TempDir()
	for rel, src := range map[string]string{
		"shop/__init__.py": "def setup():\n    return 1\n",
		"shop/pricing.py":  "def setup():\n    return 2\n",
		"main.py":          "import shop.pricing\n\n\ndef package():\n    return shop.setup()\n\n\ndef module():\n    return shop.pricing.setup()\n",
	} {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	check := func(stage string) {
		for from, want := range map[string]string{
			"main.py::package": "shop/__init__.py::setup",
			"main.py::module":  "shop/pricing.py::setup",
		} {
			var calls []string
			for _, e := range g.GetOutEdges(from) {
				if e.Kind == graph.EdgeCalls {
					calls = append(calls, e.To)
				}
			}
			require.Equal(t, []string{want}, calls, stage+": "+from)
		}
	}
	check("fresh index")

	// Saving the caller resolves through the narrower save pass.
	caller := filepath.Join(dir, "main.py")
	src, err := os.ReadFile(caller)
	require.NoError(t, err)
	writeFile(t, caller, "# edited\n"+string(src))
	require.NoError(t, idx.IndexFile(caller))
	check("caller save")
}

// TestIndex_PythonLocalPackageImportsStayOffPyPI indexes a local package and
// importers of the names resolvePythonModuleExtern cannot bind: a submodule,
// a module-level constant and a sibling script's constant. Their per-name
// import edges stay unresolved through resolution and module attribution, so
// none records the local package as a pypi dependency; a class re-exported by
// __init__.py binds to its definition, and a third-party name still lands on
// its pypi module.
func TestIndex_PythonLocalPackageImportsStayOffPyPI(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"pkg/__init__.py":   "from .widgets import Widget\n",
		"pkg/submodule.py":  "def run():\n    return 1\n",
		"pkg/consts.py":     "MAX_SIZE = 10\n",
		"pkg/widgets.py":    "class Widget:\n    pass\n",
		"app/main.py":       "from pkg.consts import MAX_SIZE\nfrom pkg import Widget\nfrom requests import get\n\n\ndef main():\n    return Widget(), MAX_SIZE, get\n",
		"app/sub_only.py":   "from pkg import submodule\n\n\ndef go():\n    return submodule.run()\n",
		"scripts/common.py": "LIMIT = 3\n",
		"scripts/tool.py":   "from common import LIMIT\n\nprint(LIMIT)\n",
	}
	for rel, src := range files {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	edgesTo := func(from string, kind graph.EdgeKind) []string {
		var out []string
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == kind {
				out = append(out, e.To)
			}
		}
		return out
	}
	for _, c := range []struct{ file, target string }{
		{"app/sub_only.py", "unresolved::extern::pkg.submodule::submodule"},
		{"app/main.py", "unresolved::extern::pkg.consts.MAX_SIZE::MAX_SIZE"},
		{"app/main.py", "pkg/widgets.py::Widget"},
		{"scripts/tool.py", "unresolved::extern::common.LIMIT::LIMIT"},
	} {
		require.Contains(t, edgesTo(c.file, graph.EdgeImports), c.target, "per-name import edge of %s", c.file)
	}
	// `from pkg import submodule` is the only import of sub_only.py: nothing
	// there may name the local package as a pypi module.
	for _, kind := range []graph.EdgeKind{graph.EdgeImports, graph.EdgeDependsOnModule} {
		require.NotContains(t, edgesTo("app/sub_only.py", kind), "module::pypi:pkg", "%s edge of sub_only.py", kind)
	}
	require.Contains(t, edgesTo("app/main.py", graph.EdgeImports), "module::pypi:requests")
	// The statement-level edge of `from pkg.consts import MAX_SIZE` names the
	// dotted module, which lands on its file; it used to fall through to an
	// external stub that attribution recorded as `module::pypi:pkg` (#3074).
	require.Contains(t, edgesTo("app/main.py", graph.EdgeImports), "pkg/consts.py")
	for _, kind := range []graph.EdgeKind{graph.EdgeImports, graph.EdgeDependsOnModule} {
		require.NotContains(t, edgesTo("app/main.py", kind), "module::pypi:pkg", "%s edge of main.py", kind)
	}
}

// Saving a changed import must move both the binding and its calls, even
// when the old module still defines a function with the same name (#3309).
func TestPythonSaveRetargetsImport(t *testing.T) {
	const before = "pkg.area"
	const after = "other.decoy"
	const caller = "repo/app.py"
	source := func(module string) string {
		return "from " + module + " import helper\n" +
			"from " + module + " import helper as renamed\n" +
			"import " + module + " as lib\n\n" +
			"def direct(): return helper()\n" +
			"def alias(): return renamed()\n" +
			"def qualified(): return lib.helper()\n"
	}
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"single", "batch"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				app := filepath.Join(root, "app.py")
				dest := filepath.Join(root, "other/decoy.py")
				writeFileMk(t, filepath.Join(root, "pkg/__init__.py"), "")
				writeFileMk(t, filepath.Join(root, "other/__init__.py"), "")
				writeFileMk(t, filepath.Join(root, "pkg/area.py"), "def helper(): return 1\n")
				writeFileMk(t, dest, "def helper(): return 2\n")
				writeFileMk(t, app, source(before))
				store, idx := indexPythonRepo(t, backend, root)
				check := func(want, stale string) {
					t.Helper()
					imports := revisionCallTargets(store, caller, graph.EdgeImports)
					require.Contains(t, imports, want)
					require.NotContains(t, imports, stale)
					for _, fn := range []string{"direct", "alias", "qualified"} {
						require.Equal(t, []string{want}, pythonCallTargets(store, caller+"::"+fn), fn)
					}
				}
				const oldID, newID = "repo/pkg/area.py::helper", "repo/other/decoy.py::helper"
				check(oldID, newID)
				bumpMtime(t, app, source(after))
				if mode == "single" {
					require.NoError(t, idx.IndexFile(app))
				} else {
					bumpMtime(t, dest, "def helper(): return 3\n")
					_, err := idx.IncrementalReindexPaths(root, []string{app, dest})
					require.NoError(t, err)
				}
				check(newID, oldID)
			})
		}
	}
}

func TestPythonSaveKeepsUnchangedImportProvenance(t *testing.T) {
	const src = "from util import helper\n\ndef run(): return helper()\n"
	const caller = "repo/app.py::run"
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			app := filepath.Join(root, "app.py")
			writeFileMk(t, filepath.Join(root, "util.py"), "def helper(): return 1\n")
			writeFileMk(t, app, src)
			store, idx := indexPythonRepo(t, backend, root)
			edge := callEdgeFrom(t, store, caller)
			require.Equal(t, "util.helper", edge.Meta["py_import_path"])
			require.True(t, store.SetEdgeProvenance(edge, graph.OriginLSPResolved))

			bumpMtime(t, app, "import os\n"+src)
			require.NoError(t, idx.IndexFile(app))
			kept := callEdgeFrom(t, store, caller)
			require.Equal(t, "repo/util.py::helper", kept.To)
			require.Equal(t, graph.OriginLSPResolved, kept.Origin)
			require.Equal(t, "util.helper", kept.Meta["py_import_path"])
		})
	}
}

// The type check adds the method that `Shop.open()` calls as a link of its own.
// A save keeps it while the import stays, also if the imported name is a
// variable, and drops it once the class comes from another module.
func TestPythonSaveKeepsMethodOfImportedClass(t *testing.T) {
	const caller = "repo/app.py::run"
	const method = "repo/util.py::Shop.open"
	source := func(module, name string) string {
		return "from " + module + " import " + name + "\n\ndef run():\n    return " + name + ".open()\n"
	}
	const class = "class Shop:\n    @classmethod\n    def open(cls): return cls()\n\nshop = Shop()\n"
	for _, name := range []string{"Shop", "shop"} {
		for _, mode := range []string{"single", "batch"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				app, util := filepath.Join(root, "app.py"), filepath.Join(root, "util.py")
				writeFileMk(t, util, class)
				writeFileMk(t, filepath.Join(root, "other.py"), class)
				writeFileMk(t, app, source("util", name))
				store, idx := indexPythonRepo(t, "sqlite", root)
				store.AddEdge(&graph.Edge{
					From: caller, To: method, Kind: graph.EdgeCalls,
					FilePath: "repo/app.py", Line: 4, Origin: graph.OriginASTResolved,
				})
				save := func(content string) {
					t.Helper()
					bumpMtime(t, app, content)
					if mode == "single" {
						require.NoError(t, idx.IndexFile(app))
						return
					}
					bumpMtime(t, util, class+"\n")
					_, err := idx.IncrementalReindexPaths(root, []string{app, util})
					require.NoError(t, err)
				}
				save("import os\n" + source("util", name))
				require.Contains(t, pythonCallTargets(store, caller), method)
				save(source("util", name))
				require.Contains(t, pythonCallTargets(store, caller), method)
				save(source("other", name))
				require.NotContains(t, pythonCallTargets(store, caller), method)
			})
		}
	}
}
