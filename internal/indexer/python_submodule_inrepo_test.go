//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// End-to-end Flask-shaped fixture covering #2970:
//   - re-exported names (`redirect`, `Flask`)
//   - overloaded function (`locate_app`)
//   - submodule call via Meta["py_attr_path"] (`flask.json.dumps`, aliased `f.json.dumps`)
//   - unresolved in-repo calls stay unresolved instead of becoming `external-call::`
//   - sibling `logging.py`, `datetime.datetime.now()`, and `pkg.Cls.method()` keep safe targets
//   - fresh index vs saving `examples/tutorial/flaskr/auth.py` and `tests/test_json.py`
//     match with and without a repository prefix.
func TestPythonFlaskFixtureFreshVsSave(t *testing.T) {
	const authSrc = `from flask import redirect, url_for, missing


def login():
    return redirect(url_for("index"))


def open_call():
    return missing()
`
	const jsonTestSrc = `import datetime
import flask
import flask as f
import logging


def test_dumps():
    return flask.json.dumps(datetime.datetime.now())


def test_dumps_alias():
    return f.json.dumps({})


def test_missing_sub():
    return flask.missing()


def test_logging():
    return logging.getLogger("flask")
`
	const cliTestSrc = `from flask import Flask
from flask.cli import locate_app
import flask


def test_app():
    return Flask("appname1")


def test_locate():
    return locate_app("notanapp.py")


def test_class_method():
    return flask.Flask.run()
`
	files := map[string]string{
		"src/flask/__init__.py": `from .app import Flask as Flask
from .helpers import redirect as redirect
from .helpers import url_for as url_for
`,
		"src/flask/app.py": `class Flask:
    def __init__(self, name):
        self.name = name

    def run(self):
        return None
`,
		"src/flask/helpers.py": `def redirect(location):
    return location


def url_for(endpoint):
    return endpoint
`,
		"src/flask/cli.py": `import typing as t


@t.overload
def locate_app(module_name: str) -> object: ...


@t.overload
def locate_app(module_name: str, app_name: str) -> object: ...


def locate_app(module_name, app_name=None):
    return module_name
`,
		"src/flask/json/__init__.py": `def dumps(obj):
    return str(obj)
`,
		"src/flask/logging.py": `def create_logger(app):
    return app
`,
		"examples/tutorial/flaskr/__init__.py": "",
		"examples/tutorial/flaskr/auth.py":     authSrc,
		"tests/test_json.py":                   jsonTestSrc,
		"tests/test_cli.py":                    cliTestSrc,
	}

	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, prefix := range []string{"flask", ""} {
			t.Run(storeKind+"/prefix="+prefix, func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				repo := ""
				if prefix != "" {
					repo = prefix + "/"
				}

				store, idx := indexPythonRepoWithPrefix(t, storeKind, dir, prefix)

				assertTargets := func(stage string) {
					t.Helper()
					assert.ElementsMatch(t,
						[]string{repo + "src/flask/helpers.py::redirect", repo + "src/flask/helpers.py::url_for"},
						pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::login"),
						stage+": auth.login",
					)
					assert.Equal(t,
						[]string{"unresolved::extern::flask.missing::missing"},
						pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::open_call"),
						stage+": auth.open_call",
					)
					assert.Equal(t,
						[]string{repo + "src/flask/app.py::Flask"},
						pythonCallTargets(store, repo+"tests/test_cli.py::test_app"),
						stage+": test_app",
					)
					assert.Equal(t,
						[]string{repo + "src/flask/cli.py::locate_app_L12"},
						pythonCallTargets(store, repo+"tests/test_cli.py::test_locate"),
						stage+": test_locate",
					)
					// flask.Flask.run() must not bind to class Flask.
					for _, to := range pythonCallTargets(store, repo+"tests/test_cli.py::test_class_method") {
						assert.NotEqual(t, repo+"src/flask/app.py::Flask", to, stage+": test_class_method")
					}
					// flask.json.dumps -> src/flask/json/__init__.py::dumps; datetime.datetime.now stays stdlib.
					dumpsTargets := pythonCallTargets(store, repo+"tests/test_json.py::test_dumps")
					assert.Contains(t, dumpsTargets, repo+"src/flask/json/__init__.py::dumps", stage+": test_dumps")
					for _, to := range dumpsTargets {
						assert.NotContains(t, to, "dep::datetime.datetime", stage+": datetime.datetime.now must not become dep")
					}
					assert.Equal(t,
						[]string{repo + "src/flask/json/__init__.py::dumps"},
						pythonCallTargets(store, repo+"tests/test_json.py::test_dumps_alias"),
						stage+": test_dumps_alias",
					)
					assert.Equal(t,
						[]string{"unresolved::extern::flask::missing"},
						pythonCallTargets(store, repo+"tests/test_json.py::test_missing_sub"),
						stage+": test_missing_sub",
					)
					// Sibling src/flask/logging.py must not make logging.getLogger unresolved.
					logTargets := pythonCallTargets(store, repo+"tests/test_json.py::test_logging")
					require.Len(t, logTargets, 1, stage+": test_logging")
					assert.NotContains(t, logTargets[0], "unresolved::", stage+": logging.getLogger must keep outside target")
				}
				authLoginFresh := pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::login")
				authOpenFresh := pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::open_call")
				jsonDumpsFresh := pythonCallTargets(store, repo+"tests/test_json.py::test_dumps")
				jsonAliasFresh := pythonCallTargets(store, repo+"tests/test_json.py::test_dumps_alias")
				jsonMissFresh := pythonCallTargets(store, repo+"tests/test_json.py::test_missing_sub")
				assertTargets("fresh index")

				// Structurally edit examples/tutorial/flaskr/auth.py and tests/test_json.py
				// (adding a new function above the calls so incremental save reaches reuse)
				// and confirm their call targets match a fresh index identically.
				const structuralPrefix = "def added_before_save():\n    return 1\n\n\n"
				authPath := filepath.Join(dir, "examples/tutorial/flaskr/auth.py")
				writeFileMk(t, authPath, structuralPrefix+authSrc)
				require.NoError(t, idx.IndexFile(authPath))

				jsonTestPath := filepath.Join(dir, "tests/test_json.py")
				writeFileMk(t, jsonTestPath, structuralPrefix+jsonTestSrc)
				require.NoError(t, idx.IndexFile(jsonTestPath))

				assertTargets("after save")
				assert.ElementsMatch(t, authLoginFresh, pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::login"))
				assert.ElementsMatch(t, authOpenFresh, pythonCallTargets(store, repo+"examples/tutorial/flaskr/auth.py::open_call"))
				assert.ElementsMatch(t, jsonDumpsFresh, pythonCallTargets(store, repo+"tests/test_json.py::test_dumps"))
				assert.ElementsMatch(t, jsonAliasFresh, pythonCallTargets(store, repo+"tests/test_json.py::test_dumps_alias"))
				assert.ElementsMatch(t, jsonMissFresh, pythonCallTargets(store, repo+"tests/test_json.py::test_missing_sub"))
			})
		}
	}
}

