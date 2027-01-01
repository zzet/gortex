//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A worktree can have a class that the main checkout lacks, and the other way round. The unchanged
// files have the links of a clean index of the worktree either way, also when the links of the main
// checkout were parked by a save.
func TestWorktreeLinksFollowAPythonClass(t *testing.T) {
	const gone = "def rest():\n    return 1\n"
	const with = gone + "\n\nclass Options:\n    def __init__(self):\n        self.a = 1\n\n    def insert(self, a):\n        return a\n"
	tree := map[string]string{
		"app/__init__.py":  "from app.options import Options\n",
		"app/options.py":   gone,
		"app/rel.py":       "from .options import Options\n\n\ndef rel():\n    o = Options()\n    return o.insert(1)\n",
		"app/other.py":     "class Response:\n    def insert(self, a):\n        return a\n",
		"web/direct.py":    "from app.options import Options\n\n\ndef make():\n    o = Options()\n    o.insert(1)\n    return o\n",
		"web/alias.py":     "from app.options import Options as O\n\n\ndef make2(x: O):\n    return O().insert(x)\n",
		"web/exported.py":  "from app import Options\n\n\nclass Sub(Options):\n    def go(self):\n        return self.insert(2)\n",
		"web/module.py":    "import app.options\n\n\ndef mod():\n    return app.options.Options()\n",
		"web/helper.py":    "from web.direct import make\n\n\ndef use():\n    return make().insert(3)\n",
		"web/attribute.py": "from web.direct import make\n\n\nclass Holder:\n    opts = make()\n\n    def go(self):\n        return self.opts.insert(4)\n",
	}
	reg := extractorsRegistry(languages.NewPythonExtractor())
	index := func(saved bool) func(testing.TB, *store_sqlite.Store, string) {
		return func(t testing.TB, store *store_sqlite.Store, dir string) {
			file := filepath.Join(dir, "app", "options.py")
			if saved {
				require.NoError(t, os.WriteFile(file, []byte(with), 0o600))
			}
			idx := New(store, reg(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			if saved {
				require.NoError(t, os.WriteFile(file, []byte(gone), 0o600))
				_, err = idx.IncrementalReindexPaths(dir, []string{"app/options.py"})
				require.NoError(t, err)
			}
		}
	}
	requireClean := func(t *testing.T, w *typeScriptWorktree) {
		t.Helper()
		view := chainMaterialize(t, w.coordinatorFixture)
		defer view.Close()
		clean := builderOpenStore(t, "clean")
		index(false)(t, clean, w.worktree)
		require.Equal(t, rowsOfOtherFiles(clean, "app/options.py", false), rowsOfOtherFiles(view.Reader, "app/options.py", false))
	}
	worktree := func(t *testing.T, tree map[string]string, ix func(testing.TB, *store_sqlite.Store, string)) *typeScriptWorktree {
		f := newCoordinatorFixtureIndexedBy(t, tree, ix)
		b := builderWithRegistry(f.store, reg())
		c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: b})
		c.compaction.quiet = -1
		coordinatorReconcile(t, c)
		return &typeScriptWorktree{coordinatorFixture: f, reconciler: c}
	}
	commit := func(t *testing.T, w *typeScriptWorktree, content string) {
		t.Helper()
		builderWriteFile(t, w.worktree, "app/options.py", content)
		builderGit(t, w.worktree, "commit", "-a", "-m", "options")
		out := coordinatorReconcile(t, w.reconciler)
		require.True(t, out.CommitBuilt)
	}
	for _, saved := range []bool{false, true} {
		name := map[bool]string{false: "the main checkout never had it", true: "a save took it out of the main checkout"}[saved]
		t.Run(name, func(t *testing.T) {
			w := worktree(t, tree, index(saved))
			w.save(t, "app/options.py", with)
			requireClean(t, w)
		})
		t.Run(name+", committed", func(t *testing.T) {
			w := worktree(t, tree, index(saved))
			commit(t, w, with)
			requireClean(t, w)
		})
	}
	t.Run("the worktree takes it out and puts it back", func(t *testing.T) {
		full := maps.Clone(tree)
		full["app/options.py"] = with
		w := worktree(t, full, index(false))
		w.save(t, "app/options.py", gone)
		requireClean(t, w)
		w.save(t, "app/options.py", with+"\n# back\n")
		requireClean(t, w)
	})
	t.Run("commits take it out and put it back", func(t *testing.T) {
		full := maps.Clone(tree)
		full["app/options.py"] = with
		w := worktree(t, full, index(false))
		// Without the class, calls of insert end at the built-in one of a list here, where a clean
		// index takes the only other class that has it. So only the return is compared.
		commit(t, w, gone)
		commit(t, w, with+"\n# back\n")
		requireClean(t, w)
	})
}
