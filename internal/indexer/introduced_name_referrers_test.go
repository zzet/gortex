//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// A method a save adds may take over the calls on an object other files bound
// to a same-named method elsewhere (#2948). The lookup finds exactly those:
// calls to a method of that name, outside the saved files, in this repository,
// bound and not confirmed by a language server.
func TestIntroducedNameReferrersFindsOtherFilesBoundToTheName(t *testing.T) {
	g := graph.New()
	method := func(id, file, name string) *graph.Node {
		receiver := strings.TrimSuffix(id[strings.Index(id, "::")+2:], "."+name)
		return &graph.Node{ID: id, Kind: graph.KindMethod, Name: name, FilePath: file, RepoPrefix: graph.RepoPrefixOfID(id), Meta: map[string]any{"receiver": receiver}}
	}
	g.AddNode(method("repo/svc/alpha.py::State.helper", "repo/svc/alpha.py", "helper"))
	g.AddNode(method("repo/svc/aaa.py::Other.helper", "repo/svc/aaa.py", "helper")) // the added one
	g.AddNode(&graph.Node{ID: "repo/svc/beta.py::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "repo/svc/beta.py", RepoPrefix: "repo"})
	g.AddNode(method("other/svc/alpha.py::State.helper", "other/svc/alpha.py", "helper"))
	for _, caller := range []string{"repo/svc/gamma.py::f", "repo/svc/delta.py::g", "repo/svc/lsp.py::h", "repo/svc/aaa.py::k", "repo/svc/fn.py::m", "other/svc/x.py::n"} {
		g.AddNode(&graph.Node{ID: caller, Kind: graph.KindFunction, Name: "c", FilePath: caller[:len(caller)-3], RepoPrefix: graph.RepoPrefixOfID(caller)})
	}
	call := func(from, to string) *graph.Edge {
		// The parser records `x.helper()` as `*.helper` before it is bound.
		e := &graph.Edge{From: from, To: graph.UnresolvedMarker + "*.helper", Kind: graph.EdgeCalls, FilePath: from[:len(from)-3], Line: 1}
		graph.RecordObjectCallForm([]*graph.Edge{e})
		e.To = to
		return e
	}
	g.AddEdge(call("repo/svc/gamma.py::f", "repo/svc/alpha.py::State.helper"))
	g.AddEdge(call("repo/svc/delta.py::g", "repo/svc/alpha.py::State.helper"))
	confirmed := call("repo/svc/lsp.py::h", "repo/svc/alpha.py::State.helper")
	confirmed.Origin = graph.OriginLSPResolved
	g.AddEdge(confirmed)
	g.AddEdge(call("repo/svc/aaa.py::k", "repo/svc/alpha.py::State.helper"))   // the saved file re-resolves itself
	g.AddEdge(call("repo/svc/fn.py::m", "repo/svc/beta.py::helper"))           // another kind
	g.AddEdge(call("other/svc/x.py::n", "other/svc/alpha.py::State.helper"))   // another repository
	g.AddEdge(call("repo/svc/delta.py::g", graph.UnresolvedMarker+"*.helper")) // still open

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	added := []declarationKey{{kind: graph.KindMethod, receiver: "Other", name: "helper"}}
	got := idx.introducedNameReferrers(added, map[string]struct{}{"repo/svc/aaa.py": {}})
	require.Len(t, got, 1)
	assert.Equal(t, "helper", got[0].name)
	assert.Equal(t, []string{"repo/svc/delta.py", "repo/svc/gamma.py"}, got[0].files)
	require.Len(t, got[0].edges, 2)
	for _, e := range got[0].edges {
		assert.Equal(t, "repo/svc/alpha.py::State.helper", e.To)
	}

	assert.Empty(t, idx.introducedNameReferrers(nil, nil), "a save that adds nothing reads nothing")
	moved := []declarationKey{{kind: graph.KindMethod, receiver: "State", name: "helper"}}
	assert.Empty(t, idx.introducedNameReferrers(moved, map[string]struct{}{"repo/svc/aaa.py": {}}),
		"a method added with the target's receiver is that method moved: its calls follow it")
}

// The step's own cap keeps or leaves whole names: a name whose referrers don't
// all fit is left alone, and files the affected-by set already holds cost
// nothing.
func TestBoundIntroducedNamesKeepsWholeNames(t *testing.T) {
	groups := []introducedName{
		{name: "get", files: []string{"a", "b", "c"}},
		{name: "size", files: []string{"a", "d"}},
		{name: "util", files: []string{"e"}},
	}
	// get needs b and c, more than the one free place, so none of its
	// callers move; size needs only d (a is already in the affected set).
	kept, cut := boundIntroducedNames(groups, map[string]struct{}{"a": {}}, 1)
	var names []string
	for _, g := range kept {
		names = append(names, g.name)
	}
	assert.Equal(t, []string{"size"}, names)
	assert.Equal(t, []string{"get", "util"}, cut)

	kept, cut = boundIntroducedNames(groups, nil, 0)
	assert.Len(t, kept, 3)
	assert.Empty(t, cut)
}

// A save that adds a method other files' calls could bind to must leave those
// files as a fresh index of the same tree does, once the catch-up has run; and
// again after the method is removed (#2948).
func TestIndexFile_IntroducedNameRebindsOtherFiles(t *testing.T) {
	pyBase := map[string]string{
		"svc/__init__.py": "",
		"svc/alpha.py":    "class State:\n    def helper(self):\n        return 1\n",
		"svc/gamma.py": "from .alpha import State\n\n\n" +
			"def f(s: State):\n    return s.helper()\n\n\ndef g(s):\n    return s.helper()\n",
		"svc/aaa.py": "x = 1\n",
	}
	goBase := map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.22\n",
		"svc/alpha.go": "package svc\n\ntype State struct{}\n\nfunc (State) Helper() int { return 1 }\n",
		"svc/gamma.go": "package svc\n\nfunc F(s State) int { return s.Helper() }\n\nfunc G(x interface{ Helper() int }) int { return x.Helper() }\n",
		"svc/aaa.go":   "package svc\n\nvar X = 1\n",
	}
	tsBase := map[string]string{
		"svc/alpha.ts": "export class State {\n  helper() { return 1 }\n}\n",
		"svc/gamma.ts": "import { State } from './alpha'\n\nexport function f(s: State) { return s.helper() }\n\nexport function g(s: any) { return s.helper() }\n",
		"svc/aaa.ts":   "export const x = 1\n",
	}
	cases := []struct {
		name, saved, caller, added string
		base                       map[string]string
		callers                    []string
		register                   func(*parser.Registry)
	}{
		{"python method", "svc/aaa.py", "svc/gamma.py", "class Other:\n    def helper(self):\n        return 2\n",
			pyBase, []string{"svc/gamma.py::f", "svc/gamma.py::g"}, registerPython},
		{"go interface call", "svc/aaa.go", "svc/gamma.go", "package svc\n\nvar X = 1\n\ntype Other struct{}\n\nfunc (Other) Helper() int { return 2 }\n",
			goBase, []string{"svc/gamma.go::F", "svc/gamma.go::G"}, registerGo},
		{"typescript method", "svc/aaa.ts", "svc/gamma.ts", "export class Other {\n  helper() { return 2 }\n}\n",
			tsBase, []string{"svc/gamma.ts::f", "svc/gamma.ts::g"}, registerTypeScript},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := maps.Clone(tc.base)
			for rel, src := range files {
				path := filepath.Join(dir, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				writeFile(t, path, src)
			}
			idx, g := introducedNameIndex(t, dir, tc.register)
			save := func(rel, src string) {
				t.Helper()
				writeFile(t, filepath.Join(dir, rel), src)
				require.NoError(t, idx.IndexFile(filepath.Join(dir, rel)))
				_, fresh := introducedNameIndex(t, dir, tc.register)
				require.Equal(t, introducedNameCalls(fresh, tc.callers), introducedNameCalls(g, tc.callers), "after saving %s", rel)
			}
			save(tc.saved, tc.added)
			save(tc.caller, files[tc.caller])
			save(tc.saved, files[tc.saved])
		})
	}
}