// Flat-layout repository whose package name equals the repository prefix
// (repo "flask", files `flask/flask/helpers.py` and `flask/flask/json/__init__.py`)
// resolves re-exports and submodule calls on both fresh index and save.
func TestPythonFlatLayoutRepoPrefixSameAsPackage(t *testing.T) {
	const callerSrc = `import flask
from flask import redirect


def use():
    return redirect(flask.json.dumps({}))
`
	files := map[string]string{
		"flask/__init__.py":      "from .helpers import redirect as redirect\n",
		"flask/helpers.py":       "def redirect(x):\n    return x\n",
		"flask/json/__init__.py": "def dumps(x):\n    return str(x)\n",
		"tests/test_use.py":      callerSrc,
	}
	dir := t.TempDir()
	for rel, body := range files {
		writeFileMk(t, filepath.Join(dir, rel), body)
	}
	store, idx := indexPythonRepoWithPrefix(t, "memory", dir, "flask")
	want := []string{"flask/flask/helpers.py::redirect", "flask/flask/json/__init__.py::dumps"}
	assert.ElementsMatch(t, want, pythonCallTargets(store, "flask/tests/test_use.py::use"), "fresh index")

	callerPath := filepath.Join(dir, "tests/test_use.py")
	writeFileMk(t, callerPath, "# edited\n"+callerSrc)
	require.NoError(t, idx.IndexFile(callerPath))
	assert.ElementsMatch(t, want, pythonCallTargets(store, "flask/tests/test_use.py::use"), "after save")
}

