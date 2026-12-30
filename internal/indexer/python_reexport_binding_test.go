//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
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
// shadowed by a definition of the same name, an __init__.py deleted, a caller
// saved first so its binding was reused, and a re-export source written as an
// absolute module. The edges must match a fresh index field by field, not
// only by target. A save that leaves the re-exports as they were keeps the
// calls where they are.
func TestPythonReexportChangedBySaveMatchesFreshIndex(t *testing.T) {
	const callerImports = "from pkg import fetch\nimport pkg\n\n\n"
	const callerBody = "def use():\n    return fetch(\"u\")\n\n\ndef qual():\n    return pkg.fetch(\"u\")\n"
	// A function added above the calls: a structural save of the caller,
	// which takes their earlier links through the reuse path.
	const structuralCaller = callerImports + "def added():\n    return 1\n\n\n" + callerBody
	// A re-export that keeps the name, so the reused link matches the call.
	plain := map[string]string{
		"pkg/sub/__init__.py": "from .impl import fetch\n",
		"pkg/sub/impl.py":     "def fetch(url):\n    return url\n",
	}
	base := map[string]string{
		"pkg/__init__.py":     "from .sub import fetch\n",
		"pkg/sub/__init__.py": "from .impl import load as fetch\n",
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"pkg/sub/api.py":      "def get(url):\n    return url\n",
		"tests/test_use.py":   callerImports + callerBody,
		// A relative import, whose call the resolver marks as resolved.
		"pkg/rel.py": "from .sub import fetch\n\n\ndef relcall():\n    return fetch(\"r\")\n",
	}
	const shadow = "\n\ndef fetch(url):\n    return url\n"
	const overloaded = "from typing import overload\n" + "from .impl import load as fetch\n\n\n" +
		"@overload\ndef fetch(url: int) -> int: ...\n"
	const gone = "" // a step that deletes the file
	const overloads = "from typing import overload\n\n\n" +
		"@overload\ndef composite(url: int) -> int: ...\n\n\n" +
		"@overload\ndef composite(url: str) -> str: ...\n\n\n" +
		"def composite(url):\n    return url\n"
	type step map[string]string
	// A save of more files than a batch chunk holds, with a caller that
	// sorts first, so its chunk is committed before the __init__.py's.
	early, earlyStep := map[string]string{"a/use.py": callerImports + callerBody}, step{
		"pkg/sub/__init__.py": base["pkg/sub/__init__.py"],
		"a/use.py":            "# touched\n" + callerImports + callerBody,
	}
	for i := range incrementalBatchFiles {
		filler := fmt.Sprintf("b/f%02d.py", i)
		early[filler] = "def f():\n    return 1\n"
		earlyStep[filler] = "# touched\ndef f():\n    return 1\n"
	}
	deletedEarly := maps.Clone(earlyStep)
	deletedEarly["pkg/sub/__init__.py"] = gone
	cases := []struct {
		name    string
		base    map[string]string
		without string // a base file the case leaves out
		target  string // where the calls go before the saves, if not impl.py::load
		steps   []step
		moves   bool // the save changes where the calls go
	}{
		{name: "removed below", steps: []step{{"pkg/sub/__init__.py": "# fetch is gone\n"}}, moves: true},
		{name: "retargeted below", steps: []step{{"pkg/sub/__init__.py": "from .api import get as fetch\n"}}, moves: true},
		{name: "removed above", steps: []step{{"pkg/__init__.py": "# fetch is gone\n"}}, moves: true},
		{name: "shadowed below", steps: []step{{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"] + shadow}}, moves: true},
		{name: "shadowed above", steps: []step{{"pkg/__init__.py": base["pkg/__init__.py"] + shadow}}, moves: true},
		// A lone @overload stub doesn't shadow the re-export; the same
		// definition without the decorator does, under the same node ID.
		{name: "overload stub made a definition", steps: []step{
			{"pkg/sub/__init__.py": overloaded},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"] + shadow},
		}, moves: true},
		{name: "deleted below", steps: []step{{"pkg/sub/__init__.py": gone}}, moves: true},
		// The deletion parks the calls before the batch reads the caller.
		{name: "deleted below with the caller", steps: []step{
			{"pkg/sub/__init__.py": gone, "tests/test_use.py": "# touched\n" + callerImports + callerBody},
		}, moves: true},
		{name: "deleted above with the caller", without: "pkg/rel.py", steps: []step{
			{"pkg/__init__.py": gone, "tests/test_use.py": "# touched\n" + callerImports + callerBody},
		}, moves: true},
		{name: "deleted below with a caller in an earlier chunk", base: early, steps: []step{deletedEarly}, moves: true},
		{name: "caller saved first", steps: []step{
			{"tests/test_use.py": structuralCaller},
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
		}, moves: true},
		{name: "plain re-export retargeted", base: plain, target: "repo/pkg/sub/impl.py::fetch",
			steps: []step{{"pkg/sub/__init__.py": "from .api import get as fetch\n"}}, moves: true},
		{name: "plain re-export, caller saved first", base: plain, target: "repo/pkg/sub/impl.py::fetch", steps: []step{
			{"tests/test_use.py": structuralCaller},
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
		}, moves: true},
		{name: "plain re-export, caller saved with it", base: plain, target: "repo/pkg/sub/impl.py::fetch", steps: []step{
			{"tests/test_use.py": structuralCaller, "pkg/sub/__init__.py": "from .api import get as fetch\n"},
		}, moves: true},
		{name: "absolute source", base: map[string]string{"pkg/__init__.py": "from pkg.sub import fetch\n"},
			steps: []step{{"pkg/sub/__init__.py": "from .api import get as fetch\n"}}, moves: true},
		{name: "re-exports unchanged", steps: []step{{"pkg/sub/__init__.py": "# a comment\nfrom .impl import load as fetch\n"}}},
		// The way back: the calls parked by the first save bind again.
		{name: "removed, then put back", steps: []step{
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"]},
		}},
		{name: "removed above, then put back", steps: []step{
			{"pkg/__init__.py": "# fetch is gone\n"},
			{"pkg/__init__.py": base["pkg/__init__.py"]},
		}},
		{name: "retargeted, then back", steps: []step{
			{"pkg/sub/__init__.py": "from .api import get as fetch\n"},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"]},
		}},
		{name: "deleted, then restored", steps: []step{
			{"pkg/sub/__init__.py": gone},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"]},
		}},
		{name: "removed, caller saved, then put back", steps: []step{
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
			{"tests/test_use.py": structuralCaller},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"]},
		}},
		// Without pkg/rel.py: while pkg/__init__.py is gone, `import pkg`
		// binds to it, and main leaves it there after the restore too.
		{name: "deleted above, then restored", without: "pkg/rel.py", steps: []step{
			{"pkg/__init__.py": gone},
			{"pkg/__init__.py": base["pkg/__init__.py"]},
		}},
		// The caller saved in the same batch as the restore, as a branch
		// switch does.
		{name: "removed, then put back with the caller", steps: []step{
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
			{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"], "tests/test_use.py": "# touched\n" + callerImports + callerBody},
		}},
		{name: "removed above, then put back with the caller", steps: []step{
			{"pkg/__init__.py": "# fetch is gone\n"},
			{"pkg/__init__.py": base["pkg/__init__.py"], "tests/test_use.py": "# touched\n" + callerImports + callerBody},
		}},
		// The caller spells the name as the package above aliases it.
		{name: "removed, then put back with the caller, aliased above",
			base: map[string]string{
				"pkg/__init__.py":   "from .sub import fetch as get\n",
				"tests/test_use.py": "from pkg import get\nimport pkg\n\n\ndef use():\n    return get(\"u\")\n\n\ndef qual():\n    return pkg.get(\"u\")\n",
			},
			steps: []step{
				{"pkg/sub/__init__.py": "# fetch is gone\n"},
				{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"], "tests/test_use.py": "# touched\nfrom pkg import get\nimport pkg\n\n\ndef use():\n    return get(\"u\")\n\n\ndef qual():\n    return pkg.get(\"u\")\n"},
			}},
		// A module the caller imports is deleted and restored while it waits,
		// so the caller is re-derived without its earlier links.
		{name: "removed, an import of the caller deleted, then put back",
			base: map[string]string{
				"pkg/extra.py":      "def more():\n    return 1\n",
				"tests/test_use.py": "from pkg.extra import more\n" + callerImports + callerBody,
			},
			steps: []step{
				{"pkg/sub/__init__.py": "# fetch is gone\n"},
				{"pkg/extra.py": gone},
				{"pkg/extra.py": "def more():\n    return 1\n"},
				{"pkg/sub/__init__.py": base["pkg/sub/__init__.py"]},
			}},
		{name: "removed, then put back with a caller in an earlier chunk", base: early, steps: []step{
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
			earlyStep,
		}},
		// The name comes back as a definition, not a re-export.
		{name: "removed, then defined", moves: true, steps: []step{
			{"pkg/sub/__init__.py": "# fetch is gone\n"},
			{"pkg/sub/__init__.py": "def fetch(url):\n    return url\n"},
		}},
		{name: "removed above, then defined", moves: true, steps: []step{
			{"pkg/__init__.py": "# fetch is gone\n"},
			{"pkg/__init__.py": "def fetch(url):\n    return url\n"},
		}},
		// A package that re-exports from below its direct child, past an
		// __init__ that re-exports nothing.
		{name: "removed past the parent, then put back", without: "pkg/rel.py", target: "repo/pkg/sub/inner/impl.py::load",
			base: map[string]string{
				"pkg/__init__.py":           "from .sub.inner import fetch\n",
				"pkg/sub/__init__.py":       "",
				"pkg/sub/inner/__init__.py": "from .impl import load as fetch\n",
				"pkg/sub/inner/impl.py":     "def load(url):\n    return url\n",
			},
			steps: []step{
				{"pkg/sub/inner/__init__.py": "# fetch is gone\n"},
				{"pkg/sub/inner/__init__.py": "from .impl import load as fetch\n"},
			}},
		// The __init__ the calls import from names a function with overloads.
		{name: "retargeted above, to overloads", base: map[string]string{"pkg/_orm.py": overloads},
			steps: []step{{"pkg/__init__.py": "from ._orm import composite as fetch\n"}}, moves: true},
	}
	refs := pythonReferenceState
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/batch=%v", tc.name, storeKind, batch)
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					files := maps.Clone(base)
					maps.Copy(files, tc.base)
					delete(files, tc.without)
					for rel, body := range files {
						writeFileMk(t, filepath.Join(dir, rel), body)
					}
					store, idx := indexPythonRepo(t, storeKind, dir)
					before := refs(store)
					target := cmp.Or(tc.target, "repo/pkg/sub/impl.py::load")
					for _, from := range []string{"repo/tests/test_use.py::use", "repo/tests/test_use.py::qual", "repo/pkg/rel.py::relcall"} {
						if tc.without != "" && strings.HasPrefix(from, "repo/"+tc.without) {
							continue
						}
						require.Equal(t, []string{target}, pythonCallTargets(store, from), from)
					}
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
	_, ok = pythonReexportChange(init, file(init, nil), file(init, nil))
	assert.False(t, ok, "re-exports nothing, before or after")
	defined := append(file(init, nil), &graph.Node{ID: init + "::fetch", Kind: graph.KindFunction, Name: "fetch", FilePath: init})
	change, ok := pythonReexportChange(init, file(init, nil), defined)
	require.True(t, ok)
	assert.Empty(t, change.Names)
	assert.Equal(t, []string{"fetch"}, change.Added, "a name defined anew wakes its references")
	_, ok = pythonReexportChange(init, defined, defined)
	assert.False(t, ok, "the same definition before and after, nothing re-exported")
	change, ok = pythonReexportChange(init, nil, file(init, was))
	require.True(t, ok)
	assert.Empty(t, change.Names, "a new file: nothing was bound through it")
	assert.Equal(t, []string{"get", "load"}, change.Added, "references parked for its names wake")

	now := map[string]any{"get": "./pkg/other#get"}
	change, ok = pythonReexportChange(init, file(init, was), file(init, now))
	require.True(t, ok)
	assert.Equal(t, []string{"get", "load"}, change.Names, "retargeted and removed")
	assert.Equal(t, []string{"get"}, change.Added, "retargeted")
	change, ok = pythonReexportChange(init, file(init, now), file(init, was))
	require.True(t, ok)
	assert.Equal(t, []string{"get"}, change.Names, "retargeted back")
	assert.Equal(t, []string{"get", "load"}, change.Added, "retargeted back, and put back")

	now = maps.Clone(was)
	now[graph.PyReexportStar] = "./pkg/more#*"
	change, ok = pythonReexportChange(init, file(init, was), file(init, now))
	require.True(t, ok)
	assert.Equal(t, []string{"get", "load"}, change.Names, "a star import may shadow any of them")

	def := &graph.Node{ID: init + "::load", Kind: graph.KindFunction, Name: "load", FilePath: init}
	change, ok = pythonReexportChange(init, file(init, was), append(file(init, maps.Clone(was)), def))
	require.True(t, ok)
	assert.Equal(t, []string{"load"}, change.Names, "a definition of the name, which the resolver prefers")
	_, ok = pythonReexportChange(init, append(file(init, was), def), append(file(init, maps.Clone(was)), def))
	assert.False(t, ok, "the same definition before and after")
	stub := &graph.Node{ID: def.ID, Kind: def.Kind, Name: def.Name, FilePath: init, Meta: map[string]any{"py_overload": true}}
	change, ok = pythonReexportChange(init, append(file(init, was), stub), append(file(init, maps.Clone(was)), def))
	require.True(t, ok)
	assert.Equal(t, []string{"load"}, change.Names, "an overload stub made a definition, under the same ID")

	change, ok = pythonReexportChange(init, file(init, was), nil)
	require.True(t, ok, "deleted")
	assert.Equal(t, init, change.Init.ID)
}

// pythonReferenceState lists every call and import edge of the Python files
// with the fields a save could leave behind. It leaves out parked_prev_to,
// which graph.RecordParkedPrevTo writes for any parked reference and which
// SQLite keeps on one that stays unresolved.
func pythonReferenceState(store graph.Store) []string {
	out := []string{}
	for _, e := range store.AllEdges() {
		if (e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeImports) || filepath.Ext(e.FilePath) != ".py" {
			continue
		}
		meta := make([]string, 0, len(e.Meta))
		for _, k := range slices.Sorted(maps.Keys(e.Meta)) {
			// A parked reference keeps the stamps of the re-export it waits
			// for, which a fresh index has no reason to write.
			waiting := graph.PyReexportWaits(e.To) && (k == graph.PyReexportViaMeta || k == graph.PyReexportStubMeta)
			if k != "parked_prev_to" && !waiting {
				meta = append(meta, fmt.Sprintf("%s=%v", k, e.Meta[k]))
			}
		}
		out = append(out, fmt.Sprintf("%s -%s-> %s origin=%q tier=%q label=%q confidence=%.2f cross_repo=%v meta=%v",
			e.From, e.Kind, e.To, e.Origin, e.Tier, e.ConfidenceLabel, e.Confidence, e.CrossRepo, meta))
	}
	sort.Strings(out)
	return out
}

// A save whose prepared read no longer matches the file is applied by the
// fallback, which reparses the file on its own (indexFile). A changed
// __init__.py saved that way parks the references bound through it, and a
// caller saved that way keeps their stamps for a later change.
func TestPythonReexportChangeInTheFallbackSave(t *testing.T) {
	files := map[string]string{
		"pkg/__init__.py":     "from .sub import fetch\n",
		"pkg/sub/__init__.py": "from .impl import fetch\n",
		"pkg/sub/impl.py":     "def fetch(url):\n    return url\n",
		"pkg/sub/api.py":      "def get(url):\n    return url\n",
		"tests/test_use.py":   "from pkg import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
	}
	const sub, caller = "pkg/sub/__init__.py", "tests/test_use.py"
	type save struct{ rel, body string }
	cases := []struct {
		name     string
		fallback string // the file whose save goes through the fallback
		saves    []save
	}{
		{name: "the __init__ through the fallback", fallback: sub, saves: []save{{sub, "# fetch is gone\n"}}},
		{name: "the caller through the fallback", fallback: caller, saves: []save{
			{caller, "from pkg import fetch\n\n\ndef added():\n    return 1\n\n\ndef use():\n    return fetch(\"u\")\n"},
			{sub, "from .api import get as fetch\n"},
		}},
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			t.Run(tc.name+"/"+storeKind, func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				require.Equal(t, []string{"repo/pkg/sub/impl.py::fetch"}, pythonCallTargets(store, "repo/tests/test_use.py::use"))
				fs, err := source.NewFilesystemSource(dir)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, fs.Close()) })
				core, logs := observer.New(zap.InfoLevel)
				idx.logger = zap.New(core)
				for _, sv := range tc.saves {
					if sv.rel == tc.fallback {
						idx.SetContentSource(&movedOnSecondRead{ContentSource: fs, path: sv.rel})
					}
					writeFileMk(t, filepath.Join(dir, sv.rel), sv.body)
					_, err = idx.IncrementalReindexPaths(dir, []string{sv.rel})
					require.NoError(t, err)
					idx.SetContentSource(nil)
				}
				fallbacks := logs.FilterMessage("indexer: reconcile phase complete").
					FilterField(zap.String("phase", "chunk_fallback_parse_apply")).All()
				require.Len(t, fallbacks, 1, "the save went through the fallback")

				fresh, _ := indexPythonRepo(t, storeKind, dir)
				assert.Equal(t, pythonReferenceState(fresh), pythonReferenceState(store))
			})
		}
	}
}

