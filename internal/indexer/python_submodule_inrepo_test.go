//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

				// Save examples/tutorial/flaskr/auth.py and tests/test_json.py and
				// confirm their call targets match a fresh index identically.
				authPath := filepath.Join(dir, "examples/tutorial/flaskr/auth.py")
				writeFileMk(t, authPath, "# saved\n"+authSrc)
				require.NoError(t, idx.IndexFile(authPath))

				jsonTestPath := filepath.Join(dir, "tests/test_json.py")
				writeFileMk(t, jsonTestPath, "# saved\n"+jsonTestSrc)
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
