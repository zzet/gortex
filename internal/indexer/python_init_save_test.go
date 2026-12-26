//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// pythonInitRows lists the calls and tests rows of the graph.
func pythonInitRows(store graph.Store) []string {
	var rows []string
	for _, e := range store.AllEdges() {
		if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeTests {
			rows = append(rows, fmt.Sprintf("%s:%d %s %s %s", e.From, e.Line, e.Kind, e.To, e.Origin))
		}
	}
	sort.Strings(rows)
	return rows
}

// A call of a Python class also calls its __init__. Saving a file must keep
// those calls and the tests rows a fresh index gives them, also if nothing but
// a comment changed.
func TestPythonSaveKeepsCallsOfInit(t *testing.T) {
	files := map[string]string{
		"pkg/__init__.py": "",
		"pkg/deco.py":     "def register(cls):\n    return cls\n",
		"pkg/models.py": "from pkg.deco import register\n\n\n@register\nclass Foo:\n    def __init__(self, a=1):\n        self.a = a\n\n\n" +
			"class Bar(Foo):\n    def run(self):\n        return Foo(2)\n",
		"pkg/use.py": "from pkg.models import Bar, Foo\n\n\ndef make():\n    return Foo()\n\n\ndef make_bar():\n    return Bar()\n",
		"pkg/worker.py": "from threading import Thread\nfrom pkg.models import Foo\n\n\nclass Worker(Thread):\n    def __init__(self):\n        Thread.__init__(self)\n" +
			"        self.box = Foo(1)\n\n    def again(self):\n        self.box = Foo(2); Thread.__init__(self)\n",
		"tests/test_use.py": "from pkg.models import Bar, Foo\nfrom pkg.use import make\n\n\ndef test_make():\n    assert make().a == Foo().a\n\n\ndef test_bar():\n    assert Bar().a\n",
	}
	root := t.TempDir()
	for name, body := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	_, store := newSQLiteIndexer(t)
	mi := batchModuleIndexer(t, store, config.RepoEntry{Name: "repo", Path: root})
	_, err := mi.IndexAll()
	require.NoError(t, err)
	require.Contains(t, pythonInitRows(store), "repo/pkg/use.py::make:5 calls repo/pkg/models.py::Foo.__init__ ast_inferred")
	require.Contains(t, pythonInitRows(store), "repo/pkg/use.py::make_bar:9 calls repo/pkg/models.py::Foo.__init__ ast_inferred")

	names := []string{"pkg/models.py", "pkg/use.py", "pkg/worker.py", "tests/test_use.py", "pkg/deco.py"}
	for _, change := range []func(string) string{
		func(body string) string { return body + "# saved\n" },
		func(body string) string { return "# saved\n" + body },
		func(body string) string {
			return strings.NewReplacer(":\n    return ", ":\n    done = 1\n    return ", "        self.box", "        self.on = 1\n        self.box").Replace(body)
		},
	} {
		for _, name := range names {
			path := filepath.Join(root, filepath.FromSlash(name))
			files[name] = change(files[name])
			writeFile(t, path, files[name])
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
			_, fresh := newSQLiteIndexer(t)
			_, err = batchModuleIndexer(t, fresh, config.RepoEntry{Name: "repo", Path: root}).IndexAll()
			require.NoError(t, err)
			require.Equal(t, pythonInitRows(fresh), pythonInitRows(store), "after saving %s", name)
		}
	}
}