// A link a language server confirmed stays as it is when a same-named
// declaration appears elsewhere: it isn't doubtful, and once parked it could
// come back only as a guess (#3029).
func TestIndexFile_IntroducedNameKeepsConfirmedLinks(t *testing.T) {
	dir := t.TempDir()
	for rel, src := range map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.22\n",
		"svc/alpha.go": "package svc\n\ntype State struct{}\n\nfunc (State) Helper() int { return 1 }\n",
		"svc/gamma.go": "package svc\n\nfunc G(x interface{ Helper() int }) int { return x.Helper() }\n",
		"svc/aaa.go":   "package svc\n\nvar X = 1\n",
	} {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}
	idx, g := introducedNameIndex(t, dir, registerGo)
	var call *graph.Edge
	for _, e := range g.GetOutEdges("svc/gamma.go::G") {
		if e.Kind == graph.EdgeCalls && e.To == "svc/alpha.go::State.Helper" {
			call = e
		}
	}
	require.NotNil(t, call, "the call binds to the only Helper")
	call.Origin = graph.OriginLSPResolved

	writeFile(t, filepath.Join(dir, "svc/aaa.go"), "package svc\n\nvar X = 1\n\ntype Other struct{}\n\nfunc (Other) Helper() int { return 2 }\n")
	require.NoError(t, idx.IndexFile(filepath.Join(dir, "svc/aaa.go")))
	var kept bool
	for _, e := range g.GetOutEdges("svc/gamma.go::G") {
		if e.Kind == graph.EdgeCalls && e.To == "svc/alpha.go::State.Helper" && e.Origin == graph.OriginLSPResolved {
			kept = true
		}
	}
	assert.True(t, kept, "the confirmed link keeps its target and origin")
}

