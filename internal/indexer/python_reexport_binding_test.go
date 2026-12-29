//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A name a package's __init__.py re-exports binds to its definition, bare
// (`from pkg import get`) or module-qualified (`pkg.get`), through a chain of
// packages and under an alias on either side, with the packages at the root
// or under src/ (#3046).
func TestPythonReexportedNameBinds(t *testing.T) {
	const caller = `import mylib
import pkg
from mylib import get
from mylib.api import get as get2
from pkg import get as pget, fetch
from pkg import get as g2
from mylib import loads, missing
from a.b import f as abf


def only_bare():
    return get("u")


def only_qual():
    return mylib.get("u")


def from_module():
    return get2("u")


def chain_bare():
    return pget("u")


def chain_qual():
    return pkg.get("u")


def alias_bare():
    return fetch("u")


def alias_qual():
    return pkg.fetch("u")


def caller_alias():
    return g2("u")


def sub_shadow():
    return abf()


def unindexed_bare():
    return loads("x"), missing()


def unindexed_qual():
    return mylib.loads("x")
`
	want := map[string]string{
		"only_bare":    "mylib/api.py::get",
		"only_qual":    "mylib/api.py::get",
		"from_module":  "mylib/api.py::get",
		"chain_bare":   "pkg/sub/impl.py::get",
		"chain_qual":   "pkg/sub/impl.py::get",
		"alias_bare":   "pkg/sub/impl.py::load",
		"alias_qual":   "pkg/sub/impl.py::load",
		"caller_alias": "pkg/sub/impl.py::get",
		// a.b re-exports f, and a subpackage a.b.f re-exports its own f: the
		// package attribute wins, as at run time.
		"sub_shadow": "a/b/real.py::f",
	}
	// Re-exports that name nothing indexed (a standard-library function, a
	// name the source module doesn't define) stay where they land without
	// the re-export lookup.
	unindexed := map[string][]string{
		"unindexed_bare": {"unresolved::extern::mylib.loads::loads", "unresolved::extern::mylib.missing::missing"},
		"unindexed_qual": {"unresolved::extern::mylib::loads"},
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, root := range []string{"", "src/"} {
			t.Run(storeKind+"/"+root, func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range map[string]string{
					root + "mylib/__init__.py":   "from .api import get, missing\nfrom json import loads\n",
					root + "mylib/api.py":        "def get(url):\n    return url\n",
					root + "other/__init__.py":   "",
					root + "other/api.py":        "def get(url):\n    return 2\n",
					root + "pkg/__init__.py":     "from .sub import get, fetch\n",
					root + "pkg/sub/__init__.py": "from .impl import get\nfrom .impl import load as fetch\n",
					root + "pkg/sub/impl.py":     "def get(url):\n    return url\n\n\ndef load(url):\n    return url\n",
					root + "a/__init__.py":       "",
					root + "a/b/__init__.py":     "from .real import f\n",
					root + "a/b/real.py":         "def f():\n    return 1\n",
					root + "a/b/f/__init__.py":   "from .core import f\n",
					root + "a/b/f/core.py":       "def f():\n    return 2\n",
					"tests/test_use.py":          caller,
				} {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				check := func(stage string) {
					for fn, target := range want {
						assert.Equal(t, []string{"repo/" + root + target}, pythonCallTargets(store, "repo/tests/test_use.py::"+fn), stage+": "+fn)
					}
					for fn, targets := range unindexed {
						assert.ElementsMatch(t, targets, pythonCallTargets(store, "repo/tests/test_use.py::"+fn), stage+": "+fn)
					}
				}
				check("fresh index")

				// A comment-only save of the caller resolves through the
				// narrower save pass and must give the same answers.
				callerPath := filepath.Join(dir, "tests/test_use.py")
				writeFileMk(t, callerPath, "# edited\n"+caller)
				require.NoError(t, idx.IndexFile(callerPath))
				check("caller save")
			})
		}
	}
}

