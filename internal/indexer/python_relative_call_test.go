//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Both siblings define helper. The call must follow the imported name, even
// when a save changes only the import and leaves the call untouched (#3320).
func TestPythonRelativeImportCalls(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"single", "batch"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				app := filepath.Join(root, "pkg", "app.py")
				writeFileMk(t, filepath.Join(root, "pkg", "__init__.py"), "")
				const helper = "def helper(): return 1\n"
				for _, name := range []string{"area", "decoy"} {
					writeFileMk(t, filepath.Join(root, "pkg", name+".py"), helper)
				}
				source := func(module string) string {
					return "from ." + module + " import helper, helper as alias\n" +
						"from . import " + module + " as lib\n\n" +
						"def direct(): return helper()\n" +
						"def renamed(): return alias()\n" +
						"def qualified(): return lib.helper()\n"
				}
				writeFileMk(t, app, source("decoy"))
				store, idx := indexPythonRepo(t, backend, root)
				check := func(want string) {
					t.Helper()
					for _, caller := range []string{"direct", "renamed", "qualified"} {
						require.Equal(t, []string{want}, pythonCallTargets(store, "repo/pkg/app.py::"+caller), caller)
						for _, e := range store.GetOutEdges("repo/pkg/app.py::" + caller) {
							if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
								require.Equal(t, graph.OriginASTResolved, e.Origin, "%s: the import names the module", caller)
							}
						}
					}
				}
				save := func(path, src string) {
					t.Helper()
					bumpMtime(t, path, src)
					if mode == "single" {
						require.NoError(t, idx.IndexFile(path))
					} else {
						_, err := idx.IncrementalReindexPaths(root, []string{path})
						require.NoError(t, err)
					}
				}
				check("repo/pkg/decoy.py::helper")
				save(app, source("area"))
				check("repo/pkg/area.py::helper")
				save(app, source("decoy"))
				check("repo/pkg/decoy.py::helper")

				// Only the target changes. The sibling still has a helper
				// while the imported one is missing, and the calls keep the
				// module that they wait for, as in a whole index.
				decoy := filepath.Join(root, "pkg", "decoy.py")
				save(decoy, "def other(): pass\n")
				check("unresolved::extern::./pkg/decoy::helper")
				whole, _ := indexPythonRepo(t, "memory", root)
				require.Equal(t, pythonCallTargets(whole, "repo/pkg/app.py::direct"), pythonCallTargets(store, "repo/pkg/app.py::direct"))
				save(decoy, helper)
				check("repo/pkg/decoy.py::helper")
			})
		}
	}
}

// A parent-relative import identifies a particular package, even when
// another source root contains the same package and symbol names.
func TestPythonRelativeCallUsesExactPackage(t *testing.T) {
	root := t.TempDir()
	for name, src := range map[string]string{
		"other/pkg/area.py":   "def helper(): pass\n",
		"pkg/area.py":         "def helper(): pass\n",
		"pkg/__init__.py":     "from .area import helper as expose\n",
		"pkg/sub/__init__.py": "",
		"pkg/sub/app.py": "from .. import area, expose\n" +
			"from ..missing import helper\n\n" +
			"def qualified(): return area.helper()\n" +
			"def reexported(): return expose()\n" +
			"def missing(): return helper()\n" +
			"def shadowed(area): return area.helper()\n",
	} {
		writeFileMk(t, filepath.Join(root, name), src)
	}
	store, _ := indexPythonRepoWithPrefix(t, "memory", root, "")
	calls := func(name string) []string {
		return pythonCallTargets(store, "pkg/sub/app.py::"+name)
	}
	for _, caller := range []string{"qualified", "reexported"} {
		require.Equal(t, []string{"pkg/area.py::helper"}, calls(caller), caller)
	}
	for _, caller := range []string{"missing", "shadowed"} {
		require.NotContains(t, calls(caller), "pkg/area.py::helper", caller)
		require.NotContains(t, calls(caller), "other/pkg/area.py::helper", caller)
	}
}

