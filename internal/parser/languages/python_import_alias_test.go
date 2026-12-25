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
	src := []byte(`from common import all_rates, rate_at
from shop.pricing import (
    apply_discount as ad,
    Cart,
)
from numpy import *
`)
	result, err := NewPythonExtractor().Extract("scripts/billing.py", src)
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
		"unresolved::extern::common.all_rates::all_rates":                 1,
		"unresolved::extern::common.rate_at::rate_at":                     1,
		"unresolved::import::shop.pricing":                                2,
		"unresolved::extern::shop.pricing.apply_discount::apply_discount": 3,
		"unresolved::extern::shop.pricing.Cart::Cart":                     4,
		"unresolved::import::numpy":                                       6,
	}, got)
	require.NotNil(t, aliased)
	assert.Equal(t, "ad", aliased.Alias)
	assert.Equal(t, "ad", aliased.Meta["import_alias"])
}

func TestPyImports_SubmoduleDottedReceiverPreservesSubmodule(t *testing.T) {
	src := []byte(`import flask
import flask as f
import flask.json

def go(dt):
    flask.json.dumps(dt)
    f.json.dumps(dt)
    flask.redirect("/")
`)
	result, err := NewPythonExtractor().Extract("tests/test_json.py", src)
	require.NoError(t, err)

	calls := pyEdgeTargets(result.Edges, graph.EdgeCalls)
	assert.Contains(t, calls, "unresolved::extern::flask.json::dumps",
		"`import flask` followed by `flask.json.dumps` must keep the `.json` submodule")
	assert.Contains(t, calls, "unresolved::extern::flask::redirect",
		"`import flask.json` still binds `flask` to the root package")
	assert.NotContains(t, calls, "unresolved::extern::flask::dumps",
		"`.json` must not be dropped to `flask::dumps`")
}

func TestPyFunction_OverloadDecoratorMarked(t *testing.T) {
	src := []byte(`import typing as t
from typing import overload

@t.overload
def locate_app(a: str) -> int: ...

@overload
def locate_app(a: None) -> None: ...

def locate_app(a: str | None) -> int | None:
    return 1 if a else None
`)
	result, err := NewPythonExtractor().Extract("src/flask/cli.py", src)
	require.NoError(t, err)

	fns := nodesOfKind(result.Nodes, graph.KindFunction)
	require.Len(t, fns, 3)
	var overloads, impls int
	for _, fn := range fns {
		if v, _ := fn.Meta["py_overload"].(bool); v {
			overloads++
		} else {
			impls++
			assert.Equal(t, 10, fn.StartLine)
		}
	}
	assert.Equal(t, 2, overloads)
	assert.Equal(t, 1, impls)
}

func TestPython_RelativeImport_RecordsBindingsMeta(t *testing.T) {
	src := []byte(`from .helpers import redirect as redirect, _impl as public_fn
from .extra import *
from . import json as j
`)
	result, err := NewPythonExtractor().Extract("src/flask/__init__.py", src)
	require.NoError(t, err)

	var helpersEdge, extraEdge, jsonEdge *graph.Edge
	for _, e := range edgesOfKind(result.Edges, graph.EdgeImports) {
		switch e.To {
		case "unresolved::pyrel::src/flask/helpers":
			helpersEdge = e
		case "unresolved::pyrel::src/flask/extra":
			extraEdge = e
		case "unresolved::pyrel::src/flask/json":
			jsonEdge = e
		}
	}
	require.NotNil(t, helpersEdge)
	assert.Equal(t, map[string]any{"redirect": "redirect", "public_fn": "_impl"}, helpersEdge.Meta["py_bindings"])
	require.NotNil(t, extraEdge)
	assert.Equal(t, true, extraEdge.Meta["py_wildcard"])
	require.NotNil(t, jsonEdge)
	assert.Equal(t, "j", jsonEdge.Alias)
}