// Negative tests for the narrow in-repo call check:
//   - a `json/` package does not suppress `json.dumps()`
//   - a sibling `logging.py` does not suppress `logging.getLogger()`
//   - `integrations/flask.py` does not suppress `flask.Flask()` / `from flask import redirect`
func TestPythonNegativeInRepoCallCasesKeepOutsideTargets(t *testing.T) {
	files := map[string]string{
		"json/__init__.py":         "def custom():\n    return 1\n",
		"app/__init__.py":          "",
		"app/logging.py":           "def setup():\n    return 1\n",
		"integrations/__init__.py": "",
		"integrations/flask.py": `import flask
import json
import logging
from flask import redirect


def call_json():
    return json.dumps({})


def call_logging():
    return logging.getLogger("app")


def call_flask_qual():
    return flask.Flask("app")


def call_flask_from():
    return redirect("/")
`,
	}
	dir := t.TempDir()
	for rel, body := range files {
		writeFileMk(t, filepath.Join(dir, rel), body)
	}
	store, _ := indexPythonRepo(t, "memory", dir)
	for _, fn := range []string{"call_json", "call_logging", "call_flask_qual", "call_flask_from"} {
		targets := pythonCallTargets(store, "repo/integrations/flask.py::"+fn)
		require.Len(t, targets, 1, fn)
		assert.NotContains(t, targets[0], "unresolved::", "%s must keep its outside target, got %s", fn, targets[0])
	}
}

// Structural save reuse must distinguish Meta["py_attr_path"]:
//   - pkg.json.dumps() and pkg.dumps() in one function must not share a reuse key
//   - editing flask.json.dumps() to flask.dumps() must not carry over the old target
//   - lookupReuseVal keeps py_attr_path separated (including the type-check fallback).
func TestPythonAttrPathStructuralSaveReuse(t *testing.T) {
	t.Run("unit/lookupReuseVal separates py_attr_path", func(t *testing.T) {
		old := &graph.Edge{
			From: "tests/test_json.py::use", To: "src/flask/json/__init__.py::dumps",
			Kind: graph.EdgeCalls, FilePath: "tests/test_json.py", Line: 5,
			Meta: map[string]any{"py_import_path": "flask", "py_attr_path": "json"},
		}
		target := &graph.Node{ID: old.To, Name: "dumps"}
		reuse := map[reuseKey]*reuseVal{}
		notePythonImport(reuse, old)
		recordReuseEdge(reuse, old, target, false)

		same := &graph.Edge{
			From: old.From, To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: old.FilePath, Line: 9,
			Meta: map[string]any{"py_import_path": "flask", "py_attr_path": "json"},
		}
		require.NotNil(t, lookupReuseVal(reuse, same), "same py_attr_path may reuse prior resolution")

		bare := &graph.Edge{
			From: old.From, To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: old.FilePath, Line: 10,
			Meta: map[string]any{"py_import_path": "flask"},
		}
		require.Nil(t, lookupReuseVal(reuse, bare), "missing py_attr_path must not reuse submodule binding")

		other := &graph.Edge{
			From: old.From, To: "unresolved::extern::flask::dumps",
			Kind: graph.EdgeCalls, FilePath: old.FilePath, Line: 11,
			Meta: map[string]any{"py_import_path": "flask", "py_attr_path": "other"},
		}
		require.Nil(t, lookupReuseVal(reuse, other), "different py_attr_path must not reuse prior binding")

		// Type-checked method edge without py_import_path is reused only when the
		// caller keeps the exact same (py_import_path, py_attr_path) qualifier.
		typeReuse := map[reuseKey]*reuseVal{}
		priorCall := &graph.Edge{
			From: "tests/test_cls.py::use", To: "unresolved::extern::pkg::method",
			Kind: graph.EdgeCalls, FilePath: "tests/test_cls.py", Line: 5,
			Meta: map[string]any{"py_import_path": "pkg", "py_attr_path": "Cls"},
		}
		typedLink := &graph.Edge{
			From: "tests/test_cls.py::use", To: "pkg/mod.py::Cls.method",
			Kind: graph.EdgeCalls, FilePath: "tests/test_cls.py", Line: 5,
		}
		notePythonImport(typeReuse, priorCall)
		recordReuseEdge(typeReuse, typedLink, &graph.Node{ID: typedLink.To, Name: "method"}, false)

		require.NotNil(t, lookupReuseVal(typeReuse, priorCall), "same py_attr_path keeps type-checked method link")
		changedAttr := &graph.Edge{
			From: priorCall.From, To: priorCall.To, Kind: priorCall.Kind, FilePath: priorCall.FilePath, Line: 8,
			Meta: map[string]any{"py_import_path": "pkg", "py_attr_path": "Other"},
		}
		require.Nil(t, lookupReuseVal(typeReuse, changedAttr), "changed py_attr_path must not reuse type-checked link")
	})

	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind+"/same function pkg.json.dumps and pkg.dumps", func(t *testing.T) {
			dir := t.TempDir()
			writeFileMk(t, filepath.Join(dir, "src/flask/__init__.py"), "")
			writeFileMk(t, filepath.Join(dir, "src/flask/json/__init__.py"), "def dumps(obj):\n    return str(obj)\n")
			const src = `import flask


def use():
    a = flask.json.dumps({})
    b = flask.dumps({})
    return a, b
`
			callerPath := filepath.Join(dir, "tests/test_reuse.py")
			writeFileMk(t, callerPath, src)

			store, idx := indexPythonRepoWithPrefix(t, storeKind, dir, "flask")
			want := []string{
				"flask/src/flask/json/__init__.py::dumps",
				"unresolved::extern::flask::dumps",
			}
			assert.ElementsMatch(t, want, pythonCallTargets(store, "flask/tests/test_reuse.py::use"), "fresh index")

			// Structural save: add a new function above use() so reuse is consulted.
			writeFileMk(t, callerPath, "import flask\n\n\ndef extra():\n    return 1\n\n\ndef use():\n    a = flask.json.dumps({})\n    b = flask.dumps({})\n    return a, b\n")
			require.NoError(t, idx.IndexFile(callerPath))
			assert.ElementsMatch(t, want, pythonCallTargets(store, "flask/tests/test_reuse.py::use"), "after structural save")
		})

		t.Run(storeKind+"/edit flask.json.dumps to flask.dumps", func(t *testing.T) {
			dir := t.TempDir()
			writeFileMk(t, filepath.Join(dir, "src/flask/__init__.py"), "")
			writeFileMk(t, filepath.Join(dir, "src/flask/json/__init__.py"), "def dumps(obj):\n    return str(obj)\n")
			callerPath := filepath.Join(dir, "tests/test_edit.py")
			writeFileMk(t, callerPath, "import flask\n\n\ndef use():\n    return flask.json.dumps({})\n")

			store, idx := indexPythonRepoWithPrefix(t, storeKind, dir, "flask")
			assert.Equal(t,
				[]string{"flask/src/flask/json/__init__.py::dumps"},
				pythonCallTargets(store, "flask/tests/test_edit.py::use"),
				"fresh index",
			)

			// Structural save changing flask.json.dumps -> flask.dumps must not carry over the old target.
			writeFileMk(t, callerPath, "import flask\n\n\ndef extra():\n    return 1\n\n\ndef use():\n    return flask.dumps({})\n")
			require.NoError(t, idx.IndexFile(callerPath))
			assert.Equal(t,
				[]string{"unresolved::extern::flask::dumps"},
				pythonCallTargets(store, "flask/tests/test_edit.py::use"),
				"after edit to flask.dumps",
			)
		})
	}
}

