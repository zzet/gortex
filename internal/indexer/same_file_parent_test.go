//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func sameFileParentHierarchy(r graph.Reader) []string {
	var edges []string
	for _, e := range r.AllEdges() {
		if e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeOverrides {
			edges = append(edges, fmt.Sprintf("%s -%s-> %s", e.From, e.Kind, e.To))
		}
	}
	slices.Sort(edges)
	return edges
}

// The exact issue #3408 example for Python (top-level and inside a function)
// and TypeScript: one parent and one overrides link, both to the same file.
func TestSameFileParent_FreshIndexPythonAndTypeScript(t *testing.T) {
	const (
		appPy    = "class Base:\n    def run(self):\n        return 1\n"
		topPy    = "class Base:\n    def run(self):\n        return 2\n\n\nclass Top(Base):\n    def run(self):\n        return 3\n\n\ndef make():\n    class LocalBase:\n        def run(self):\n            return 4\n\n    class LocalTop(LocalBase):\n        def run(self):\n            return 5\n"
		appTs    = "export class Base { run() { return 1; } }\n"
		topTs    = "class Base { run() { return 2; } }\nclass Top extends Base { run() { return 3; } }\n"
		localPar = "repo/test_top.py::Base"
		localFun = "repo/test_top.py::LocalBase"
		localTs  = "repo/test_top.ts::Base"
	)
	files := map[string]string{
		"repo/app.py":      appPy,
		"repo/test_top.py": topPy,
		"repo/app.ts":      appTs,
		"repo/test_top.ts": topTs,
	}
	w := newStartWorkspace(t, files, languages.NewPythonExtractor(), languages.NewTypeScriptExtractor())
	require.Equal(t, []string{
		"repo/test_top.py::LocalTop -extends-> " + localFun,
		"repo/test_top.py::LocalTop.run -overrides-> " + localFun + ".run",
		"repo/test_top.py::Top -extends-> " + localPar,
		"repo/test_top.py::Top.run -overrides-> " + localPar + ".run",
		"repo/test_top.ts::Top -extends-> " + localTs,
		"repo/test_top.ts::Top.run -overrides-> " + localTs + ".run",
	}, sameFileParentHierarchy(w.store))
}

type sameFileParentRepo struct {
	t     *testing.T
	root  string
	files map[string]string
	store *store_sqlite.Store
	mi    *MultiIndexer
}

func newSameFileParentRepo(t *testing.T, files map[string]string, ext parser.Extractor) *sameFileParentRepo {
	t.Helper()
	r := &sameFileParentRepo{t: t, root: t.TempDir(), files: maps.Clone(files)}
	for name, content := range files {
		path := filepath.Join(r.root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, content)
	}
	var err error
	r.store, err = store_sqlite.Open(filepath.Join(t.TempDir(), "same-file-parent.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.store.Close() })
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: r.root, Name: "repo"}})
	registry := parser.NewRegistry()
	registry.Register(ext)
	r.mi = NewMultiIndexer(r.store, registry, search.NewNull(), cm, zap.NewNop())
	_, err = r.mi.IndexAll()
	require.NoError(t, err)
	r.mi.ResetBatch()
	return r
}

func (r *sameFileParentRepo) save(changed map[string]string) {
	r.t.Helper()
	var paths []string
	for name, content := range changed {
		r.files[name] = content
		path := filepath.Join(r.root, name)
		require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(r.t, path, content)
		paths = append(paths, path)
	}
	slices.Sort(paths)
	_, err := r.mi.IncrementalReindexRepo("repo", paths)
	require.NoError(r.t, err)
}

// Maintainer's follow-up: a save with an unrelated change, or a save that adds
// or removes the local parent, must give the same hierarchy as a fresh index.
func TestSameFileParent_SaveAndReindexParity(t *testing.T) {
	const (
		pyA  = "class Base:\n    def show(self):\n        return 1\n"
		pyB  = "class Base:\n    def show(self):\n        return 2\n\n\nclass Second(Base):\n    def show(self):\n        return 3\n"
		tsA  = "export class Base { show() { return 1; } }\n"
		tsB  = "export class Base { show() { return 2; } }\nexport class Second extends Base { show() { return 3; } }\n"
		pyB2 = pyB + "\n\ndef unrelated():\n    return 0\n"
		tsB2 = tsB + "\nexport function unrelated() { return 0; }\n"
	)
	for _, lang := range []struct {
		name, ext, a, b, added, child, localParent, otherParent string
	}{
		{
			name: "python", ext: "py", a: pyA, b: pyB, added: pyB2,
			child:       "class Second(Base):\n    def show(self):\n        return 3\n",
			localParent: "app/b.py::Base", otherParent: "app/a.py::Base",
		},
		{
			name: "typescript", ext: "ts", a: tsA, b: tsB, added: tsB2,
			child:       "export class Second extends Base { show() { return 3; } }\n",
			localParent: "app/b.ts::Base", otherParent: "app/a.ts::Base",
		},
	} {
		t.Run(lang.name, func(t *testing.T) {
			var ext parser.Extractor = languages.NewPythonExtractor()
			if lang.name == "typescript" {
				ext = languages.NewTypeScriptExtractor()
			}
			files := map[string]string{
				"app/a." + lang.ext: lang.a,
				"app/b." + lang.ext: lang.b,
			}
			r := newSameFileParentRepo(t, files, ext)
			expected := []string{
				fmt.Sprintf("repo/app/b.%s::Second -extends-> repo/%s", lang.ext, lang.localParent),
				fmt.Sprintf("repo/app/b.%s::Second.show -overrides-> repo/%s.show", lang.ext, lang.localParent),
			}
			require.Equal(t, expected, sameFileParentHierarchy(r.store), "fresh index")

			// An unrelated save of the file must not drop the local parent.
			r.save(map[string]string{"app/b." + lang.ext: lang.added})
			require.Equal(t, expected, sameFileParentHierarchy(r.store), "unrelated save")
			require.Equal(t, sameFileParentHierarchy(newSameFileParentRepo(t, r.files, ext).store),
				sameFileParentHierarchy(r.store), "unrelated save matches fresh index")

			// Removing the local parent moves both links to the remaining Base.
			r.save(map[string]string{"app/b." + lang.ext: lang.child})
			moved := []string{
				fmt.Sprintf("repo/app/b.%s::Second -extends-> repo/%s", lang.ext, lang.otherParent),
				fmt.Sprintf("repo/app/b.%s::Second.show -overrides-> repo/%s.show", lang.ext, lang.otherParent),
			}
			require.Equal(t, moved, sameFileParentHierarchy(r.store), "local parent removed")
			require.Equal(t, sameFileParentHierarchy(newSameFileParentRepo(t, r.files, ext).store),
				sameFileParentHierarchy(r.store), "removal matches fresh index")

			// Adding the local parent back restores the same-file binding.
			r.save(map[string]string{"app/b." + lang.ext: lang.b})
			require.Equal(t, expected, sameFileParentHierarchy(r.store), "local parent restored")
			require.Equal(t, sameFileParentHierarchy(newSameFileParentRepo(t, r.files, ext).store),
				sameFileParentHierarchy(r.store), "restore matches fresh index")
		})
	}
}
