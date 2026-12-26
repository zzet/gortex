//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The statement-level import edge of a dotted Python module lands on the
// module's file in the repository, never on a pypi module named after its
// top-level package. A missing module of a local package keeps an external
// stub off pypi, and a third-party or standard-library module keeps its module
// node, even beside a same-named folder that is not at an import root (#3074).
func TestPythonDottedModuleImportBindsToItsFile(t *testing.T) {
	const caller = `from pkg.consts import MAX_SIZE
import pkg.deep
from pkg.deep.leaf import Y
from twin.m import D
from pkg.missing import Q
from requests.adapters import HTTPAdapter
import os.path
from http.client import HTTPConnection
from google.cloud import storage
import dual.mod
`
	want := map[int]string{
		1: "{repo}{root}pkg/consts.py",
		2: "{repo}{root}pkg/deep/__init__.py",
		3: "{repo}{root}pkg/deep/leaf.py",
		4: "module::pypi:twin",
		5: "external::pkg.missing",
		6: "module::pypi:requests",
		7: "module::python:stdlib::os",
		// app/ is a package, so its http/ and google/ folders are app.http and
		// app.integrations.google, never the stdlib or a pypi package.
		8:  "module::python:stdlib::http",
		9:  "module::pypi:google",
		10: "{repo}{root}dual/mod/__init__.py",
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, root := range []string{"", "src/"} {
			// An unprefixed (single-repository) graph keys its folders
			// without a repository name.
			for _, prefix := range []string{"repo", ""} {
				t.Run(storeKind+"/"+root+"/"+prefix, func(t *testing.T) {
					dir := t.TempDir()
					for rel, body := range map[string]string{
						root + "pkg/__init__.py":      "",
						root + "pkg/consts.py":        "MAX_SIZE = 10\n",
						root + "pkg/consts.pyi":       "MAX_SIZE: int\n",
						root + "pkg/deep/__init__.py": "",
						root + "pkg/deep/leaf.py":     "Y = 1\n",
						// A nested copy of the module doesn't compete with it.
						"tests/fixtures/pkg/consts.py": "MAX_SIZE = 11\n",
						// Copies away from an import root are never the module.
						"one/twin/m.py":                       "D = 1\n",
						"tests/fixtures/requests/adapters.py": "A = 1\n",
						"app/main.py":                         caller,
						"app/__init__.py":                     "",
						"app/http/__init__.py":                "",
						"app/http/client.py":                  "C = 1\n",
						"app/integrations/google/drive.py":    "G = 1\n",
						// The package wins over a same-named module beside it.
						root + "dual/mod.py":          "M = 1\n",
						root + "dual/mod/__init__.py": "M = 2\n",
					} {
						writeFileMk(t, filepath.Join(dir, rel), body)
					}
					store, idx := indexPythonRepoWithPrefix(t, storeKind, dir, prefix)
					repo := ""
					if prefix != "" {
						repo = prefix + "/"
					}

					check := func(stage string, shift int) {
						imports := map[int][]string{}
						var depends []string
						for _, e := range store.GetOutEdges(repo + "app/main.py") {
							switch e.Kind {
							case graph.EdgeImports:
								imports[e.Line-shift] = append(imports[e.Line-shift], e.To)
							case graph.EdgeDependsOnModule:
								depends = append(depends, e.To)
							}
						}
						for line, target := range want {
							assert.Contains(t, imports[line], strings.NewReplacer("{repo}", repo, "{root}", root).Replace(target), "%s: imports on line %d", stage, line)
						}
						assert.ElementsMatch(t, []string{"module::pypi:twin", "module::pypi:requests", "module::python:stdlib::os", "module::python:stdlib::http", "module::pypi:google"}, depends, stage)
					}
					check("fresh index", 0)

					// A save of the importer resolves through the save pass.
					writeFileMk(t, filepath.Join(dir, "app/main.py"), "# edited\n"+caller)
					require.NoError(t, idx.IndexFile(filepath.Join(dir, "app/main.py")))
					check("importer save", 1)

					// A save of an imported module keeps the importer's edge on it.
					consts := filepath.Join(dir, root+"pkg/consts.py")
					writeFileMk(t, consts, "# edited\nMAX_SIZE = 10\n")
					require.NoError(t, idx.IndexFile(consts))
					check("module save", 1)
				})
			}
		}
	}
}

// A folder with the name of an installed package that isn't a package itself (the
// examples of a framework in `flask/app.py`) doesn't stand in for the installed
// one: Python takes the package with an `__init__.py` before such a folder.
func TestPythonImportNextToAFolderOfThePackagesNameStaysExternal(t *testing.T) {
	dir := t.TempDir()
	const example = "from flask.views import MethodView\nimport flask.globals\n\n\nclass V(MethodView):\n    pass\n"
	writeFileMk(t, filepath.Join(dir, "flask/app.py"), example)
	writeFileMk(t, filepath.Join(dir, "own/__init__.py"), "")
	writeFileMk(t, filepath.Join(dir, "own/main.py"), "from own.missing import x\n")
	store, idx := indexPythonRepo(t, "sqlite", dir)
	check := func(stage string) {
		t.Helper()
		for _, kind := range []graph.EdgeKind{graph.EdgeImports, graph.EdgeDependsOnModule} {
			got := map[string]bool{}
			for _, file := range []string{"repo/flask/app.py", "repo/own/main.py"} {
				for _, e := range store.GetOutEdges(file) {
					if e.Kind == kind {
						got[e.To] = true
					}
				}
			}
			assert.True(t, got["module::pypi:flask"], "%s: %s edges %v", stage, kind, got)
			assert.False(t, got["module::pypi:own"], "%s: %s edges %v", stage, kind, got)
		}
	}
	check("fresh index")
	writeFileMk(t, filepath.Join(dir, "flask/app.py"), "# edited\n"+example)
	require.NoError(t, idx.IndexFile(filepath.Join(dir, "flask/app.py")))
	check("save")
}