// A package below a folder that is not an import root (like SQLAlchemy's
// `lib/sqlalchemy`) still resolves submodule calls (`testing.util.resolve_lambda`,
// `testing.config.skip_test`), both on a fresh index and across delete/restore.
func TestPythonSubmoduleBelowLibFolder(t *testing.T) {
	files := map[string]string{
		"lib/sqlalchemy/__init__.py":         "",
		"lib/sqlalchemy/testing/__init__.py": "",
		"lib/sqlalchemy/testing/util.py":     "def resolve_lambda(fn):\n    return fn\n",
		"lib/sqlalchemy/testing/config.py":   "def skip_test(reason):\n    return reason\n",
		"test/test_suite.py": "" +
			"from sqlalchemy import testing\n\n\n" +
			"def test_calls():\n" +
			"    testing.util.resolve_lambda(None)\n" +
			"    testing.config.skip_test('skip')\n",
		"test/test_top_import.py": "" +
			"import sqlalchemy\n\n\n" +
			"def test_top_calls():\n" +
			"    sqlalchemy.testing.util.resolve_lambda(None)\n",
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			wantSuite := []string{
				"repo/lib/sqlalchemy/testing/config.py::skip_test",
				"repo/lib/sqlalchemy/testing/util.py::resolve_lambda",
			}
			wantTop := []string{
				"repo/lib/sqlalchemy/testing/util.py::resolve_lambda",
			}
			assert.ElementsMatch(t, wantSuite, pythonCallTargets(store, "repo/test/test_suite.py::test_calls"), "fresh index (from import)")
			assert.ElementsMatch(t, wantTop, pythonCallTargets(store, "repo/test/test_top_import.py::test_top_calls"), "fresh index (single-segment import)")

			utilPath := filepath.Join(dir, "lib/sqlalchemy/testing/util.py")
			require.NoError(t, os.Remove(utilPath))
			_, err := idx.IncrementalReindexPaths(dir, []string{"lib/sqlalchemy/testing/util.py"})
			require.NoError(t, err)
			assert.NotContains(t, pythonCallTargets(store, "repo/test/test_suite.py::test_calls"), "repo/lib/sqlalchemy/testing/util.py::resolve_lambda")
			assert.Equal(t, []string{"external-call::stdlib::sqlalchemy"}, pythonCallTargets(store, "repo/test/test_top_import.py::test_top_calls"), "single-segment import falls to stdlib stub on delete")

			writeFileMk(t, utilPath, files["lib/sqlalchemy/testing/util.py"])
			_, err = idx.IncrementalReindexPaths(dir, []string{"lib/sqlalchemy/testing/util.py"})
			require.NoError(t, err)
			assert.ElementsMatch(t, wantSuite, pythonCallTargets(store, "repo/test/test_suite.py::test_calls"), "after delete and restore (from import)")
			assert.ElementsMatch(t, wantTop, pythonCallTargets(store, "repo/test/test_top_import.py::test_top_calls"), "after delete and restore (single-segment import)")
		})
	}
}