// A name imported from a relative module can be a class, not a submodule.
func TestPythonRelativeImportKeepsMemberCalls(t *testing.T) {
	root := t.TempDir()
	for name, src := range map[string]string{
		"__init__.py": "",
		"models.py":   "class User:\n    @classmethod\n    def create(cls): return cls()\n",
		"base.py":     "class Base:\n    def __init__(self): pass\n",
		"app.py": "from .models import User\nfrom .base import Base\n\n" +
			"def make(): return User.create()\n" +
			"def init(self): Base.__init__(self)\n",
	} {
		writeFileMk(t, filepath.Join(root, "pkg", name), src)
	}
	store, _ := indexPythonRepo(t, "memory", root)
	require.Equal(t, []string{"repo/pkg/models.py::User.create"}, pythonCallTargets(store, "repo/pkg/app.py::make"))
	require.Equal(t, []string{"repo/pkg/base.py::Base.__init__"}, pythonCallTargets(store, "repo/pkg/app.py::init"))
}

func TestPythonRelativeImportPackageClass(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			const config = "class Config:\n    @classmethod\n    def load(cls): return cls()\n"
			for name, src := range map[string]string{
				"pkg/__init__.py":       config,
				"other/pkg/__init__.py": config,
				"pkg/app.py":            "from . import Config\n\ndef read(): return Config.load()\n",
				"pkg/sub/__init__.py":   "",
				"pkg/sub/app.py":        "from .. import Config as C\n\ndef read(): return C.load()\n",
			} {
				writeFileMk(t, filepath.Join(root, name), src)
			}
			store, idx := indexPythonRepo(t, backend, root)
			const method = "repo/pkg/__init__.py::Config.load"
			const caller = "repo/pkg/app.py::read"
			require.Equal(t, []string{method}, pythonCallTargets(store, caller))
			require.Equal(t, []string{method}, pythonCallTargets(store, "repo/pkg/sub/app.py::read"))

			// Same stem and symbol, but a direct import cannot reuse the method.
			app := filepath.Join(root, "pkg", "app.py")
			bumpMtime(t, app, "from .Config import load\n\ndef read(): return load()\n")
			require.NoError(t, idx.IndexFile(app))
			require.Equal(t, []string{"unresolved::extern::./pkg/Config::load"}, pythonCallTargets(store, caller))
		})
	}
}

// `from . import Config` can name a class that the package's __init__.py
// declares itself. Both the constructor call and a method call must reach it,
// before and after the caller is saved.
func TestPythonRelativeImportPackageClassDefinedInInit(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			const config = "class Config:\n    @classmethod\n    def load(cls): return cls()\n"
			const source = "from . import Config\n\ndef make(): return Config()\ndef read(): return Config.load()\n"
			writeFileMk(t, filepath.Join(root, "pkg", "__init__.py"), config)
			app := filepath.Join(root, "pkg", "app.py")
			writeFileMk(t, app, source)
			store, idx := indexPythonRepo(t, backend, root)
			check := func() {
				t.Helper()
				var made []string
				for _, e := range store.GetOutEdges("repo/pkg/app.py::make") {
					if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeInstantiates {
						made = append(made, e.To)
					}
				}
				require.NotEmpty(t, made)
				for _, to := range made {
					require.Equal(t, "repo/pkg/__init__.py::Config", to)
				}
				require.Equal(t, []string{"repo/pkg/__init__.py::Config.load"},
					pythonCallTargets(store, "repo/pkg/app.py::read"))
			}
			check()
			bumpMtime(t, app, "import os\n"+source)
			require.NoError(t, idx.IndexFile(app))
			check()
		})
	}
}

func TestPythonRelativeImportKeepsLocalFallback(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "pkg", "__init__.py"), "")
	writeFileMk(t, filepath.Join(root, "pkg", "app.py"), `try:
    from ._speedups import compute
except ImportError:
    def compute(): return 1

def run(): return compute()
`)
	store, _ := indexPythonRepo(t, "memory", root)
	require.Equal(t, []string{"repo/pkg/app.py::compute"}, pythonCallTargets(store, "repo/pkg/app.py::run"))
}

// The inner function of a decorator often has the decorator's own name. The
// import can only mean the outer one.
func TestPythonRelativeImportOfADecoratorWithANamesakeInside(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "pkg", "__init__.py"), "")
	writeFileMk(t, filepath.Join(root, "pkg", "base.py"), "def once(fn):\n    def once(self):\n        return fn(self)\n    return once\n")
	writeFileMk(t, filepath.Join(root, "pkg", "app.py"), "from .base import once\n\ndef run(): return once(print)\n")
	store, _ := indexPythonRepo(t, "memory", root)
	require.Equal(t, []string{"repo/pkg/base.py::once"}, pythonCallTargets(store, "repo/pkg/app.py::run"))
}
