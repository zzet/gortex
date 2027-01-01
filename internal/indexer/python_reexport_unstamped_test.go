//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
)

// A call through an import alias (`from pkg import fetch as get`, then
// `get()`) comes back when its re-export is removed and put back, also when
// its import binding has no re-export stamps, as in a store a release wrote:
// the removal reads the caller again, so the import binding is decided, and
// stamped, as a fresh index does.
func TestPythonReexportAliasedCallComesBackWithoutAStampedImport(t *testing.T) {
	const top = "from .impl import fetch\n"
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%v", batch), func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"pkg/__init__.py":   top,
				"pkg/impl.py":       "def fetch(url):\n    return url\n",
				"tests/test_use.py": "from pkg import fetch as get\n\n\ndef use():\n    return get(\"u\")\n",
			}
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, "memory", dir)
			const use = "repo/tests/test_use.py::use"
			require.Equal(t, []string{"repo/pkg/impl.py::fetch"}, pythonCallTargets(store, use))
			stripped := 0
			for _, e := range store.GetOutEdges("repo/tests/test_use.py") {
				if e.Kind == graph.EdgeImports && e.Meta[graph.PyReexportViaMeta] != nil {
					delete(e.Meta, graph.PyReexportViaMeta)
					delete(e.Meta, graph.PyReexportStubMeta)
					stripped++
				}
			}
			require.Equal(t, 1, stripped, "the import binding was bound through the re-export")

			save := func(body string) {
				writeFileMk(t, filepath.Join(dir, "pkg/__init__.py"), body)
				if batch {
					_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/__init__.py"})
					require.NoError(t, err)
				} else {
					require.NoError(t, idx.IndexFile(filepath.Join(dir, "pkg/__init__.py")))
				}
			}
			save("# fetch is gone\n")
			require.NotEqual(t, []string{"repo/pkg/impl.py::fetch"}, pythonCallTargets(store, use), "the removal parks the call")
			save(top)
			assert.Equal(t, []string{"repo/pkg/impl.py::fetch"}, pythonCallTargets(store, use), "the call is linked again")
		})
	}
}

// In a store a release wrote, no reference carries re-export stamps. A save
// that removes a re-export, and one that puts it back, still decides the
// references bound through it as a fresh index does: a reference without
// stamps whose import path names the changed package and name is read again,
// relative imports of the package included. So does a batch that deletes the
// package's __init__ file, and one whose reader changes between its prepared
// read and the commit (read again alone, under the repository prefix).
func TestPythonReexportSaveDecidesUnstampedReferences(t *testing.T) {
	const top = "from .impl import fetch\n"
	const deleted = "" // the batch deletes the __init__ file; a deletion read alone parks nothing
	caller := "from pkg import fetch\nfrom pkg import fetch as get\nimport pkg\n\n\n" +
		"def use():\n    return fetch(\"u\")\n\n\ndef aliased():\n    return get(\"u\")\n\n\ndef qual():\n    return pkg.fetch(\"u\")\n"
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"file", "batch", "moved"} {
			batch := mode != "file"
			t.Run(storeKind+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				files := map[string]string{
					"pkg/__init__.py":   top,
					"pkg/impl.py":       "def fetch(url):\n    return url\n",
					"tests/test_use.py": caller,
					"pkg/sib.py":        "from . import fetch as get\n\n\ndef sib():\n    return get(\"u\")\n",
					"pkg/sub/deep.py":   "from .. import fetch\n\n\ndef deep():\n    return fetch(\"u\")\n",
				}
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				// Each removal starts from references without stamps, as a
				// release wrote them; a restore wakes what the removal parked.
				strip := func() {
					var moves []graph.EdgeReindex
					for _, e := range store.AllEdges() {
						if _, ok := e.Meta[graph.PyReexportViaMeta]; ok {
							e.Meta = maps.Clone(e.Meta)
							delete(e.Meta, graph.PyReexportViaMeta)
							delete(e.Meta, graph.PyReexportStubMeta)
							moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
						}
					}
					require.NotEmpty(t, moves, "references were bound through the re-export")
					graph.ApplyEdgeReindexes(store, moves)
					for _, e := range store.AllEdges() {
						require.Nil(t, e.Meta[graph.PyReexportViaMeta], "%s -> %s keeps its stamps", e.From, e.To)
					}
				}

				steps := []string{"# fetch is gone\n", top}
				if batch {
					steps = append(steps, deleted, top)
				}
				for i, body := range steps {
					initPath := filepath.Join(dir, "pkg/__init__.py")
					if i%2 == 0 {
						strip()
					}
					if body == deleted {
						require.NoError(t, os.Remove(initPath))
					} else {
						writeFileMk(t, initPath, body)
					}
					if mode == "moved" {
						fs, err := source.NewFilesystemSource(dir)
						require.NoError(t, err)
						idx.SetContentSource(&movedOnSecondRead{ContentSource: fs, path: "pkg/sib.py"})
						_, err = idx.IncrementalReindexPaths(dir, []string{"pkg/__init__.py"})
						idx.SetContentSource(nil)
						require.NoError(t, fs.Close())
						require.NoError(t, err)
					} else if batch {
						_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/__init__.py"})
						require.NoError(t, err)
					} else {
						require.NoError(t, idx.IndexFile(filepath.Join(dir, "pkg/__init__.py")))
					}
					fresh, _ := indexPythonRepo(t, storeKind, dir)
					assert.Equal(t, pythonReferenceState(fresh), pythonReferenceState(store), "after %q", body)
				}
			})
		}
	}
}