// A `lib/` package root (regular package under a non-package folder) counts as
// an exact reading rather than a bounded guess, so deleting and restoring a
// widely-called helper with more than `maxGuessedImporters` callers restores
// every caller's links to match a fresh index.
func TestPythonSubmoduleBelowLibManyCallersDeleteAndRestore(t *testing.T) {
	files := map[string]string{
		"lib/sqlalchemy/__init__.py":         "",
		"lib/sqlalchemy/testing/__init__.py": "",
		"lib/sqlalchemy/testing/util.py":     "def resolve_lambda(fn):\n    return fn\n",
	}
	numCallers := maxGuessedImporters + 2
	callerPaths := make([]string, 0, numCallers)
	for i := 0; i < numCallers; i++ {
		rel := fmt.Sprintf("test/test_caller_%d.py", i)
		callerPaths = append(callerPaths, "repo/"+rel)
		if i%2 == 0 {
			files[rel] = fmt.Sprintf("from sqlalchemy import testing\n\n\ndef test_fn_%d():\n    return testing.util.resolve_lambda(None)\n", i)
		} else {
			files[rel] = fmt.Sprintf("import sqlalchemy\n\n\ndef test_fn_%d():\n    return sqlalchemy.testing.util.resolve_lambda(None)\n", i)
		}
	}
	callerSet := map[string]bool{}
	for _, cp := range callerPaths {
		callerSet[cp] = true
	}
	callerLinks := func(store graph.Store) []string {
		var out []string
		for _, e := range store.AllEdges() {
			if !callerSet[e.FilePath] {
				continue
			}
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeInstantiates, graph.EdgeTests, graph.EdgeImports:
				out = append(out, fmt.Sprintf("%s [%s] -> %s L%d", e.From, e.Kind, e.To, e.Line))
			}
		}
		sort.Strings(out)
		return out
	}

	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			fresh := callerLinks(store)
			for i, cp := range callerPaths {
				require.Equal(t,
					[]string{"repo/lib/sqlalchemy/testing/util.py::resolve_lambda"},
					pythonCallTargets(store, fmt.Sprintf("%s::test_fn_%d", cp, i)),
					"fresh index caller %d", i,
				)
			}

			utilPath := filepath.Join(dir, "lib/sqlalchemy/testing/util.py")
			require.NoError(t, os.Remove(utilPath))
			_, err := idx.IncrementalReindexPaths(dir, []string{"lib/sqlalchemy/testing/util.py"})
			require.NoError(t, err)
			for i, cp := range callerPaths {
				require.NotContains(t,
					pythonCallTargets(store, fmt.Sprintf("%s::test_fn_%d", cp, i)),
					"repo/lib/sqlalchemy/testing/util.py::resolve_lambda",
					"after delete caller %d", i,
				)
			}

			writeFileMk(t, utilPath, files["lib/sqlalchemy/testing/util.py"])
			_, err = idx.IncrementalReindexPaths(dir, []string{"lib/sqlalchemy/testing/util.py"})
			require.NoError(t, err)
			assert.Equal(t, fresh, callerLinks(store), "restoring util.py must restore every caller link to match a fresh index")
		})
	}
}

