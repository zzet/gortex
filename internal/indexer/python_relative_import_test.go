//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// nodeIDReadStore records the node IDs asked of the store, and the calls.
type nodeIDReadStore struct {
	*store_sqlite.Store
	mu    sync.Mutex
	asked map[string]int
	calls int
}

func (s *nodeIDReadStore) note(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	for _, id := range ids {
		s.asked[id]++
	}
}

func (s *nodeIDReadStore) GetNode(id string) *graph.Node {
	s.note(id)
	return s.Store.GetNode(id)
}

func (s *nodeIDReadStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.note(ids...)
	return s.Store.GetNodesByIDs(ids)
}

// take returns the counts since the last call.
func (s *nodeIDReadStore) take() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.asked
	s.asked = map[string]int{}
	return out
}

// A relative import leads to the file it names in a new index and after a save,
// with and without a repository prefix, and a save equals a new index.
func TestPythonRelativeImportReachesItsFile(t *testing.T) {
	const body = "from .util import f\nfrom . import sub\nfrom .missing import g\n"
	tree := func(t *testing.T, main string) string {
		root := t.TempDir()
		writeFileMk(t, filepath.Join(root, "pkg", "main.py"), main)
		writeFileMk(t, filepath.Join(root, "pkg", "util.py"), "def f():\n    pass\n")
		writeFileMk(t, filepath.Join(root, "pkg", "other.py"), "def h():\n    pass\n")
		writeFileMk(t, filepath.Join(root, "pkg", "sub", "__init__.py"), "")
		return root
	}
	// index returns the store and a function that saves one file.
	index := func(t *testing.T, root, prefix string) (*nodeIDReadStore, func(string)) {
		_, raw := newSQLiteIndexer(t)
		store := &nodeIDReadStore{Store: raw, asked: map[string]int{}}
		registry := newTestRegistry()
		registry.Register(languages.NewPythonExtractor())
		if prefix == "" {
			idx := New(store, registry, config.Default().Index, zap.NewNop())
			_, err := idx.Index(root)
			require.NoError(t, err)
			return store, func(path string) { require.NoError(t, idx.IndexFile(path)) }
		}
		cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: prefix, Path: root}}}
		cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, cfg.Save())
		manager, err := config.NewConfigManager(cfg.ConfigPath())
		require.NoError(t, err)
		mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		_, err = mi.IndexAll()
		require.NoError(t, err)
		return store, func(path string) {
			_, err := mi.IncrementalReindexRepo(prefix, []string{path})
			require.NoError(t, err)
		}
	}
	type link struct {
		to     string
		origin string
	}
	imports := func(store graph.Store, file string) map[int]link {
		out := map[int]link{}
		for _, edge := range store.GetOutEdges(file) {
			if edge.Kind == graph.EdgeImports {
				out[edge.Line] = link{edge.To, edge.Origin}
			}
		}
		return out
	}
	// "pkg" is also the name of the package.
	for _, prefix := range []string{"", "repo", "pkg"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath(prefix, rel) }
			root := tree(t, body)
			path := filepath.Join(root, "pkg", "main.py")
			store, save := index(t, root, prefix)

			got := imports(store, at("pkg/main.py"))
			require.Equal(t, at("pkg/util.py"), got[1].to)
			require.Equal(t, at("pkg/sub/__init__.py"), got[2].to)
			require.NotEqual(t, at("pkg/missing.py"), got[3].to)

			store.take()
			saved := "# saved\n" + body
			writeFile(t, path, saved)
			save(path)
			// Only a search for the module asks for its other form.
			require.Zero(t, store.take()[at("pkg/util/__init__.py")], "an unchanged import is not searched again")
			fresh, _ := index(t, tree(t, saved), prefix)
			require.Equal(t, imports(fresh, at("pkg/main.py")), imports(store, at("pkg/main.py")))

			store.take()
			saved = "from .other import h\n" + body
			writeFile(t, path, saved)
			save(path)
			require.NotZero(t, store.take()[at("pkg/other/__init__.py")], "a new import is searched")
			fresh, _ = index(t, tree(t, saved), prefix)
			require.Equal(t, imports(fresh, at("pkg/main.py")), imports(store, at("pkg/main.py")))
			require.Equal(t, at("pkg/other.py"), imports(store, at("pkg/main.py"))[1].to)

			// The imports of an unchanged save cost no call, a miss included.
			calls := func(imports string) int {
				main := imports + "\n\ndef main():\n    return unknown()\n"
				root := tree(t, main)
				path := filepath.Join(root, "pkg", "main.py")
				store, save := index(t, root, prefix)
				writeFile(t, path, "# saved\n"+main)
				store.mu.Lock()
				store.calls = 0
				store.mu.Unlock()
				save(path)
				store.mu.Lock()
				defer store.mu.Unlock()
				return store.calls
			}
			require.Equal(t, calls("import os\n"), calls("import os\n"+body))
		})
	}
}
