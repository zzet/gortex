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

// The calls of a class and of the __init__ methods next to them keep their own
// targets over several saves, also when the import names another module.
func TestPythonSavesDoNotMixInitCalls(t *testing.T) {
	const model = "class Foo:\n    def __init__(self, a=1):\n        self.a = a\n\n\ndef make():\n    return 1\n"
	root := t.TempDir()
	worker := "from threading import Thread\nfrom .one import Foo, make\n\n\nclass Worker(Thread):\n" +
		"    def __init__(self):\n        Thread.__init__(self)\n        self.box = Foo(1)\n\n" +
		"    def again(self):\n        self.box = Foo(2); Thread.__init__(self)\n\n\n" +
		"class Child(Worker):\n    def __init__(self):\n        super().__init__()\n        self.box = Foo(3)\n        make()\n"
	for name, body := range map[string]string{
		"pkg/__init__.py": "", "pkg/one.py": model, "pkg/two.py": model, "pkg/worker.py": worker,
	} {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	_, store := newSQLiteIndexer(t)
	mi := batchModuleIndexer(t, store, config.RepoEntry{Name: "repo", Path: root})
	_, err := mi.IndexAll()
	require.NoError(t, err)
	require.Contains(t, pythonInitRows(store), "repo/pkg/worker.py::Child.__init__:17 calls repo/pkg/one.py::Foo.__init__ ast_inferred")

	path := filepath.Join(root, "pkg", "worker.py")
	for _, change := range [][2]string{
		{"from threading", "# saved\nfrom threading"},
		{"        self.box", "        self.on = 1\n        self.box"},
		{"from .one import", "from .two import"},
		{"from .two import Foo, make\n", ""},
		{"# saved\n", "from .one import Foo, make\n"},
		{"from .one import", "from .gone import"},
		{"from .gone import", "from .two import"},
	} {
		worker = strings.ReplaceAll(worker, change[0], change[1])
		writeFile(t, path, worker)
		_, err := mi.IncrementalReindexRepo("repo", []string{path})
		require.NoError(t, err)
		_, fresh := newSQLiteIndexer(t)
		_, err = batchModuleIndexer(t, fresh, config.RepoEntry{Name: "repo", Path: root}).IndexAll()
		require.NoError(t, err)
		require.Equal(t, pythonInitRows(fresh), pythonInitRows(store), "after %q", change[1])
	}
}

// A file that imports one class of a module doesn't have the module's other
// classes: a builtin of the same name stays open, and so does the name of a
// class inside another one.
func TestPythonCallOfAClassTheFileDidNotImport(t *testing.T) {
	const class = "class %s(Exception):\n    def __init__(self, a=1):\n        self.a = a\n\n\n"
	root := t.TempDir()
	for name, body := range map[string]string{
		"pkg/__init__.py": "",
		"pkg/errors.py":   fmt.Sprintf(class, "Failure") + fmt.Sprintf(class, "TimeoutError") + "class Outer:\n    class Inner:\n        def __init__(self):\n            self.a = 1\n",
		"pkg/use.py":      "from .errors import Failure\n\n\ndef a():\n    return Failure()\n\n\ndef b():\n    return TimeoutError()\n\n\ndef c():\n    return Inner()\n",
		"pkg/inside.py":   "from .errors import Failure\n\n\nclass Model:\n    class Failure:\n        def __init__(self):\n            self.a = 1\n\n\ndef e():\n    return Failure(\"a\")\n",
		"pkg/again.py":    "from sqlalchemy import Column\n",
		"pkg/passed.py":   "from .again import Column\nfrom .schema import helper\n\n\ndef f():\n    helper()\n    return Column()\n",
		"pkg/schema.py":   fmt.Sprintf(class, "Column") + "def helper():\n    return 1\n",
		"pkg/alias.py":    "from .errors import Failure as Column\nfrom .schema import helper as Failure\n\n\ndef g():\n    return Column(), Failure()\n",
		"pkg/named.py":    "def d():\n    from .errors import TimeoutError\n    return TimeoutError()\n",
	} {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, []string{
		"pkg/alias.py::g:6 calls unresolved::Column ",
		"pkg/alias.py::g:6 calls unresolved::Failure ",
		"pkg/inside.py::e:11 calls pkg/errors.py::Failure ast_resolved",
		"pkg/inside.py::e:11 calls pkg/errors.py::Failure.__init__ ast_inferred",
		"pkg/named.py::d:3 calls pkg/errors.py::TimeoutError ast_resolved",
		"pkg/named.py::d:3 calls pkg/errors.py::TimeoutError.__init__ ast_inferred",
		"pkg/passed.py::f:6 calls pkg/schema.py::helper ast_resolved",
		"pkg/passed.py::f:7 calls unresolved::Column ",
		"pkg/use.py::a:5 calls pkg/errors.py::Failure ast_resolved",
		"pkg/use.py::a:5 calls pkg/errors.py::Failure.__init__ ast_inferred",
		"pkg/use.py::b:9 calls unresolved::TimeoutError ",
		"pkg/use.py::c:13 calls unresolved::Inner ",
	}, pythonInitRows(store))
}