// Deleting and restoring a submodule file (`django/contrib/admin/checks.py`)
// must re-link every call in surviving callers (`tests/admin_checks/tests.py`)
// so the graph matches a fresh index: both submodule calls through the parent
// package (`admin.checks.check_dependencies`) and method calls on classes
// defined in the restored module (`checker.check`).
func TestPythonSubmoduleDeleteAndRestore(t *testing.T) {
	files := map[string]string{
		"django/__init__.py":               "",
		"django/contrib/__init__.py":       "",
		"django/contrib/admin/__init__.py": "",
		"django/contrib/admin/checks.py": "" +
			"def check_dependencies():\n" +
			"    return []\n\n\n" +
			"class ModelAdminChecks:\n" +
			"    def check(self, obj):\n" +
			"        return []\n",
		"django/core/__init__.py":        "",
		"django/core/checks/__init__.py": "",
		"django/core/checks/other.py": "" +
			"class OtherChecks:\n" +
			"    def check(self, obj):\n" +
			"        return []\n",
		"tests/admin_checks/tests.py": "" +
			"from django.contrib import admin\n" +
			"from django.contrib.admin import checks\n\n\n" +
			"def test_via_admin_attr():\n" +
			"    admin.checks.check_dependencies()\n" +
			"    checker = admin.checks.ModelAdminChecks()\n" +
			"    checker.check(None)\n\n\n" +
			"def test_via_checks_import():\n" +
			"    checks.check_dependencies()\n" +
			"    checker = checks.ModelAdminChecks()\n" +
			"    checker.check(None)\n",
	}
	callerLinks := func(store graph.Store) []string {
		var out []string
		for _, e := range store.AllEdges() {
			if e.FilePath != "repo/tests/admin_checks/tests.py" {
				continue
			}
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeInstantiates, graph.EdgeTests, graph.EdgeImports:
				out = append(out, fmt.Sprintf("%s [%s] -> %s L%d", e.From, e.Kind, e.To, e.Line))
			}
		}
		sort.Strings(out)
		return out
	}

	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			fresh := callerLinks(store)
			require.Contains(t, pythonCallTargets(store, "repo/tests/admin_checks/tests.py::test_via_admin_attr"), "repo/django/contrib/admin/checks.py::check_dependencies")
			require.Contains(t, pythonCallTargets(store, "repo/tests/admin_checks/tests.py::test_via_admin_attr"), "repo/django/contrib/admin/checks.py::ModelAdminChecks.check")
			require.Contains(t, pythonCallTargets(store, "repo/tests/admin_checks/tests.py::test_via_checks_import"), "repo/django/contrib/admin/checks.py::check_dependencies")
			require.Contains(t, pythonCallTargets(store, "repo/tests/admin_checks/tests.py::test_via_checks_import"), "repo/django/contrib/admin/checks.py::ModelAdminChecks.check")

			checksPath := filepath.Join(dir, "django/contrib/admin/checks.py")
			require.NoError(t, os.Remove(checksPath))
			_, err := idx.IncrementalReindexPaths(dir, []string{"django/contrib/admin/checks.py"})
			require.NoError(t, err)
			require.NotContains(t, pythonCallTargets(store, "repo/tests/admin_checks/tests.py::test_via_admin_attr"), "repo/django/contrib/admin/checks.py::check_dependencies")

			writeFileMk(t, checksPath, files["django/contrib/admin/checks.py"])
			_, err = idx.IncrementalReindexPaths(dir, []string{"django/contrib/admin/checks.py"})
			require.NoError(t, err)
			assert.Equal(t, fresh, callerLinks(store), "restoring checks.py must restore the exact links of a fresh index")
		})
	}
}

// An open submodule call (`flask.other.dumps`) must not make `edgeShape` skip
// resolving a newly added `flask.json.dumps` in the same function on a save.
func TestPythonAttrPathOpenCallDoesNotSkipSiblingOnSave(t *testing.T) {
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			writeFileMk(t, filepath.Join(dir, "src/flask/__init__.py"), "")
			writeFileMk(t, filepath.Join(dir, "src/flask/json/__init__.py"), "def dumps(obj):\n    return str(obj)\n")
			callerPath := filepath.Join(dir, "tests/test_shape.py")
			writeFileMk(t, callerPath, "import flask\n\n\ndef use():\n    return flask.other.dumps({})\n")

			store, idx := indexPythonRepoWithPrefix(t, storeKind, dir, "flask")
			require.Equal(t, []string{"unresolved::extern::flask::dumps"}, pythonCallTargets(store, "flask/tests/test_shape.py::use"))

			writeFileMk(t, callerPath, "import flask\n\n\ndef use():\n    a = flask.other.dumps({})\n    b = flask.json.dumps({})\n    return a, b\n")
			require.NoError(t, idx.IndexFile(callerPath))
			assert.ElementsMatch(t, []string{
				"unresolved::extern::flask::dumps",
				"flask/src/flask/json/__init__.py::dumps",
			}, pythonCallTargets(store, "flask/tests/test_shape.py::use"))
		})
	}
}