// movedOnSecondRead serves path with a line appended on its second read, so
// the prepared read of a save no longer matches the file.
type movedOnSecondRead struct {
	source.ContentSource
	path  string
	reads atomic.Int32
}

func (s *movedOnSecondRead) Open(p string) (io.ReadCloser, source.FileMeta, error) {
	rc, meta, err := s.ContentSource.Open(p)
	if err != nil || p != s.path || s.reads.Add(1) != 2 {
		return rc, meta, err
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return nil, meta, err
	}
	data = append(data, "\n# moved on\n"...)
	meta.Size = int64(len(data))
	return io.NopCloser(bytes.NewReader(data)), meta, nil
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

// The save parks only this repository's references, also one bound to
// another repository's definition; another repository's references are left
// to that repository's own save.
func TestPythonReexportParkingKeepsOtherRepositories(t *testing.T) {
	idx := New(graph.New(), newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	assert.True(t, idx.ownReference(&graph.Edge{FilePath: "repo/tests/test_use.py"}))
	assert.False(t, idx.ownReference(&graph.Edge{FilePath: "other/tests/test_use.py"}))
	assert.False(t, idx.ownReference(&graph.Edge{FilePath: "repository/tests/test_use.py"}))
	assert.True(t, idx.ownReference(&graph.Edge{FilePath: "repo/tests/test_use.py", CrossRepo: true}),
		"bound to another repository's definition, still this repository's reference")
}

// A watcher save whose catch-up is parked, and carried into the next save's,
// still resolves a caller in an earlier chunk once the re-export is put
// back: the names it brings back ride with the carried evidence.
func TestPythonReexportWayBackSurvivesACarriedCatchup(t *testing.T) {
	const sub = "from .impl import load as fetch\n"
	for _, alias := range []bool{false, true} {
		t.Run(fmt.Sprintf("alias=%v", alias), func(t *testing.T) {
			top, caller := "from .sub import fetch\n", "from pkg import fetch\nimport pkg\n\n\ndef use():\n    return fetch(\"u\")\n\n\ndef qual():\n    return pkg.fetch(\"u\")\n"
			if alias {
				top, caller = "from .sub import fetch as get\n", "from pkg import get\nimport pkg\n\n\ndef use():\n    return get(\"u\")\n\n\ndef qual():\n    return pkg.get(\"u\")\n"
			}
			files := map[string]string{
				"pkg/__init__.py":     top,
				"pkg/sub/__init__.py": sub,
				"pkg/sub/impl.py":     "def load(url):\n    return url\n",
				"a/use.py":            caller, // sorts first: its chunk commits before the __init__'s
			}
			var touched []string
			for i := range incrementalBatchFiles {
				filler := fmt.Sprintf("b/f%02d.py", i)
				files[filler] = "def f():\n    return 1\n"
				touched = append(touched, filler)
			}
			registry := newTestRegistry()
			registry.Register(languages.NewPythonExtractor())
			f := newCatchupCarryFixtureFor(t, registry, files)

			f.park(t, "pkg/sub/__init__.py", "# fetch is gone\n")
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)

			writeFileMk(t, filepath.Join(f.root, "a/use.py"), "# touched\n"+caller)
			for _, filler := range touched {
				writeFileMk(t, filepath.Join(f.root, filler), "# touched\ndef f():\n    return 1\n")
			}
			f.park(t, "pkg/sub/__init__.py", sub, append([]string{"a/use.py"}, touched...)...)
			// A later save parks too, and carries the first one's evidence.
			f.park(t, "zz_other.py", "def other():\n    return 1\n")
			_, err = f.idx.resumeCatchup(nil)
			require.NoError(t, err)

			fresh, _ := indexPythonRepo(t, "sqlite", f.root)
			assert.Equal(t, pythonReferenceState(fresh), pythonReferenceState(f.store))
		})
	}
}

// The stamps of a waiting reference leave the reuse right after capture, so
// a save that drops its reuse leaves it nil, and only Python files have any.
func TestPythonReexportWaitsStayApartFromReuse(t *testing.T) {
	waiting := &graph.Edge{From: "repo/t.py::use", To: "external-call::dep::pkg", Kind: graph.EdgeCalls,
		Meta: map[string]any{graph.PyReexportViaMeta: "repo/pkg/__init__.py", graph.PyReexportStubMeta: "unresolved::extern::pkg::fetch"}}
	reuse := map[reuseKey]*reuseVal{}
	notePythonReexportWait(reuse, waiting)
	require.Len(t, reuse, 1)

	assert.Nil(t, takePythonReexportWaits("repo/t.go", maps.Clone(reuse)), "not a Python file")
	waits := takePythonReexportWaits("repo/t.py", reuse)
	assert.Len(t, waits, 1)
	assert.Empty(t, reuse, "the reuse keeps no wait")

	fresh := &graph.Edge{From: "repo/t.py::use", To: "unresolved::extern::pkg::fetch", Kind: graph.EdgeCalls}
	carryPythonReexportWaits([]*graph.Edge{fresh}, waits)
	assert.Equal(t, "repo/pkg/__init__.py", fresh.Meta[graph.PyReexportViaMeta])
	carryPythonReexportWaits([]*graph.Edge{fresh}, nil) // no waits: nothing to read
}

// Every step of these equals a fresh index of the same tree (#3460 and the
// review of #3418): a re-export through a package that isn't above the saved
// one, removed and put back; and a file with a waiting reference whose other
// import is deleted, so its links are decided anew.
func TestPythonReexportEachSaveMatchesFreshIndex(t *testing.T) {
	const gone = ""
	const sub = "from .impl import load as fetch\n"
	base := map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sub/__init__.py": sub,
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
	}
	cases := []struct {
		name  string
		files map[string]string
		steps []map[string]string
	}{
		{name: "re-exported by a package not above",
			files: map[string]string{
				"other/__init__.py": "from pkg.sub import fetch\n",
				"app/use.py":        "from other import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		{name: "re-exported by a package not above, aliased, then from it again",
			files: map[string]string{
				"other/__init__.py": "from pkg.sub import fetch as get\n",
				"more/__init__.py":  "from other import get\n",
				"app/use.py":        "from more import get\n\n\ndef use():\n    return get(\"u\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		// The graph keeps one edge for the references of a function that land
		// on one definition on one line, so the file is read again.
		{name: "a re-exported and a direct call on one line",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    return fetch(\"u\") + load(\"v\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		{name: "a re-exported and a direct call on one line, the __init__ deleted",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    return fetch(\"u\") + load(\"v\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": gone}, {"pkg/sub/__init__.py": sub}}},
		{name: "a direct and a re-exported call on one line",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    return load(\"v\") + fetch(\"u\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		{name: "two names of one definition on one line",
			files: map[string]string{
				"pkg/sub/__init__.py": sub + "from .impl import load as get\n",
				"app/use.py":          "from pkg.sub import fetch, get\n\n\ndef use():\n    return fetch(\"u\") + get(\"v\")\n",
			},
			steps: []map[string]string{
				{"pkg/sub/__init__.py": "# both are gone\n"},
				{"pkg/sub/__init__.py": sub + "from .impl import load as get\n"},
				{"pkg/sub/__init__.py": sub},
				{"pkg/sub/__init__.py": sub + "from .impl import load as get\n"},
			}},
		// The caller's import gives the name another local name, and calls it
		// in a function and at module level.
		{name: "aliased by the caller",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch as get\n\n\nclass fetch:\n    pass\n\n\ndef use():\n    return get(\"u\")\n\n\nx = get(\"m\")\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		// A method chain on the line of a re-exported call, and the same
		// methods on another line: only the line's links are decided anew.
		{name: "a method chain on the line of a re-exported call",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch\n\n\nclass Query:\n    def where(self, x):\n        return self\n\n\n" +
					"def select(x):\n    return Query()\n\n\n" +
					"def use():\n    q = select(1).where(2)\n    return fetch(select(\"u\").where(\"v\")), q\n",
			},
			steps: []map[string]string{{"pkg/sub/__init__.py": "# fetch is gone\n"}, {"pkg/sub/__init__.py": sub}}},
		{name: "a re-export cycle on one line",
			files: map[string]string{
				"pkg/sub/__init__.py": sub + "from other import get as again\n",
				"other/__init__.py":   "from pkg.sub import fetch as get\n",
				"app/use.py":          "from pkg.sub import again\nfrom other import get\n\n\ndef use():\n    return again(\"u\") + get(\"v\")\n",
			},
			steps: []map[string]string{
				{"pkg/sub/__init__.py": "from other import get as again\n"},
				{"pkg/sub/__init__.py": sub + "from other import get as again\n"},
			}},
		// References that never bound through the re-export, added while it
		// was missing: a new caller file, and a call added to a caller.
		{name: "a caller file added while it is missing",
			files: map[string]string{},
			steps: []map[string]string{
				{"pkg/sub/__init__.py": "# fetch is gone\n"},
				{"app/new.py": "from pkg.sub import fetch\n\n\ndef new():\n    return fetch(\"n\")\n"},
				{"pkg/sub/__init__.py": sub},
			}},
		{name: "a call added while it is missing",
			files: map[string]string{
				"app/use.py": "from pkg.sub import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
			},
			steps: []map[string]string{
				{"pkg/sub/__init__.py": "# fetch is gone\n"},
				{"app/use.py": "from pkg.sub import fetch\n\n\ndef use():\n    return fetch(\"u\")\n\n\ndef more():\n    return fetch(\"m\")\n"},
				{"pkg/sub/__init__.py": sub},
			}},
		// The importer of a deleted module is re-derived: its links are
		// decided anew, as in a fresh index, while its waiting reference
		// keeps its stamps for the put-back.
		{name: "a waiting file's other import deleted",
			files: map[string]string{
				"pkg/extra.py": "def more():\n    return 1\n",
				"app/use.py":   "from pkg.extra import more\nfrom pkg.sub import fetch\n\n\ndef use():\n    return fetch(\"u\") + more()\n",
			},
			steps: []map[string]string{
				{"pkg/sub/__init__.py": "# fetch is gone\n"},
				{"pkg/extra.py": gone},
				{"pkg/extra.py": "def more():\n    return 1\n"},
				{"pkg/sub/__init__.py": sub},
			}},
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", tc.name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					files := maps.Clone(base)
					maps.Copy(files, tc.files)
					for rel, body := range files {
						writeFileMk(t, filepath.Join(dir, rel), body)
					}
					store, idx := indexPythonRepo(t, storeKind, dir)
					for i, st := range tc.steps {
						rels := slices.Sorted(maps.Keys(st))
						for _, rel := range rels {
							if st[rel] == gone {
								require.NoError(t, os.Remove(filepath.Join(dir, rel)))
							} else {
								writeFileMk(t, filepath.Join(dir, rel), st[rel])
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
						fresh, _ := indexPythonRepo(t, storeKind, dir)
						assert.Equal(t, pythonReferenceState(fresh), pythonReferenceState(store), "after step %d", i+1)
					}
				})
			}
		}
	}
}

// A file read again for a re-export keeps its other links: only the names
// the save parked or woke are decided anew. Here the caller also has method
// calls bound through an instance and through self of a class with a base,
// and after the re-export goes and comes back, all its links are as before.
func TestPythonReexportReaderKeepsItsOtherLinks(t *testing.T) {
	const sub = "from .impl import load as fetch\n"
	files := map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sub/__init__.py": sub,
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"app/use.py": "from pkg.sub import fetch\n\n\nclass Base:\n    def select(self):\n        return self\n\n    def where(self):\n        return self\n\n\n" +
			"class Query(Base):\n    def run(self):\n        return self.select().where()\n\n\n" +
			"def use():\n    q = Query()\n    q.select().where()\n    return fetch(\"u\")\n",
	}
	ofCaller := func(store graph.Store) []string {
		return slices.DeleteFunc(pythonReferenceState(store), func(line string) bool {
			return !strings.HasPrefix(line, "repo/app/use.py")
		})
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				before := ofCaller(store)
				for _, body := range []string{"# fetch is gone\n", sub} {
					writeFileMk(t, filepath.Join(dir, "pkg/sub/__init__.py"), body)
					if batch {
						_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/sub/__init__.py"})
						require.NoError(t, err)
					} else {
						require.NoError(t, idx.IndexFile(filepath.Join(dir, "pkg/sub/__init__.py")))
					}
				}
				assert.Equal(t, before, ofCaller(store))
			})
		}
	}
}