// Packages that share a module name, a star import that may bind the name in
// one of them, and re-exports that point at each other don't bind through the
// re-export lookup: each call lands where it does without it (#3046).
func TestPythonReexportAmbiguityAndCyclesStayUnbound(t *testing.T) {
	files := map[string]string{
		"mylib/__init__.py":         "from .api import get\n",
		"mylib/api.py":              "def get(u):\n    return 1\n",
		"other/mylib/__init__.py":   "from .api import get\n",
		"other/mylib/api.py":        "def get(u):\n    return 2\n",
		"starpkg/__init__.py":       "from .api import fetch\n",
		"starpkg/api.py":            "def fetch(u):\n    return 1\n",
		"other/starpkg/__init__.py": "from .api import *\n",
		"other/starpkg/api.py":      "def fetch(u):\n    return 2\n",
		"a/__init__.py":             "from b import x\n",
		"b/__init__.py":             "from a import x\n",
		"tests/test_use.py": `import mylib
import starpkg
import a
from mylib import get
from starpkg import fetch
from a import x


def same_bare():
    return get("u")


def same_qual():
    return mylib.get("u")


def star_bare():
    return fetch("u")


def star_qual():
    return starpkg.fetch("u")


def cycle_bare():
    return x()


def cycle_qual():
    return a.x()
`,
	}
	// What each call resolves to without the re-export lookup; the qualified
	// forms bind through resolveExtern's directory match.
	want := map[string]string{
		"same_bare":  "unresolved::extern::mylib.get::get",
		"same_qual":  "repo/mylib/api.py::get",
		"star_bare":  "unresolved::extern::starpkg.fetch::fetch",
		"star_qual":  "repo/other/starpkg/api.py::fetch",
		"cycle_bare": "unresolved::extern::a.x::x",
		"cycle_qual": "unresolved::extern::a::x",
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, _ := indexPythonRepo(t, storeKind, dir)
			for fn, target := range want {
				assert.Equal(t, []string{target}, pythonCallTargets(store, "repo/tests/test_use.py::"+fn), fn)
			}
		})
	}
}

// Known gap, closed by #3062: a save that removes a re-export doesn't
// re-resolve the calls bound through it, so they keep their old target,
// while a fresh index of the same files leaves the call on
// `unresolved::extern::pkg.fetch::fetch`. #3062 flips the first assertion after the
// save to match the fresh index.
func TestPythonReexportRemovedBySaveKeepsOldTarget(t *testing.T) {
	files := map[string]string{
		"pkg/__init__.py":     "from .sub import fetch\n",
		"pkg/sub/__init__.py": "from .impl import load as fetch\n",
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"tests/test_use.py":   "from pkg import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
	}
	const caller = "repo/tests/test_use.py::use"
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range files {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			require.Equal(t, []string{"repo/pkg/sub/impl.py::load"}, pythonCallTargets(store, caller))

			sub := filepath.Join(dir, "pkg/sub/__init__.py")
			writeFileMk(t, sub, "# fetch is gone\n")
			require.NoError(t, idx.IndexFile(sub))
			assert.Equal(t, []string{"repo/pkg/sub/impl.py::load"}, pythonCallTargets(store, caller),
				"known gap (#3062): the save keeps the old target")

			fresh, _ := indexPythonRepo(t, storeKind, dir)
			assert.Equal(t, []string{"unresolved::extern::pkg.fetch::fetch"}, pythonCallTargets(fresh, caller),
				"the target #3062 has to reach")
		})
	}
}

func indexPythonRepo(t *testing.T, storeKind, dir string) (graph.Store, *Indexer) {
	t.Helper()
	return indexPythonRepoWithPrefix(t, storeKind, dir, "repo")
}

// indexPythonRepoWithPrefix is indexPythonRepo with the repository prefix
// given; "" indexes a single-repository graph.
func indexPythonRepoWithPrefix(t *testing.T, storeKind, dir, prefix string) (graph.Store, *Indexer) {
	t.Helper()
	var store graph.Store = graph.New()
	if storeKind == "sqlite" {
		_, store = newSQLiteIndexer(t)
	}
	registry := newTestRegistry()
	registry.Register(languages.NewPythonExtractor())
	idx := New(store, registry, config.Default().Index, zap.NewNop())
	if prefix != "" {
		idx.SetRepoPrefix(prefix)
	}
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return store, idx
}

func pythonCallTargets(store graph.Store, from string) []string {
	var out []string
	for _, e := range store.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			out = append(out, e.To)
		}
	}
	return out
}
