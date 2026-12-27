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