// A reader decides anew only the links of the names a save parked or woke,
// and of the other names of their line that were bound to the same
// definition. Here the calls of a method chain on the line of the re-exported
// call, and on another line, were confirmed by the type check, and keep that
// after the re-export goes and comes back. So does a method of the re-exported
// name (`c.fetch()`, `self.fetch()`): no re-export binds a method call.
func TestPythonReexportReaderKeepsConfirmedLinksOnTheLine(t *testing.T) {
	const sub = "from .impl import load as fetch\n"
	files := map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sub/__init__.py": sub,
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"app/use.py": "from pkg.sub import fetch\n\n\nclass Query:\n    def where(self, x):\n        return self\n\n\n" +
			"def select(x):\n    return Query()\n\n\n" +
			"class Client:\n    def fetch(self):\n        return 1\n\n    def run(self):\n        return self.fetch()\n\n\n" +
			"def use():\n    c = Client()\n    c.fetch()\n    q = select(1).where(2)\n    return fetch(select(\"u\").where(\"v\")), q\n",
	}
	const reexported = "repo/pkg/sub/impl.py::load"
	confirmedOf := func(store graph.Store) []string {
		var out []string
		for _, e := range append(store.GetOutEdges("repo/app/use.py::use"), store.GetOutEdges("repo/app/use.py::Client.run")...) {
			if e.Kind == graph.EdgeCalls && e.To != reexported && e.Origin == "lsp_resolved" {
				out = append(out, fmt.Sprintf("%s@%d", e.To, e.Line))
			}
		}
		sort.Strings(out)
		return out
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				var calls []*graph.Edge
				for _, e := range append(store.GetOutEdges("repo/app/use.py::use"), store.GetOutEdges("repo/app/use.py::Client.run")...) {
					if e.Kind == graph.EdgeCalls && e.To != reexported && !graph.IsUnresolvedTarget(e.To) {
						semantic.ConfirmEdge(e, "pyright")
						calls = append(calls, e)
					}
				}
				if persister, ok := store.(graph.EdgeMetaBatchPersister); ok {
					persister.PersistEdgeAttributesBatch(calls)
				}
				before := confirmedOf(store)
				require.Len(t, before, 6, "select and where on both lines, and the two Client.fetch calls")
				for _, body := range []string{"# fetch is gone\n", sub} {
					writeFileMk(t, filepath.Join(dir, "pkg/sub/__init__.py"), body)
					if batch {
						_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/sub/__init__.py"})
						require.NoError(t, err)
					} else {
						require.NoError(t, idx.IndexFile(filepath.Join(dir, "pkg/sub/__init__.py")))
					}
					assert.Equal(t, before, confirmedOf(store), "after %q", body)
				}
			})
		}
	}
}

