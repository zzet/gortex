package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func buildPyGraphFromFiles(t *testing.T, files map[string]string) (*graph.Graph, *Resolver) {
	t.Helper()
	g := graph.New()
	ext := languages.NewPythonExtractor()
	for filePath, src := range files {
		res, err := ext.Extract(filePath, []byte(src))
		require.NoError(t, err, "extract %s", filePath)
		for _, n := range res.Nodes {
			g.AddNode(n)
		}
		for _, e := range res.Edges {
			g.AddEdge(e)
		}
	}
	r := New(g)
	r.ResolveAll()
	return g, r
}

func pyCallTargetsFrom(g *graph.Graph, callerID string) []string {
	var targets []string
	for _, e := range g.GetOutEdges(callerID) {
		if e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	return targets
}

// End-to-end regression for issue #2970 covering all four Flask 3.0.3 cases
// plus the in-repo unresolved fallback and third-party external preservation.
func TestResolve_PythonFlaskReexportOverloadSubmoduleAndLocalFallback(t *testing.T) {
	files := map[string]string{
		"src/flask/__init__.py": `from .app import Flask as Flask
from .helpers import redirect as redirect
from .helpers import url_for as url_for
from . import json as json
`,
		"src/flask/helpers.py": `def redirect(location):
    return location

def url_for(endpoint):
    return "/" + endpoint
`,
		"src/flask/app.py": `class Flask:
    def __init__(self, name):
        self.name = name
`,
		"src/flask/cli.py": `import typing as t

@t.overload
def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = True) -> object: ...

@t.overload
def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = False) -> object | None: ...

def locate_app(module_name: str, app_name: str | None, raise_if_not_found: bool = True) -> object | None:
    return (module_name, app_name, raise_if_not_found)
`,
		"src/flask/json/__init__.py": `def dumps(obj):
    return str(obj)
`,
		"examples/tutorial/flaskr/auth.py": `from flask import redirect, url_for

def login():
    return redirect(url_for("index"))
`,
		"tests/test_cli.py": `from flask import Flask
from flask.cli import locate_app

def test_app():
    return Flask("appname1")

def test_locate():
    return locate_app("notanapp.py", None)
`,
		"tests/test_json.py": `import flask

def test_dumps(dt):
    return flask.json.dumps(dt)
`,
		"tests/test_missing_and_third_party.py": `import flask
import requests
from flask import not_defined_anywhere
from numpy.linalg import norm

def test_local_missing():
    not_defined_anywhere()
    flask.also_missing()

def test_third_party(x):
    requests.get("https://example.com")
    norm(x)
`,
	}

	g, _ := buildPyGraphFromFiles(t, files)

	// 1. Re-exported functions: redirect and url_for in src/flask/helpers.py.
	authCalls := pyCallTargetsFrom(g, "examples/tutorial/flaskr/auth.py::login")
	assert.Contains(t, authCalls, "src/flask/helpers.py::redirect",
		"re-exported redirect() must resolve to src/flask/helpers.py::redirect, got %v", authCalls)
	assert.Contains(t, authCalls, "src/flask/helpers.py::url_for",
		"re-exported url_for() must resolve to src/flask/helpers.py::url_for, got %v", authCalls)

	// 2. Re-exported class: Flask in src/flask/app.py.
	appCalls := pyCallTargetsFrom(g, "tests/test_cli.py::test_app")
	assert.Contains(t, appCalls, "src/flask/app.py::Flask",
		"re-exported Flask() must resolve to src/flask/app.py::Flask, got %v", appCalls)

	// 3. Overloaded function: locate_app resolves to the implementation with the body (line 9), not an @t.overload stub.
	locateCalls := pyCallTargetsFrom(g, "tests/test_cli.py::test_locate")
	require.Len(t, locateCalls, 1, "expected 1 call target for locate_app, got %v", locateCalls)
	locateNode := g.GetNode(locateCalls[0])
	require.NotNil(t, locateNode, "locate_app must resolve to an indexed node, got %q", locateCalls[0])
	assert.Equal(t, "src/flask/cli.py", locateNode.FilePath)
	assert.Equal(t, "locate_app", locateNode.Name)
	assert.Equal(t, 9, locateNode.StartLine, "must bind to the real implementation body, not an @t.overload stub")

	// 4. Submodule dotted call after `import flask`: flask.json.dumps -> src/flask/json/__init__.py::dumps.
	jsonCalls := pyCallTargetsFrom(g, "tests/test_json.py::test_dumps")
	assert.Contains(t, jsonCalls, "src/flask/json/__init__.py::dumps",
		"flask.json.dumps() must resolve to src/flask/json/__init__.py::dumps, got %v", jsonCalls)

	// 5. Missing definitions in an in-repo module stay unresolved (never dep:: / stdlib:: / external-call::).
	missingCalls := pyCallTargetsFrom(g, "tests/test_missing_and_third_party.py::test_local_missing")
	require.Len(t, missingCalls, 2)
	for _, target := range missingCalls {
		assert.True(t, strings.HasPrefix(target, "unresolved::"),
			"missing symbol in in-repo module must stay unresolved, got %q", target)
	}

	// 6. Third-party calls are still classified as external.
	thirdPartyCalls := pyCallTargetsFrom(g, "tests/test_missing_and_third_party.py::test_third_party")
	require.Len(t, thirdPartyCalls, 2)
	for _, target := range thirdPartyCalls {
		assert.False(t, strings.HasPrefix(target, "unresolved::"),
			"third-party call must still be classified externally, got %q", target)
	}
}

func TestResolve_PythonReexportEdgeCases(t *testing.T) {
	t.Run("aliased re-export", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py": "from .helpers import _internal as public_fn\n",
			"src/pkg/helpers.py":  "def _internal():\n    return 1\n",
			"tests/test_use.py":   "from pkg import public_fn\n\ndef run():\n    return public_fn()\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/pkg/helpers.py::_internal")
	})

	t.Run("multi-hop re-export chain", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py":     "from .api import work as work\n",
			"src/pkg/api/__init__.py": "from .impl import work\n",
			"src/pkg/api/impl.py":     "def work():\n    return 42\n",
			"tests/test_use.py":       "from pkg import work\n\ndef run():\n    return work()\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/pkg/api/impl.py::work")
	})

	t.Run("absolute re-export in __init__", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py": "from pkg.helpers import redirect as redirect\n",
			"src/pkg/helpers.py":  "def redirect(url):\n    return url\n",
			"tests/test_use.py":   "from pkg import redirect\n\ndef run():\n    return redirect('/')\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/pkg/helpers.py::redirect")
	})

	t.Run("wildcard re-export", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py": "from .helpers import *\n",
			"src/pkg/helpers.py":  "def helper_fn():\n    return 1\n",
			"tests/test_use.py":   "from pkg import helper_fn\n\ndef run():\n    return helper_fn()\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/pkg/helpers.py::helper_fn")
	})

	t.Run("submodule alias re-export", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py":      "from . import json as j\n",
			"src/pkg/json/__init__.py": "def dumps(x):\n    return str(x)\n",
			"tests/test_use.py":        "import pkg\n\ndef run(x):\n    return pkg.j.dumps(x)\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/pkg/json/__init__.py::dumps")
	})

	t.Run("package attribute call to re-exported class", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/flask/__init__.py": "from .app import Flask as Flask\n",
			"src/flask/app.py":      "class Flask:\n    pass\n",
			"tests/test_use.py":     "import flask\n\ndef run():\n    return flask.Flask('a')\n",
		})
		assert.Contains(t, pyCallTargetsFrom(g, "tests/test_use.py::run"), "src/flask/app.py::Flask")
	})

	t.Run("re-export cycle terminates and stays unresolved", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/__init__.py": "from .other import loop_fn\n",
			"src/pkg/other.py":    "from . import loop_fn\n",
			"tests/test_use.py":   "from pkg import loop_fn\n\ndef run():\n    return loop_fn()\n",
		})
		targets := pyCallTargetsFrom(g, "tests/test_use.py::run")
		require.Len(t, targets, 1)
		assert.True(t, strings.HasPrefix(targets[0], "unresolved::"), "cyclic in-repo re-export must stay unresolved, got %q", targets[0])
	})

	t.Run("multiple non-overload definitions stay ambiguous and unresolved", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/mod.py": `import sys

if sys.platform == "linux":
    def pick():
        return 1
else:
    def pick():
        return 2
`,
			"tests/test_use.py": "from pkg.mod import pick\n\ndef run():\n    return pick()\n",
		})
		targets := pyCallTargetsFrom(g, "tests/test_use.py::run")
		require.Len(t, targets, 1)
		assert.True(t, strings.HasPrefix(targets[0], "unresolved::"), "ambiguous same-file non-overloads must stay unresolved, got %q", targets[0])
	})

	t.Run("overload-only file without body stays unresolved", func(t *testing.T) {
		g, _ := buildPyGraphFromFiles(t, map[string]string{
			"src/pkg/mod.py": `import typing as t

@t.overload
def stub_only(x: int) -> int: ...

@t.overload
def stub_only(x: str) -> str: ...
`,
			"tests/test_use.py": "from pkg.mod import stub_only\n\ndef run():\n    return stub_only(1)\n",
		})
		targets := pyCallTargetsFrom(g, "tests/test_use.py::run")
		require.Len(t, targets, 1)
		assert.True(t, strings.HasPrefix(targets[0], "unresolved::"), "overload-only file with no body must not guess a stub, got %q", targets[0])
	})

	t.Run("incremental ResolveFile after relative imports resolved to file IDs", func(t *testing.T) {
		g, r := buildPyGraphFromFiles(t, map[string]string{
			"src/flask/__init__.py": "from .helpers import redirect as redirect\n",
			"src/flask/helpers.py":  "def redirect(loc):\n    return loc\n",
		})
		// Verify resolveRelativeImports rewrote pyrel:: to the file ID.
		var sawResolved bool
		for _, imp := range g.GetOutEdges("src/flask/__init__.py") {
			if imp.Kind == graph.EdgeImports && imp.To == "src/flask/helpers.py" {
				sawResolved = true
			}
		}
		require.True(t, sawResolved, "prior full pass must have resolved pyrel:: to src/flask/helpers.py")

		// Add a newly edited caller file and run incremental ResolveFile.
		ext := languages.NewPythonExtractor()
		res, err := ext.Extract("tests/new_caller.py", []byte("from flask import redirect\n\ndef go():\n    return redirect('/home')\n"))
		require.NoError(t, err)
		for _, n := range res.Nodes {
			g.AddNode(n)
		}
		for _, e := range res.Edges {
			g.AddEdge(e)
		}
		r.ResolveFile("tests/new_caller.py")
		assert.Contains(t, pyCallTargetsFrom(g, "tests/new_caller.py::go"), "src/flask/helpers.py::redirect")
	})

	t.Run("multi-repo prefix with unprefixed pyrel stem", func(t *testing.T) {
		g := graph.New()
		ext := languages.NewPythonExtractor()
		const repo = "flask"
		rawFiles := map[string]string{
			"src/flask/__init__.py": "from .helpers import redirect as redirect\n",
			"src/flask/helpers.py":  "def redirect(loc):\n    return loc\n",
			"tests/test_auth.py":    "from flask import redirect\n\ndef go():\n    return redirect('/ok')\n",
		}
		for relPath, src := range rawFiles {
			res, err := ext.Extract(relPath, []byte(src))
			require.NoError(t, err)
			// Mirror Indexer.applyRepoPrefix: prefix node IDs, FilePaths, and edge From/FilePath,
			// while leaving `unresolved::` edge targets unprefixed.
			for _, n := range res.Nodes {
				n.ID = repo + "/" + n.ID
				n.FilePath = repo + "/" + n.FilePath
				n.RepoPrefix = repo
				g.AddNode(n)
			}
			for _, e := range res.Edges {
				e.From = repo + "/" + e.From
				if !strings.HasPrefix(e.To, "unresolved::") {
					e.To = repo + "/" + e.To
				}
				e.FilePath = repo + "/" + e.FilePath
				g.AddEdge(e)
			}
		}
		r := New(g)
		r.ResolveAll()
		assert.Contains(t, pyCallTargetsFrom(g, "flask/tests/test_auth.py::go"), "flask/src/flask/helpers.py::redirect")
	})
}
