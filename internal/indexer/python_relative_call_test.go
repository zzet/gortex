//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
				for _, name := range []string{"area", "decoy"} {
					writeFileMk(t, filepath.Join(root, "pkg", name+".py"), "def helper(): return 1\n")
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
				check := func(module string) {
					t.Helper()
					for _, caller := range []string{"direct", "renamed", "qualified"} {
						require.Equal(t, []string{"repo/pkg/" + module + ".py::helper"},
							pythonCallTargets(store, "repo/pkg/app.py::"+caller), caller)
					}
				}
				check("decoy")
				for _, module := range []string{"area", "decoy"} {
					bumpMtime(t, app, source(module))
					if mode == "single" {
						require.NoError(t, idx.IndexFile(app))
					} else {
						_, err := idx.IncrementalReindexPaths(root, []string{app})
						require.NoError(t, err)
					}
					check(module)
				}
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
