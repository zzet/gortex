package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func pyEdgeTargets(edges []*graph.Edge, kind graph.EdgeKind) []string {
	var out []string
	for _, e := range edges {
		if e.Kind == kind {
			out = append(out, e.To)
		}
	}
	return out
}

func TestPyImports_AliasedImportIsNotDropped(t *testing.T) {
	// `import numpy as np` puts the module name in an `aliased_import`
	// node, so a query anchored on `(dotted_name)` never matched it — and
	// that is how the entire numpy/pandas idiom is written.
	src := []byte(`import numpy as np


def go():
    np.array([1])
`)
	e := NewPythonExtractor()
	result, err := e.Extract("calc.py", src)
	require.NoError(t, err)

	imports := nodesOfKind(result.Nodes, graph.KindImport)
	require.Len(t, imports, 1)
	assert.Equal(t, "numpy", imports[0].Meta["path"])
	assert.Equal(t, "np", imports[0].Meta["alias"])

	assert.Contains(t, pyEdgeTargets(result.Edges, graph.EdgeImports),
		"unresolved::import::numpy")
	assert.Contains(t, pyEdgeTargets(result.Edges, graph.EdgeCalls),
		"unresolved::extern::numpy::array",
		"the aliased receiver must attribute the call to its module")
}

func TestPyImports_EveryNameInAMultiImportEmitsANode(t *testing.T) {
	src := []byte(`import os.path, numpy as np, json
`)
	e := NewPythonExtractor()
	result, err := e.Extract("multi.py", src)
	require.NoError(t, err)

	paths := map[string]bool{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindImport) {
		paths[n.Meta["path"].(string)] = true
	}
	assert.Equal(t, map[string]bool{"os.path": true, "numpy": true, "json": true}, paths,
		"one statement can bind several modules; each needs its own import node")
}

func TestPyImports_PlainImportStillBindsItsRootName(t *testing.T) {
	src := []byte(`import os.path


def go():
    os.path.join("a", "b")
`)
	e := NewPythonExtractor()
	result, err := e.Extract("paths.py", src)
	require.NoError(t, err)

	assert.Contains(t, pyEdgeTargets(result.Edges, graph.EdgeCalls),
		"unresolved::extern::os.path::join",
		"`import os.path` binds `os`, so os.path.join resolves through it")
}

// `from X import a, b as c` emits one EdgeImports per imported name, on the
// line that names it, in the extern form a call through the binding uses.
// Without it the import line had no edge to the symbol, so rename_symbol
// left it unchanged and broke the importer.
func TestPyImports_FromImportEmitsOneEdgePerName(t *testing.T) {
	src := []byte(`from common import ea_zones, region_at
from shop.pricing import (
    apply_discount as ad,
    Cart,
)
from numpy import *
`)
	result, err := NewPythonExtractor().Extract("scripts/bestiary.py", src)
	require.NoError(t, err)

	got := map[string]int{}
	var aliased *graph.Edge
	for _, e := range edgesOfKind(result.Edges, graph.EdgeImports) {
		got[e.To] = e.Line
		if e.Alias != "" {
			aliased = e
		}
	}
	assert.Equal(t, map[string]int{
		"unresolved::import::common":                                      1,
		"unresolved::extern::common.ea_zones::ea_zones":                   1,
		"unresolved::extern::common.region_at::region_at":                 1,
		"unresolved::import::shop.pricing":                                2,
		"unresolved::extern::shop.pricing.apply_discount::apply_discount": 3,
		"unresolved::extern::shop.pricing.Cart::Cart":                     4,
		"unresolved::import::numpy":                                       6,
	}, got)
	require.NotNil(t, aliased)
	assert.Equal(t, "ad", aliased.Alias)
	assert.Equal(t, "ad", aliased.Meta["import_alias"])
}