// A direct call that shares the re-exported call's line is decided anew on
// that line only: its calls on other lines keep their links and confirmations,
// whether the __init__.py is deleted or its re-export removed.
func TestPythonReexportReaderKeepsSharedNamesOnOtherLines(t *testing.T) {
	const sub = "from .impl import load as fetch\n"
	files := map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sub/__init__.py": sub,
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"app/use.py":          "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    a = load(\"z\")\n    return fetch(\"u\") + load(\"v\"), a\n",
	}
	confirmedAt := func(store graph.Store, line int) bool {
		for _, e := range store.GetOutEdges("repo/app/use.py::use") {
			if e.Kind == graph.EdgeCalls && e.Line == line && e.To == "repo/pkg/sub/impl.py::load" {
				return e.Origin == graph.OriginLSPResolved
			}
		}
		return false
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deleted=%v", storeKind, deleted), func(t *testing.T) {
				dir := t.TempDir()
				for rel, body := range files {
					writeFileMk(t, filepath.Join(dir, rel), body)
				}
				store, idx := indexPythonRepo(t, storeKind, dir)
				var calls []*graph.Edge
				for _, e := range store.GetOutEdges("repo/app/use.py::use") {
					if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
						semantic.ConfirmEdge(e, "pyright")
						calls = append(calls, e)
					}
				}
				if persister, ok := store.(graph.EdgeMetaBatchPersister); ok {
					persister.PersistEdgeAttributesBatch(calls)
				}
				require.True(t, confirmedAt(store, 6))
				init := filepath.Join(dir, "pkg/sub/__init__.py")
				for _, step := range []string{"gone", "back"} {
					switch {
					case step == "back":
						writeFileMk(t, init, sub)
					case deleted:
						require.NoError(t, os.Remove(init))
					default:
						writeFileMk(t, init, "# fetch is gone\n")
					}
					_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/sub/__init__.py"})
					require.NoError(t, err)
					assert.True(t, confirmedAt(store, 6), "load on line 6 after the re-export is %s", step)
				}
			})
		}
	}
}

