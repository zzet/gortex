//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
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
		"unindexed_bare": {"external-call::dep::mylib.loads", "external-call::dep::mylib.missing"},
		"unindexed_qual": {"external-call::stdlib::mylib"},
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
		"same_bare":  "external-call::dep::mylib.get",
		"same_qual":  "repo/mylib/api.py::get",
		"star_bare":  "external-call::dep::starpkg.fetch",
		"star_qual":  "repo/other/starpkg/api.py::fetch",
		"cycle_bare": "external-call::dep::a.x",
		"cycle_qual": "external-call::stdlib::a",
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

// A save that changes what a package's __init__.py re-exports leaves the
// calls and import bindings bound through it as a fresh index of the same tree
// does (#3062): a re-export removed or retargeted at either level of a chain,
// an __init__.py deleted, a caller saved first so its binding was reused, and
// a re-export source written as an absolute module. A save that leaves the
// re-exports as they were keeps the calls where they are.
func TestPythonReexportChangedBySaveMatchesFreshIndex(t *testing.T) {
	base := map[string]string{
		"pkg/__init__.py":     "from .sub import fetch\n",
		"pkg/sub/__init__.py": "from .impl import load as fetch\n",
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"pkg/sub/api.py":      "def get(url):\n    return url\n",
		"tests/test_use.py": "from pkg import fetch\nimport pkg\n\n\n" +
			"def use():\n    return fetch(\"u\")\n\n\ndef qual():\n    return pkg.fetch(\"u\")\n",
	}
	const gone = "" // a step that deletes the file
	type step map[string]string
	cases := []struct {
		name  string
		base  map[string]string
		steps []step
		moves bool // the save changes where the calls go
	}{
		{name: "removed below", steps: []step{{"pkg/sub/__init__.py": "# fetch is gone\n"}}, moves: true},
		{name: "retargeted below", steps: []step{{"pkg/sub/__init__.py": "from .api import get as fetch\n"}}, moves: true},
		{name: "removed above", steps: []step{{"pkg/__init__.py": "# fetch is gone\n"}}, moves: true},
		{name: "deleted below", steps: []step{{"pkg/sub/__init__.py": gone}}, moves: true},
		{name: "caller saved first", steps: []step{
			{"tests/test_use.py": base["tests/test_use.py"] + "# saved\n"},
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
		}, moves: true},
		{name: "absolute source", base: map[string]string{"pkg/__init__.py": "from pkg.sub import fetch\n"},
			steps: []step{{"pkg/sub/__init__.py": "from .api import get as fetch\n"}}, moves: true},
		{name: "re-exports unchanged", steps: []step{{"pkg/sub/__init__.py": "# a comment\nfrom .impl import load as fetch\n"}}},
	}
	refs := func(store graph.Store) []string {
		out := []string{}
		for _, from := range []string{"repo/tests/test_use.py::use", "repo/tests/test_use.py::qual"} {
			for _, to := range pythonCallTargets(store, from) {
				out = append(out, from+" -> "+to)
			}
		}
		for _, e := range store.GetOutEdges("repo/tests/test_use.py") {
			if e.Kind == graph.EdgeImports {
				out = append(out, "import -> "+e.To)
			}
		}
		sort.Strings(out)
		return out
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/batch=%v", tc.name, storeKind, batch)
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					files := maps.Clone(base)
					maps.Copy(files, tc.base)
					for rel, body := range files {
						writeFileMk(t, filepath.Join(dir, rel), body)
					}
					store, idx := indexPythonRepo(t, storeKind, dir)
					before := refs(store)
					require.Contains(t, before, "repo/tests/test_use.py::use -> repo/pkg/sub/impl.py::load")
					require.Contains(t, before, "repo/tests/test_use.py::qual -> repo/pkg/sub/impl.py::load")
					for _, st := range tc.steps {
						rels := slices.Sorted(maps.Keys(st))
						for _, rel := range rels {
							abs := filepath.Join(dir, rel)
							if st[rel] == gone {
								require.NoError(t, os.Remove(abs))
							} else {
								writeFileMk(t, abs, st[rel])
							}
						}
						if batch || slices.Contains(slices.Collect(maps.Values(st)), gone) {
							_, err := idx.IncrementalReindexPaths(dir, rels)
							require.NoError(t, err)
						} else {
							for _, rel := range rels {
								require.NoError(t, idx.IndexFile(filepath.Join(dir, rel)))
							}
						}
					}
					fresh, _ := indexPythonRepo(t, storeKind, dir)
					want := refs(fresh)
					assert.Equal(t, want, refs(store), "the save matches a fresh index")
					if tc.moves {
						assert.NotEqual(t, before, want, "the case changes where the calls go")
					} else {
						assert.Equal(t, before, want)
					}
				})
			}
		}
	}
}

// Only a change to what an __init__.py re-exports counts: other files, and
// saves that keep the re-exports, read nothing.
func TestPythonReexportChangeNeedsAChangedReexport(t *testing.T) {
	file := func(id string, reexports map[string]any) []*graph.Node {
		n := &graph.Node{ID: id, Kind: graph.KindFile, FilePath: id, Meta: map[string]any{}}
		if reexports != nil {
			n.Meta[graph.PyReexportsMeta] = reexports
		}
		return []*graph.Node{n}
	}
	const init = "repo/pkg/__init__.py"
	was := map[string]any{"get": "./pkg/api#get", "load": "./pkg/impl#load"}
	_, ok := pythonReexportChange(init, file(init, was), file(init, maps.Clone(was)))
	assert.False(t, ok, "unchanged")
	_, ok = pythonReexportChange("repo/pkg/api.py", file("repo/pkg/api.py", was), file("repo/pkg/api.py", nil))
	assert.False(t, ok, "not an __init__.py")
	_, ok = pythonReexportChange(init, file(init, nil), file(init, was))
	assert.False(t, ok, "nothing was bound through it before")

	now := map[string]any{"get": "./pkg/other#get"}
	change, ok := pythonReexportChange(init, file(init, was), file(init, now))
	require.True(t, ok)
	assert.Equal(t, []string{"get", "load"}, change.Names, "retargeted and removed")

	now = maps.Clone(was)
	now[graph.PyReexportStar] = "./pkg/more#*"
	change, ok = pythonReexportChange(init, file(init, was), file(init, now))
	require.True(t, ok)
	assert.Equal(t, []string{"get", "load"}, change.Names, "a star import may shadow any of them")

	change, ok = pythonReexportChange(init, file(init, was), nil)
	require.True(t, ok, "deleted")
	assert.Equal(t, init, change.Init.ID)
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

// The save parks only this repository's references: another repository's,
// and one marked cross-repo, are left to that repository and the cross-repo
// pass.
func TestPythonReexportParkingKeepsOtherRepositories(t *testing.T) {
	idx := New(graph.New(), newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	assert.True(t, idx.ownReference(&graph.Edge{FilePath: "repo/tests/test_use.py"}))
	assert.False(t, idx.ownReference(&graph.Edge{FilePath: "other/tests/test_use.py"}))
	assert.False(t, idx.ownReference(&graph.Edge{FilePath: "repository/tests/test_use.py"}))
	assert.False(t, idx.ownReference(&graph.Edge{FilePath: "repo/tests/test_use.py", CrossRepo: true}))
}