func registerPython(reg *parser.Registry) { reg.Register(languages.NewPythonExtractor()) }

func registerGo(reg *parser.Registry) { reg.Register(languages.NewGoExtractor()) }

func registerTypeScript(reg *parser.Registry) { reg.Register(languages.NewTypeScriptExtractor()) }

func introducedNameIndex(t *testing.T, dir string, register func(*parser.Registry)) (*Indexer, *graph.Graph) {
	t.Helper()
	g := graph.New()
	reg := parser.NewRegistry()
	register(reg)
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return idx, g
}

func introducedNameCalls(g *graph.Graph, callers []string) []string {
	var out []string
	for _, from := range callers {
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeCalls {
				out = append(out, fmt.Sprintf("%s -> %s", from, e.To))
			}
		}
	}
	sort.Strings(out)
	return out
}

// The watcher's catch-up decides, after the affected set, the references a
// saved declaration may take over, as a fresh index decides them (#2948).
func TestIncrementalReindex_IntroducedNameCatchup(t *testing.T) {
	r := newLinkRepo(t, introducedNameGoRepo())
	idx := r.mi.GetIndexer("repo")
	var stages []string
	idx.incrementalCatchupHook = func(kind string, _ []string) { stages = append(stages, kind) }
	r.files["svc/aaa.go"] = introducedNameGoOther
	r.write("svc/aaa.go")
	_, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "svc/aaa.go")})
	idx.incrementalCatchupHook = nil
	require.NoError(t, err)
	require.Contains(t, stages, "introduced_names")
	assert.Less(t, slices.Index(stages, "resolve"), slices.Index(stages, "introduced_names"))
	assert.Equal(t, introducedNameStoreCalls(newLinkRepo(t, r.files).store), introducedNameStoreCalls(r.store))
}

// A catch-up whose resolver write is refused never reaches the step, and the
// reference keeps the target it had: no worse than before the save.
func TestIncrementalReindex_RefusedCatchupKeepsOldTarget(t *testing.T) {
	r := newLinkRepo(t, introducedNameGoRepo())
	idx := r.mi.GetIndexer("repo")
	before := introducedNameStoreCalls(r.store)
	require.Equal(t, []string{"repo/svc/gamma.go::G -> repo/svc/alpha.go::State.Helper"}, before)
	idx.incrementalResolveFilesHook = func([]string) *resolver.ResolveStats {
		return &resolver.ResolveStats{WriteRefused: true}
	}
	r.files["svc/aaa.go"] = introducedNameGoOther
	r.write("svc/aaa.go")
	failed, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "svc/aaa.go")})
	idx.incrementalResolveFilesHook = nil
	require.NoError(t, err)
	require.True(t, failed.ResolutionWriteRefused)
	assert.Equal(t, before, introducedNameStoreCalls(r.store))
}

const introducedNameGoOther = "package svc\n\nvar X = 1\n\ntype Other struct{}\n\nfunc (Other) Helper() int { return 2 }\n"

func introducedNameGoRepo() map[string]string {
	return map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.22\n",
		"svc/alpha.go": "package svc\n\ntype State struct{}\n\nfunc (State) Helper() int { return 1 }\n",
		"svc/gamma.go": "package svc\n\nfunc G(x interface{ Helper() int }) int { return x.Helper() }\n",
		"svc/aaa.go":   "package svc\n\nvar X = 1\n",
	}
}

func introducedNameStoreCalls(store graph.Store) []string {
	const caller = "repo/svc/gamma.go::G"
	var out []string
	for _, e := range store.GetOutEdgesByNodeIDs([]string{caller})[caller] {
		if e.Kind == graph.EdgeCalls {
			out = append(out, caller+" -> "+e.To)
		}
	}
	sort.Strings(out)
	return out
}