// The calls of a shared name on other lines keep their confirmations through
// the next save of the caller too: at module level, the re-export removed, then
// the caller saved with its lines moved. The direct call on the shared line
// keeps the link the other lines give its name, so the next save finds them
// all alike.
func TestPythonReexportReaderKeepsSharedNamesOverACallerSave(t *testing.T) {
	const head = "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n"
	const body = "y = load(\"o\")\nx = fetch(\"m\") + load(\"n\")\nz = load(\"p\")\n"
	files := map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sub/__init__.py": "from .impl import load as fetch\n",
		"pkg/sub/impl.py":     "def load(url):\n    return url\n",
		"app/use.py":          head + body,
	}
	confirmedAt := func(store graph.Store, line int) bool {
		for _, e := range store.GetOutEdges("repo/app/use.py") {
			if e.Kind == graph.EdgeCalls && e.Line == line && e.To == "repo/pkg/sub/impl.py::load" {
				return e.Origin == graph.OriginLSPResolved
			}
		}
		return false
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, b := range files {
				writeFileMk(t, filepath.Join(dir, rel), b)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			var calls []*graph.Edge
			for _, e := range store.GetOutEdges("repo/app/use.py") {
				if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
					semantic.ConfirmEdge(e, "pyright")
					calls = append(calls, e)
				}
			}
			if persister, ok := store.(graph.EdgeMetaBatchPersister); ok {
				persister.PersistEdgeAttributesBatch(calls)
			}
			require.True(t, confirmedAt(store, 4))
			require.True(t, confirmedAt(store, 6))
			writeFileMk(t, filepath.Join(dir, "pkg/sub/__init__.py"), "# fetch is gone\n")
			_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/sub/__init__.py"})
			require.NoError(t, err)
			assert.True(t, confirmedAt(store, 4), "y after the re-export is removed")
			assert.True(t, confirmedAt(store, 6), "z after the re-export is removed")
			writeFileMk(t, filepath.Join(dir, "app/use.py"), head+"def first():\n    return 2\n\n\n"+body)
			_, err = idx.IncrementalReindexPaths(dir, []string{"app/use.py"})
			require.NoError(t, err)
			assert.True(t, confirmedAt(store, 8), "y after the caller is saved")
			assert.True(t, confirmedAt(store, 10), "z after the caller is saved")
		})
	}
}