func TestPythonExternCallersOfAddedModuleLevelAndGuessCap(t *testing.T) {
	t.Run("keeps only module-level symbols and re-exports", func(t *testing.T) {
		dir := t.TempDir()
		g := graph.New()
		idx := &Indexer{graph: g, rootPath: dir, repoPrefix: "repo"}
		addedFile := "repo/pkg/mod.py"
		g.AddNode(&graph.Node{
			ID: addedFile, Kind: graph.KindFile, Name: addedFile, FilePath: addedFile, RepoPrefix: "repo",
			Meta: map[string]any{graph.PyReexportsMeta: map[string]any{"reexp": "pkg.other#reexp"}},
		})
		g.AddNode(&graph.Node{ID: addedFile + "::top_fn", Kind: graph.KindFunction, Name: "top_fn", FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::Widget", Kind: graph.KindType, Name: "Widget", FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::FLAG", Kind: graph.KindVariable, Name: "FLAG", FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::Widget.meth", Kind: graph.KindMethod, Name: "meth", FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::Widget.field", Kind: graph.KindField, Name: "field", FilePath: addedFile, RepoPrefix: "repo"})

		g.AddEdge(&graph.Edge{From: "repo/c_fn.py::f", To: "unresolved::extern::pkg.mod::top_fn", Kind: graph.EdgeCalls, FilePath: "repo/c_fn.py"})
		g.AddEdge(&graph.Edge{From: "repo/c_reexp.py::f", To: "unresolved::extern::pkg.mod::reexp", Kind: graph.EdgeCalls, FilePath: "repo/c_reexp.py"})
		g.AddEdge(&graph.Edge{From: "repo/c_meth.py::f", To: "unresolved::extern::pkg.mod::meth", Kind: graph.EdgeCalls, FilePath: "repo/c_meth.py"})
		g.AddEdge(&graph.Edge{From: "repo/c_field.py::f", To: "unresolved::extern::pkg.mod::field", Kind: graph.EdgeReferences, FilePath: "repo/c_field.py"})

		names := addedFileNames{files: map[string]struct{}{addedFile: {}}, names: map[string]string{}}
		got := idx.pythonExternCallersOfAdded(names)
		assert.Equal(t, []string{
			filepath.Clean(filepath.Join(dir, "c_fn.py")),
			filepath.Clean(filepath.Join(dir, "c_reexp.py")),
		}, got)
	})

	t.Run("bounds shorter-tail guesses by maxGuessedImporters while keeping exact callers", func(t *testing.T) {
		dir := t.TempDir()
		g := graph.New()
		idx := &Indexer{graph: g, rootPath: dir, repoPrefix: "repo"}
		addedFile := "repo/pkg/sub/utils.py"
		g.AddNode(&graph.Node{ID: addedFile, Kind: graph.KindFile, Name: addedFile, FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::helper", Kind: graph.KindFunction, Name: "helper", FilePath: addedFile, RepoPrefix: "repo"})

		// Exact reading (i == 0): always kept, even beyond maxGuessedImporters.
		for i := 0; i < maxGuessedImporters+2; i++ {
			fp := fmt.Sprintf("repo/exact_%d.py", i)
			g.AddEdge(&graph.Edge{From: fp + "::f", To: "unresolved::extern::pkg.sub.utils::helper", Kind: graph.EdgeCalls, FilePath: fp})
		}
		// Shorter tail `utils` (i > 0) with more callers than maxGuessedImporters: capped/skipped.
		for i := 0; i < maxGuessedImporters+2; i++ {
			fp := fmt.Sprintf("repo/guess_many_%d.py", i)
			g.AddEdge(&graph.Edge{From: fp + "::f", To: "unresolved::extern::utils::helper", Kind: graph.EdgeCalls, FilePath: fp})
		}
		// Shorter tail `sub.utils` (i > 0) within maxGuessedImporters: kept.
		g.AddEdge(&graph.Edge{From: "repo/guess_small.py::f", To: "unresolved::extern::sub.utils::helper", Kind: graph.EdgeCalls, FilePath: "repo/guess_small.py"})

		names := addedFileNames{files: map[string]struct{}{addedFile: {}}, names: map[string]string{}}
		got := idx.pythonExternCallersOfAdded(names)

		var want []string
		for i := 0; i < maxGuessedImporters+2; i++ {
			want = append(want, filepath.Clean(filepath.Join(dir, fmt.Sprintf("exact_%d.py", i))))
		}
		want = append(want, filepath.Clean(filepath.Join(dir, "guess_small.py")))
		sort.Strings(want)
		assert.Equal(t, want, got)
	})

	t.Run("matches single-segment stdlib and external-call stdlib stubs with py_attr_path", func(t *testing.T) {
		dir := t.TempDir()
		g := graph.New()
		idx := &Indexer{graph: g, rootPath: dir, repoPrefix: "repo"}
		addedFile := "repo/lib/sqlalchemy/testing/util.py"
		g.AddNode(&graph.Node{ID: addedFile, Kind: graph.KindFile, Name: addedFile, FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::resolve_lambda", Kind: graph.KindFunction, Name: "resolve_lambda", FilePath: addedFile, RepoPrefix: "repo"})

		meta := map[string]any{"py_import_path": "sqlalchemy", "py_attr_path": "testing.util"}
		g.AddEdge(&graph.Edge{From: "repo/c_prefixed.py::f", To: "repo::stdlib::sqlalchemy::resolve_lambda", Kind: graph.EdgeCalls, FilePath: "repo/c_prefixed.py", Meta: meta})
		g.AddEdge(&graph.Edge{From: "repo/c_plain.py::f", To: "stdlib::sqlalchemy::resolve_lambda", Kind: graph.EdgeCalls, FilePath: "repo/c_plain.py", Meta: meta})
		g.AddEdge(&graph.Edge{From: "repo/c_ext.py::f", To: "external-call::stdlib::sqlalchemy", Kind: graph.EdgeCalls, FilePath: "repo/c_ext.py", Meta: meta})

		names := addedFileNames{files: map[string]struct{}{addedFile: {}}, names: map[string]string{}}
		got := idx.pythonExternCallersOfAdded(names)
		assert.Equal(t, []string{
			filepath.Clean(filepath.Join(dir, "c_ext.py")),
			filepath.Clean(filepath.Join(dir, "c_plain.py")),
			filepath.Clean(filepath.Join(dir, "c_prefixed.py")),
		}, got)
	})

	t.Run("treats regular package root below non-package folder as exact while capping subpackages", func(t *testing.T) {
		dir := t.TempDir()
		g := graph.New()
		idx := &Indexer{graph: g, rootPath: dir, repoPrefix: "repo"}
		addedFile := "repo/lib/sqlalchemy/testing/util.py"
		g.AddNode(&graph.Node{ID: "repo/lib/sqlalchemy/__init__.py", Kind: graph.KindFile, Name: "repo/lib/sqlalchemy/__init__.py", FilePath: "repo/lib/sqlalchemy/__init__.py", RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: "repo/lib/sqlalchemy/testing/__init__.py", Kind: graph.KindFile, Name: "repo/lib/sqlalchemy/testing/__init__.py", FilePath: "repo/lib/sqlalchemy/testing/__init__.py", RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile, Kind: graph.KindFile, Name: addedFile, FilePath: addedFile, RepoPrefix: "repo"})
		g.AddNode(&graph.Node{ID: addedFile + "::resolve_lambda", Kind: graph.KindFunction, Name: "resolve_lambda", FilePath: addedFile, RepoPrefix: "repo"})

		// Import-root reading `sqlalchemy.testing.util` (i = 1, regular package under non-package `lib/`): exact, unbounded.
		var want []string
		for i := 0; i < maxGuessedImporters+2; i++ {
			fp := fmt.Sprintf("repo/lib_exact_%d.py", i)
			g.AddEdge(&graph.Edge{
				From: fp + "::f", To: "external-call::stdlib::sqlalchemy", Kind: graph.EdgeCalls, FilePath: fp,
				Meta: map[string]any{"py_import_path": "sqlalchemy", "py_attr_path": "testing.util"},
			})
			want = append(want, filepath.Clean(filepath.Join(dir, fmt.Sprintf("lib_exact_%d.py", i))))
		}
		// Subpackage reading `testing.util` (i = 2, parent `sqlalchemy` is also a package): guessed, capped.
		for i := 0; i < maxGuessedImporters+2; i++ {
			fp := fmt.Sprintf("repo/sub_guess_%d.py", i)
			g.AddEdge(&graph.Edge{From: fp + "::f", To: "unresolved::extern::testing.util::resolve_lambda", Kind: graph.EdgeCalls, FilePath: fp})
		}
		// Plain tail `util` (i = 3): guessed, capped.
		for i := 0; i < maxGuessedImporters+2; i++ {
			fp := fmt.Sprintf("repo/util_guess_%d.py", i)
			g.AddEdge(&graph.Edge{From: fp + "::f", To: "unresolved::extern::util::resolve_lambda", Kind: graph.EdgeCalls, FilePath: fp})
		}

		names := addedFileNames{files: map[string]struct{}{addedFile: {}}, names: map[string]string{}}
		got := idx.pythonExternCallersOfAdded(names)
		sort.Strings(want)
		assert.Equal(t, want, got)
	})
}