// An __init__.py read in the pass's last round, as the importer of an added
// file, can park too; the files it parks are still read in that pass.
func TestPythonReexportReadersOfTheLastRound(t *testing.T) {
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range map[string]string{
				"pkg/__init__.py":     "",
				"pkg/sub/__init__.py": "from .impl import load as fetch\nfrom pkg.later import thing\n",
				"pkg/sub/impl.py":     "def load(url):\n    return url\n",
				"app/use.py":          "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    return fetch(\"u\") + load(\"v\")\n",
			} {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			writeFileMk(t, filepath.Join(dir, "pkg/later.py"), "thing = 1\n")
			writeFileMk(t, filepath.Join(dir, "pkg/sub/__init__.py"), "from pkg.later import thing\n")
			_, err := idx.IncrementalReindexPaths(dir, []string{"pkg/later.py"})
			require.NoError(t, err)
			_, err = idx.IncrementalReindexPaths(dir, []string{"pkg/sub/__init__.py"})
			require.NoError(t, err)
			fresh, _ := indexPythonRepo(t, storeKind, dir)
			assert.Equal(t, pythonReferenceState(fresh), pythonReferenceState(store))
		})
	}
}

// When a point attempt is overtaken, the body it read proves the saved file's
// ticket. A reader of the changed re-export, read alone in a later chunk, is
// not the saved file, and its read must not stand in for the body.
func TestPythonReexportReaderIsNotTheBodyRead(t *testing.T) {
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range map[string]string{
				"pkg/__init__.py":     "",
				"pkg/sub/__init__.py": "from .impl import load as fetch\n",
				"pkg/sub/impl.py":     "def load(url):\n    return url\n",
				"app/use.py":          "from pkg.sub import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
			} {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			_, idx := indexPythonRepo(t, storeKind, dir)
			init := filepath.Join(dir, "pkg/sub/__init__.py")
			writeFileMk(t, init, "# fetch is gone\n")
			mb := &reparsePendingEnrichmentBatch{overtaken: func() bool { return false }, bodyPath: filepath.Clean(init)}
			idx.reindexIncrementalFilesBatched([]string{init}, nil, mb, false)
			require.NotNil(t, mb.bodyRead.info)
			assert.Equal(t, "__init__.py", mb.bodyRead.info.Name())
		})
	}
}

// The same holds when the reader's prepared read no longer matches the file
// and it is reparsed on its own (indexFile).
func TestPythonReexportReaderInTheFallbackIsNotTheBodyRead(t *testing.T) {
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range map[string]string{
				"pkg/__init__.py":     "",
				"pkg/sub/__init__.py": "from .impl import load as fetch\n",
				"pkg/sub/impl.py":     "def load(url):\n    return url\n",
				"app/use.py":          "from pkg.sub import fetch\n\n\ndef use():\n    return fetch(\"u\")\n",
			} {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			_, idx := indexPythonRepo(t, storeKind, dir)
			fs, err := source.NewFilesystemSource(dir)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, fs.Close()) })
			core, logs := observer.New(zap.InfoLevel)
			idx.logger = zap.New(core)
			idx.SetContentSource(&movedOnSecondRead{ContentSource: fs, path: "app/use.py"})
			init := filepath.Join(dir, "pkg/sub/__init__.py")
			const removed = "# fetch is gone\n"
			writeFileMk(t, init, removed)
			mb := &reparsePendingEnrichmentBatch{overtaken: func() bool { return false }, bodyPath: filepath.Clean(init)}
			idx.reindexIncrementalFilesBatched([]string{init}, nil, mb, false)
			idx.SetContentSource(nil)
			fallback := logs.FilterMessage("indexer: reconcile phase complete").FilterField(zap.String("phase", "chunk_fallback_parse_apply")).All()
			require.Len(t, fallback, 1, "the reader went through the fallback")
			assert.Equal(t, int64(len(removed)), mb.bodyRead.size, "the body read is the saved __init__.py's")
		})
	}
}

// An explicit eviction reads no file again, so it parks nothing: a direct call
// on the line of a re-exported one keeps its edge.
func TestPythonReexportEvictFileKeepsEveryReference(t *testing.T) {
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range map[string]string{
				"pkg/__init__.py":     "",
				"pkg/sub/__init__.py": "from .impl import load as fetch\n",
				"pkg/sub/impl.py":     "def load(url):\n    return url\n",
				"app/use.py":          "from pkg.sub import fetch\nfrom pkg.sub.impl import load\n\n\ndef use():\n    return fetch(\"u\") + load(\"v\")\n",
			} {
				writeFileMk(t, filepath.Join(dir, rel), body)
			}
			store, idx := indexPythonRepo(t, storeKind, dir)
			init := filepath.Join(dir, "pkg/sub/__init__.py")
			require.NoError(t, os.Remove(init))
			idx.EvictFile(init)
			assert.Contains(t, pythonCallTargets(store, "repo/app/use.py::use"), "repo/pkg/sub/impl.py::load")
			assert.Empty(t, idx.pythonReexportReaders)
		})
	}
}
