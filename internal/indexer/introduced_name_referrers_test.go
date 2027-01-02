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

// TestAddedDeclarationsReturnsWhatTheSaveAdded pins what addFile hands this
// step: a method added once comes back once, a declaration that stays is not
// returned, and one that only changes language comes back as added.
func TestAddedDeclarationsReturnsWhatTheSaveAdded(t *testing.T) {
	noModules := func() map[string]string { return nil }
	kept := introducedNameMethod("repo/a.py::State.keep", "repo/a.py", "keep", "python")
	helper := introducedNameMethod("repo/a.py::State.helper", "repo/a.py", "helper", "python")

	added := newAddedDeclarations(graph.New(), "repo", noModules)
	got := added.addFile("repo/a.py", []*graph.Node{kept}, []*graph.Node{kept, helper}, nil)
	assert.Equal(t, []declarationKey{{kind: graph.KindMethod, receiver: "State", name: "helper", language: "python"}}, got)

	asC := &graph.Node{ID: "repo/h.h::run", Kind: graph.KindFunction, Name: "run", FilePath: "repo/h.h", Language: "c"}
	asCpp := &graph.Node{ID: "repo/h.h::run", Kind: graph.KindFunction, Name: "run", FilePath: "repo/h.h", Language: "cpp"}
	added = newAddedDeclarations(graph.New(), "repo", noModules)
	got = added.addFile("repo/h.h", []*graph.Node{asC}, []*graph.Node{asCpp}, nil)
	assert.Equal(t, []declarationKey{{kind: graph.KindFunction, name: "run", language: "cpp"}}, got)
}

// introducedNameMethod is a method node of the unit tests: its receiver is read
// from the ID.
func introducedNameMethod(id, file, name, language string) *graph.Node {
	receiver := strings.TrimSuffix(id[strings.Index(id, "::")+2:], "."+name)
	return &graph.Node{ID: id, Kind: graph.KindMethod, Name: name, FilePath: file, Language: language, RepoPrefix: graph.RepoPrefixOfID(id), Meta: map[string]any{"receiver": receiver}}
}

// introducedNameCallEdge is `x.name()` in from's file, bound to to. The parser
// records such a call as `*.name` before it is bound.
func introducedNameCallEdge(g *graph.Graph, from, name, to string) *graph.Edge {
	file := from[:strings.Index(from, "::")]
	if g.GetNode(from) == nil {
		g.AddNode(&graph.Node{ID: from, Kind: graph.KindFunction, Name: "c", FilePath: file, RepoPrefix: graph.RepoPrefixOfID(from)})
	}
	e := &graph.Edge{From: from, To: graph.UnresolvedMarker + "*." + name, Kind: graph.EdgeCalls, FilePath: file, Line: 1}
	graph.RecordObjectCallForm([]*graph.Edge{e})
	e.To = to
	return e
}

// A method a save adds may take over the calls on an object other files bound
// to a same-named method elsewhere (#2948). The lookup finds exactly those:
// calls to a method of that name and language, outside the saved files, from
// this repository's files, bound and not confirmed by a language server, and
// not typed as the class they are bound to.
func TestIntroducedNameReferrersFindsOtherFilesBoundToTheName(t *testing.T) {
	g := graph.New()
	const state = "repo/svc/alpha.py::State.helper"
	g.AddNode(introducedNameMethod(state, "repo/svc/alpha.py", "helper", "python"))
	g.AddNode(introducedNameMethod("repo/svc/aaa.py::Other.helper", "repo/svc/aaa.py", "helper", "python")) // the added one
	g.AddNode(introducedNameMethod("repo/svc/alpha.go::State.helper", "repo/svc/alpha.go", "helper", "go"))
	g.AddNode(&graph.Node{ID: "repo/svc/beta.py::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "repo/svc/beta.py", Language: "python", RepoPrefix: "repo"})
	g.AddNode(introducedNameMethod("other/svc/alpha.py::State.helper", "other/svc/alpha.py", "helper", "python"))
	call := func(from, to string) *graph.Edge { return introducedNameCallEdge(g, from, "helper", to) }
	g.AddEdge(call("repo/svc/gamma.py::f", state))
	g.AddEdge(call("repo/svc/delta.py::g", state))
	confirmed := call("repo/svc/lsp.py::h", state)
	confirmed.Origin = graph.OriginLSPResolved
	g.AddEdge(confirmed)
	g.AddEdge(call("repo/svc/aaa.py::k", state)) // the saved file re-resolves itself
	typed := call("repo/svc/typed.py::p", state)
	typed.Meta["receiver_type"] = "State" // Other.helper can't take it
	g.AddEdge(typed)
	crossRepo := call("other/svc/x.py::q", state) // another repository's call, and its cross-repo pass
	crossRepo.CrossRepo = true
	g.AddEdge(crossRepo)
	g.AddEdge(call("other/svc/y.py::r", state))                                                               // another repository's file
	g.AddEdge(call("repo/svc/go.go::s", "repo/svc/alpha.go::State.helper"))                                   // another language
	g.AddEdge(call("repo/svc/fn.py::m", "repo/svc/beta.py::helper"))                                          // another kind
	g.AddEdge(call("other/svc/x.py::n", "other/svc/alpha.py::State.helper"))                                  // another repository's method
	g.AddEdge(introducedNameCallEdge(g, "repo/svc/delta.py::g", "helper", graph.UnresolvedMarker+"*.helper")) // still open

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	added := []declarationKey{{kind: graph.KindMethod, receiver: "Other", name: "helper", language: "python"}}
	batch := map[string]struct{}{"repo/svc/aaa.py": {}}
	got, cut := idx.introducedNameReferrers(added, batch, nil, 0)
	assert.Empty(t, cut)
	require.Len(t, got, 1)
	assert.Equal(t, "helper", got[0].name)
	assert.Equal(t, []string{"repo/svc/delta.py", "repo/svc/gamma.py"}, got[0].files)
	require.Len(t, got[0].edges, 2)
	for _, e := range got[0].edges {
		assert.Equal(t, state, e.To)
	}

	got, cut = idx.introducedNameReferrers(nil, nil, nil, 0)
	assert.Empty(t, got, "a save that adds nothing reads nothing")
	assert.Empty(t, cut)
	moved := []declarationKey{{kind: graph.KindMethod, receiver: "State", name: "helper", language: "python"}}
	got, _ = idx.introducedNameReferrers(moved, batch, nil, 0)
	assert.Empty(t, got, "a method added with the target's receiver may be that method moved: its calls follow it")
}

// The step's own cap keeps or leaves whole names: a name whose referrers don't
// all fit is left alone, files the affected-by set already holds cost nothing,
// and the lookup stops reading a name once its files pass the cap.
func TestIntroducedNameReferrersCapKeepsWholeNames(t *testing.T) {
	g := graph.New()
	callers := map[string][]string{"get": {"a", "b", "c"}, "size": {"a", "d"}, "util": {"e"}}
	var added []declarationKey
	for name, files := range callers {
		target := "repo/svc/alpha.py::State." + name
		g.AddNode(introducedNameMethod(target, "repo/svc/alpha.py", name, "python"))
		for _, f := range files {
			g.AddEdge(introducedNameCallEdge(g, "repo/"+f+".py::f", name, target))
		}
		added = append(added, declarationKey{kind: graph.KindMethod, receiver: "Other", name: name, language: "python"})
	}
	// get needs b and c, more than the one free place, so none of its
	// callers move; size needs only d (a is already in the affected set).
	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	names := func(groups []introducedName) (out []string) {
		for _, g := range groups {
			out = append(out, g.name)
		}
		return out
	}
	kept, cut := idx.introducedNameReferrers(added, nil, map[string]struct{}{"repo/a.py": {}}, 1)
	assert.Equal(t, []string{"size"}, names(kept))
	assert.Equal(t, []string{"get", "util"}, names(cut))
	for _, group := range cut {
		assert.Empty(t, group.edges, "a name left alone is never parked")
	}

	kept, cut = idx.introducedNameReferrers(added, nil, nil, 0)
	assert.Len(t, kept, 3)
	assert.Empty(t, cut)
}

// Under the row budget the file cap takes the names in name order, as without
// the budget: the order by declaration count decides only what is read.
// alpha has three declarations and zeta one; with room for two files, alpha's
// two callers fit first and zeta's two then don't.
func TestIntroducedNameReferrersCapTakesNamesInNameOrder(t *testing.T) {
	g := graph.New()
	var added []declarationKey
	for name, decls := range map[string][]string{"alpha": {"A", "B", "C"}, "zeta": {"Z"}} {
		for i, recv := range decls {
			target := "repo/svc/" + strings.ToLower(recv) + ".py::" + recv + "." + name
			g.AddNode(introducedNameMethod(target, "repo/svc/"+strings.ToLower(recv)+".py", name, "python"))
			callers := map[string][]string{"alpha": {"p", "q", "p"}, "zeta": {"r", "s"}}[name]
			if name == "zeta" {
				for _, f := range callers {
					g.AddEdge(introducedNameCallEdge(g, "repo/"+f+".py::f", name, target))
				}
			} else {
				g.AddEdge(introducedNameCallEdge(g, "repo/"+callers[i]+".py::f", name, target))
			}
		}
		added = append(added, declarationKey{kind: graph.KindMethod, receiver: "Other", name: name, language: "python"})
	}
	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	kept, cut := idx.introducedNameReferrers(added, nil, nil, 2)
	require.Len(t, kept, 1)
	assert.Equal(t, "alpha", kept[0].name)
	assert.Equal(t, []string{"repo/p.py", "repo/q.py"}, kept[0].files)
	require.Len(t, cut, 1)
	assert.Equal(t, "zeta", cut[0].name)
	assert.False(t, cut[0].unread, "zeta was read; the files cap left it alone")
}

// Once the file cap is full, a name the cap can't take stops being read at its
// first chunk, so the rows stay under the budget and a later name that adds no
// files is still kept: a has the cap's ten files, b's 192 declarations call
// from another file, and c's one call is from a file a already holds.
func TestIntroducedNameReferrersCapStopsReadingUnderTheBudget(t *testing.T) {
	g := graph.New()
	add := func(name string, i int) string {
		target := fmt.Sprintf("repo/svc/d%d.py::R%d.%s", i%7, i, name)
		g.AddNode(introducedNameMethod(target, fmt.Sprintf("repo/svc/d%d.py", i%7), name, "python"))
		return target
	}
	a := add("a", 0)
	for f := 1; f <= 10; f++ {
		g.AddEdge(introducedNameCallEdge(g, fmt.Sprintf("repo/f%d.py::a%d", f, f), "a", a))
	}
	for i := 0; i < 3*introducedNameReadChunk; i++ {
		g.AddEdge(introducedNameCallEdge(g, fmt.Sprintf("repo/f11.py::b%d", i), "b", add("b", i)))
	}
	for i := 0; i < 3*introducedNameReadChunk; i++ {
		c := add("c", i)
		if i == 0 {
			g.AddEdge(introducedNameCallEdge(g, "repo/f1.py::c0", "c", c))
		}
	}
	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	var added []declarationKey
	for _, name := range []string{"a", "b", "c"} {
		added = append(added, declarationKey{kind: graph.KindMethod, receiver: "Other", name: name, language: "python"})
	}
	kept, cut := idx.introducedNameReferrers(added, nil, nil, 10)
	require.Len(t, kept, 2)
	assert.Equal(t, "a", kept[0].name)
	assert.Equal(t, "c", kept[1].name)
	require.Len(t, cut, 1)
	assert.Equal(t, "b", cut[0].name)
	assert.False(t, cut[0].unread)
	assert.Equal(t, []string{"repo/f11.py"}, cut[0].files)
}

// The calls the filters drop add no files, so the lookup also counts the rows
// it reads against a budget set from the cap: a name with declarations left
// unread past it is left alone whole, and so is every name after it.
func TestIntroducedNameReferrersRowBudgetCountsDroppedCalls(t *testing.T) {
	// common has the given number of declarations, each with one call typed as
	// its own class, so nothing of it is decided again. busy has one
	// declaration and busyCalls typed calls, plus one untyped call from each
	// of busyFiles. rare has one declaration and one untyped call, from a.py.
	build := func(common, busyCalls int, busyFiles ...string) (*Indexer, []declarationKey) {
		g := graph.New()
		for i := range common {
			target := fmt.Sprintf("repo/svc/alpha.py::S%d.common", i)
			g.AddNode(introducedNameMethod(target, "repo/svc/alpha.py", "common", "python"))
			typed := introducedNameCallEdge(g, fmt.Sprintf("repo/t%d.py::f", i), "common", target)
			typed.Meta["receiver_type"] = fmt.Sprintf("S%d", i)
			g.AddEdge(typed)
		}
		added := []declarationKey{
			{kind: graph.KindMethod, receiver: "Other", name: "common", language: "python"},
			{kind: graph.KindMethod, receiver: "Other", name: "rare", language: "python"},
		}
		if busyCalls > 0 || len(busyFiles) > 0 {
			g.AddNode(introducedNameMethod("repo/svc/alpha.py::Busy.busy", "repo/svc/alpha.py", "busy", "python"))
			for i := range busyCalls {
				typed := introducedNameCallEdge(g, fmt.Sprintf("repo/b%d.py::f", i), "busy", "repo/svc/alpha.py::Busy.busy")
				typed.Meta["receiver_type"] = "Busy"
				g.AddEdge(typed)
			}
			for _, f := range busyFiles {
				g.AddEdge(introducedNameCallEdge(g, "repo/"+f+"::f", "busy", "repo/svc/alpha.py::Busy.busy"))
			}
			added = append(added, declarationKey{kind: graph.KindMethod, receiver: "Other", name: "busy", language: "python"})
		}
		g.AddNode(introducedNameMethod("repo/svc/alpha.py::State.rare", "repo/svc/alpha.py", "rare", "python"))
		g.AddEdge(introducedNameCallEdge(g, "repo/a.py::f", "rare", "repo/svc/alpha.py::State.rare"))
		idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repo")
		return idx, added
	}
	names := func(groups []introducedName) (out []string) {
		for _, g := range groups {
			assert.Empty(t, g.edges, "a name left alone is never parked")
			out = append(out, g.name)
		}
		return out
	}
	keptNames := func(groups []introducedName) (out []string) {
		for _, g := range groups {
			out = append(out, g.name)
		}
		return out
	}
	taken := map[string]struct{}{"repo/a.py": {}} // rare adds no file to the cap
	budget := introducedNameRowBudget(1)
	require.Less(t, budget, introducedNameReadChunk)

	// rare has fewer declarations than common, so it is read first and
	// decided, although it sorts after common; common's first chunk then
	// passes the budget with a chunk left, and common is left alone.
	idx, added := build(introducedNameReadChunk+1, 0)
	kept, cut := idx.introducedNameReferrers(added, nil, taken, 1)
	assert.Equal(t, []string{"rare"}, keptNames(kept))
	assert.Equal(t, []string{"common"}, names(cut))

	// common is read to its end and has nothing to decide.
	idx, added = build(introducedNameReadChunk, 0)
	kept, cut = idx.introducedNameReferrers(added, nil, taken, 1)
	assert.Equal(t, []string{"rare"}, keptNames(kept))
	assert.Empty(t, cut)

	// busy has as few declarations as rare and sorts first: its calls spend
	// the budget, it is read to its end, and rare finds the budget spent.
	idx, added = build(0, budget)
	kept, cut = idx.introducedNameReferrers(added, nil, taken, 1)
	assert.Empty(t, kept)
	assert.Equal(t, []string{"rare"}, names(cut))

	// Below the budget, rare is decided after busy.
	idx, added = build(0, budget-2)
	kept, cut = idx.introducedNameReferrers(added, nil, taken, 1)
	assert.Equal(t, []string{"rare"}, keptNames(kept))
	assert.Empty(t, cut)

	// No cap: everything is read.
	idx, added = build(introducedNameReadChunk+1, budget)
	kept, cut = idx.introducedNameReferrers(added, nil, taken, 0)
	assert.Equal(t, []string{"rare"}, keptNames(kept))
	assert.Empty(t, cut)

	// A name the budget leaves unread names no file, but the cut still marks the
	// derived fan-out incomplete: rare's caller a.py keeps its old link.
	idx, added = build(0, budget)
	kept, cut = idx.introducedNameReferrers(added, nil, nil, 1)
	require.Equal(t, []string{"rare"}, names(cut))
	observation := beginDerivedFanoutObservation(idx)
	idx.reportIntroducedNamesCut(kept, cut, nil, 1)
	fanout := observation.close()
	assert.True(t, fanout.Observed)
	assert.False(t, fanout.Complete)
	assert.Equal(t, 1, fanout.Dropped)
	assert.Equal(t, []string{affectedByFanoutPass}, fanout.Passes)

	// Mixed: busy is over the file cap and names its two files, and rare is
	// left unread with none. The verdict reads incomplete, and Dropped counts
	// the named files only, a lower bound (affectedByTruncation.Unnamed).
	idx, added = build(0, budget, "c.py", "d.py")
	kept, cut = idx.introducedNameReferrers(added, nil, taken, 1)
	assert.Empty(t, kept)
	require.Equal(t, []string{"busy", "rare"}, names(cut))
	assert.Equal(t, []string{"repo/c.py", "repo/d.py"}, cut[0].files)
	assert.True(t, cut[1].unread)
	observation = beginDerivedFanoutObservation(idx)
	idx.reportIntroducedNamesCut(kept, cut, taken, 1)
	fanout = observation.close()
	assert.True(t, fanout.Observed)
	assert.False(t, fanout.Complete)
	assert.Equal(t, 2, fanout.Dropped)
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

// A link the full index's type check decided carries semantic_source, and it
// stays when a same-named method appears elsewhere, even with no receiver
// type recorded: the catch-up has no type check to decide it again with.
// The test harness runs no type check, so the test makes the links itself.
func TestIndexFile_IntroducedNameKeepsTypedLinks(t *testing.T) {
	cases := []struct {
		name, source, method, saved, added string
		files                              map[string]string
		want                               map[string]string // caller -> its typed target
		register                           func(*parser.Registry)
	}{
		{
			name: "php", source: "php-types", method: "writeError", saved: "src/Other.php",
			added: "<?php\nclass Other {\n    public function writeError(string $m): void {}\n}\n",
			files: map[string]string{
				"src/IOInterface.php": "<?php\ninterface IOInterface { public function writeError(string $m): void; }\n",
				"src/Event.php":       "<?php\nclass Event { public function writeError(string $m): void {} }\n",
				"src/Command.php": "<?php\nclass Command\n{\n    private IOInterface $io;\n" +
					"    public function getIO(): IOInterface { return $this->io; }\n\n" +
					"    public function chain(): void { $this->getIO()->writeError(\"chain\"); }\n\n" +
					"    /** @param Event $event */\n    public function documented($event): void { $event->writeError(\"documented\"); }\n}\n",
				"src/Other.php": "<?php\nclass Other {}\n",
			},
			want: map[string]string{
				"src/Command.php::Command.chain":      "src/IOInterface.php::IOInterface.writeError",
				"src/Command.php::Command.documented": "src/Event.php::Event.writeError",
			},
			register: func(reg *parser.Registry) { reg.Register(languages.NewPHPExtractor()) },
		},
		{
			name: "java", source: "java-types", method: "label", saved: "src/shop/Other.java",
			added: "package shop;\n\npublic class Other {\n    public String label() { return \"other\"; }\n}\n",
			files: map[string]string{
				"src/shop/Box.java":    "package shop;\n\npublic class Box {\n    public Box(int n) {}\n    public String label() { return \"box\"; }\n}\n",
				"src/shop/Tag.java":    "package shop;\n\npublic class Tag {\n    public String label() { return \"tag\"; }\n}\n",
				"src/shop/Caller.java": "package shop;\n\npublic class Caller {\n    public String run() { return new Box(0).label(); }\n}\n",
				"src/shop/Other.java":  "package shop;\n\npublic class Other {}\n",
			},
			want:     map[string]string{"src/shop/Caller.java::Caller.run": "src/shop/Box.java::Box.label"},
			register: func(reg *parser.Registry) { reg.Register(languages.NewJavaExtractor()) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, src := range tc.files {
				path := filepath.Join(dir, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				writeFile(t, path, src)
			}
			idx, g := introducedNameIndex(t, dir, tc.register)
			for from, to := range tc.want {
				var call *graph.Edge
				for _, e := range g.GetOutEdges(from) {
					if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, "."+tc.method) {
						call = e
					}
				}
				require.NotNil(t, call, "%s calls %s", from, tc.method)
				// Without a type check the call may be open or bound by name:
				// link it the way the type check does.
				oldTo := call.To
				call.To = to
				if call.Meta == nil {
					call.Meta = map[string]any{}
				}
				call.Meta["semantic_source"] = tc.source
				graph.ApplyEdgeReindexes(g, []graph.EdgeReindex{{Edge: call, OldTo: oldTo}})
				require.Contains(t, introducedNameCalls(g, []string{from}), from+" -> "+to)
			}

			writeFile(t, filepath.Join(dir, tc.saved), tc.added)
			require.NoError(t, idx.IndexFile(filepath.Join(dir, tc.saved)))
			for from, to := range tc.want {
				assert.Contains(t, introducedNameCalls(g, []string{from}), from+" -> "+to, "the typed link stays")
			}
		})
	}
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

// A refusal of the step's own resolver write leaves the calls parked, with no
// provenance to restore, and hands their files to the retry, which decides
// them as a fresh index does.
func TestIncrementalReindex_RefusedIntroducedNameWriteIsRetried(t *testing.T) {
	r := newLinkRepo(t, introducedNameGoRepo())
	idx := r.mi.GetIndexer("repo")
	var refused []string
	idx.incrementalResolveFilesHook = func(frontier []string) *resolver.ResolveStats {
		if slices.Contains(frontier, "repo/svc/gamma.go") {
			refused = frontier
			return &resolver.ResolveStats{WriteRefused: true}
		}
		return idx.resolver.ResolveFilesAndIncoming(frontier)
	}
	r.files["svc/aaa.go"] = introducedNameGoOther
	r.write("svc/aaa.go")
	path := filepath.Join(r.root, "svc/aaa.go")
	failed, err := r.mi.IncrementalReindexRepo("repo", []string{path})
	idx.incrementalResolveFilesHook = nil
	require.NoError(t, err)
	require.Equal(t, []string{"repo/svc/gamma.go"}, refused, "only the step's write is refused")
	require.True(t, failed.ResolutionWriteRefused)
	require.True(t, idx.hasPendingResolutionRetry())
	calls := introducedNameStoreCalls(r.store)
	require.Len(t, calls, 1)
	assert.True(t, graph.IsUnresolvedTarget(strings.TrimPrefix(calls[0], "repo/svc/gamma.go::G -> ")), "parked until the retry: %v", calls)

	repaired, err := r.mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.False(t, repaired.ResolutionWriteRefused)
	require.False(t, idx.hasPendingResolutionRetry())
	assert.Equal(t, introducedNameStoreCalls(newLinkRepo(t, r.files).store), introducedNameStoreCalls(r.store))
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

// A static call names its class (`SystemUtils.isAtLeast()`), a call through a
// subclass name binds to the method the subclass inherits, and a call through
// a PHP property to the method of the type its doc comment names. A save that
// adds an unrelated method of that name elsewhere leaves them all, as main
// does: the catch-up can't walk an inheritance chain or follow a property's
// type to decide them again (Flask's `SomeView.as_view(...)`).
func TestIndexFile_IntroducedNameLeavesCallsOnAKnownClass(t *testing.T) {
	cases := []struct {
		name, saved, added, caller, inherited string
		files                                 map[string]string
	}{
		{
			name: "python class method", saved: "other.py", caller: "pages.py", inherited: "views.py::View.as_view",
			added: "class Other:\n    def as_view(self):\n        return 2\n",
			files: map[string]string{
				"views.py": "class View:\n    @classmethod\n    def as_view(cls, name):\n        return name\n",
				"pages.py": "from views import View\n\n\nclass Index(View):\n    pass\n\n\n" +
					"def page():\n    return Index.as_view(\"index\")\n\n\n" +
					"def local_page():\n    class Local(View):\n        pass\n    return Local.as_view(\"local\")\n",
				"other.py": "x = 1\n",
			},
		},
		{
			name: "typescript static method", saved: "svc/other.ts", caller: "svc/pages.ts", inherited: "svc/views.ts::View.asView",
			added: "export class Other {\n  asView() { return 2 }\n}\n",
			files: map[string]string{
				"svc/views.ts": "export class View {\n  static asView(name: string) { return name }\n}\n",
				"svc/pages.ts": "import { View } from './views'\n\nexport class Index extends View {}\n\nexport function page() { return Index.asView('index') }\n",
				"svc/other.ts": "export const x = 1\n",
			},
		},
		{
			name: "java static method", saved: "src/shop/Other.java", caller: "src/shop/Pages.java", inherited: "src/shop/View.java::View.asView",
			added: "package shop;\n\npublic class Other {\n    public String asView() { return \"x\"; }\n}\n",
			files: map[string]string{
				"src/shop/View.java":  "package shop;\n\npublic class View {\n    public static String asView(String name) { return name; }\n}\n",
				"src/shop/Index.java": "package shop;\n\npublic class Index extends View {}\n",
				"src/shop/Pages.java": "package shop;\n\npublic class Pages {\n    public String page() { return Index.asView(\"index\"); }\n}\n",
				"src/shop/Other.java": "package shop;\n\npublic class Other {}\n",
			},
		},
		{
			name: "php static method", saved: "src/Other.php", caller: "src/pages.php", inherited: "src/View.php::View.asView",
			added: "<?php\nclass Other {\n    public function asView() { return 2; }\n}\n",
			files: map[string]string{
				"src/View.php":  "<?php\nclass View {\n    public static function asView($name) { return $name; }\n}\n",
				"src/Index.php": "<?php\nclass Index extends View {}\n",
				"src/pages.php": "<?php\nfunction page() { return Index::asView('index'); }\n",
				"src/Other.php": "<?php\nclass Other {}\n",
			},
		},
		{
			name: "php property typed in a doc comment", saved: "src/Other.php", caller: "src/Installer.php", inherited: "src/IOInterface.php::IOInterface.writeError",
			added: "<?php\nclass Other {\n    public function writeError(string $m): void {}\n}\n",
			files: map[string]string{
				"src/IOInterface.php": "<?php\ninterface IOInterface { public function writeError(string $m): void; }\n",
				"src/Installer.php": "<?php\nclass Installer\n{\n    /** @var IOInterface */\n    private $io;\n" +
					"    public function __construct(IOInterface $io) { $this->io = $io; }\n" +
					"    public function run(): void { $this->io->writeError(\"run\"); }\n}\n",
				"src/Other.php": "<?php\nclass Other {}\n",
			},
		},
		{
			name: "java static call on its own class", saved: "src/shop/Other.java", caller: "src/shop/Caller.java", inherited: "src/shop/SystemUtils.java::SystemUtils.isAtLeast",
			added: "package shop;\n\npublic class Other {\n    boolean isAtLeast(int v) { return false; }\n}\n",
			files: map[string]string{
				"src/shop/SystemUtils.java": "package shop;\n\npublic class SystemUtils {\n    static boolean isAtLeast(int v) { return v > 1; }\n}\n",
				"src/shop/Caller.java":      "package shop;\n\npublic class Caller {\n    boolean run() { return SystemUtils.isAtLeast(2); }\n}\n",
				"src/shop/Other.java":       "package shop;\n\npublic class Other {}\n",
			},
		},
		{
			name: "php static call on its own class", saved: "src/Other.php", caller: "src/use.php", inherited: "src/Utils.php::Utils.pick",
			added: "<?php\nclass Other {\n    public function pick($v) { return 0; }\n}\n",
			files: map[string]string{
				"src/Utils.php": "<?php\nclass Utils {\n    public static function pick($v) { return $v; }\n}\n",
				"src/use.php":   "<?php\nfunction use_it() { return Utils::pick(1); }\n",
				"src/Other.php": "<?php\nclass Other {}\n",
			},
		},
		{
			name: "python class method on its own class", saved: "other.py", caller: "utils.py", inherited: "utils.py::Utils.pick",
			added: "class Other:\n    def pick(self, v):\n        return 0\n",
			files: map[string]string{
				"utils.py": "class Utils:\n    @classmethod\n    def pick(cls, v):\n        return v\n\n\ndef use_it():\n    return Utils.pick(1)\n",
				"other.py": "x = 1\n",
			},
		},
		{
			name: "typescript static call on its own class", saved: "svc/other.ts", caller: "svc/use.ts", inherited: "svc/utils.ts::Utils.pick",
			added: "export class Other {\n  pick(v: number) { return 0 }\n}\n",
			files: map[string]string{
				"svc/utils.ts": "export class Utils {\n  static pick(v: number) { return v }\n}\n",
				"svc/use.ts":   "import { Utils } from './utils'\n\nexport function useIt() { return Utils.pick(1) }\n",
				"svc/other.ts": "export const x = 1\n",
			},
		},
		{
			name: "csharp static call on its own class", saved: "src/Other.cs", caller: "src/Use.cs", inherited: "src/Utils.cs::Utils.Pick",
			added: "namespace Shop {\n    public class Other {\n        public int Pick(int v) { return 0; }\n    }\n}\n",
			files: map[string]string{
				"src/Utils.cs": "namespace Shop {\n    public class Utils {\n        public static int Pick(int v) { return v; }\n    }\n}\n",
				"src/Use.cs":   "namespace Shop {\n    public class Use {\n        public int Run() { return Utils.Pick(1); }\n    }\n}\n",
				"src/Other.cs": "namespace Shop {\n    public class Other {}\n}\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRepo(t, tc.files)
			before := introducedNameFileCalls(r.store, tc.caller)
			require.NotEmpty(t, before)
			for _, call := range before {
				require.True(t, strings.HasSuffix(call, " -> repo/"+tc.inherited), "indexed: %v", before)
			}
			r.save(map[string]string{tc.saved: tc.added})
			assert.Equal(t, before, introducedNameFileCalls(r.store, tc.caller), "the save keeps the inherited links")
		})
	}
}

// introducedNameFileCalls lists the calls out of every node of a file of
// the repository "repo".
func introducedNameFileCalls(store graph.Store, file string) []string {
	var ids []string
	for _, n := range store.GetFileNodes("repo/" + file) {
		ids = append(ids, n.ID)
	}
	var out []string
	for id, edges := range store.GetOutEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e.Kind == graph.EdgeCalls {
				out = append(out, fmt.Sprintf("%s -> %s", id, e.To))
			}
		}
	}
	sort.Strings(out)
	return out
}

// A call that a second method of its name opened goes back to the first one when
// the second is removed (#3517).
func TestCallsGoBackWhenTheAddedMethodIsRemoved(t *testing.T) {
	goMethod := func(pkg, typ string) string {
		return "package " + pkg + "\n\ntype " + typ + " struct{}\n\nfunc (" + typ + ") Helper() int { return 1 }\n"
	}
	csMethod := func(typ string) string {
		return "namespace Shop {\n    public class " + typ + " {\n        public int Helper() { return 1; }\n    }\n}\n"
	}
	pyMethod := func(typ string) string { return "class " + typ + ":\n    def helper(self):\n        return 1\n" }
	cases := []struct {
		name, saved, with, target string
		files                     map[string]string
	}{
		{"go", "svc/other.go", goMethod("svc", "Other"), "lib/state.go::State.Helper", map[string]string{
			"go.mod":        "module example.com/m\n\ngo 1.22\n",
			"lib/state.go":  goMethod("lib", "State"),
			"svc/other.go":  "package svc\n\nvar X = 1\n",
			"svc/caller.go": "package svc\n\nfunc H(x any) int { return pick(x).Helper() }\n",
		}},
		{"csharp", "svc/other.cs", csMethod("Other"), "lib/state.cs::State.Helper", map[string]string{
			"lib/state.cs":  csMethod("State"),
			"svc/other.cs":  "namespace Shop {\n    public class Other {}\n}\n",
			"svc/caller.cs": "namespace Shop {\n    public class Caller {\n        public int G(dynamic s) { return s.Helper(); }\n    }\n}\n",
		}},
		// Nothing imports State, so only the pass across repositories links these.
		{"python without an import", "lib/other.py", pyMethod("Other"), "lib/state.py::State.helper", map[string]string{
			"lib/__init__.py": "",
			"lib/state.py":    pyMethod("State"),
			"lib/other.py":    "x = 1\n",
			"svc/caller.py":   "def g(s):\n    return s.helper()\n\n\ndef h(s):\n    return s.a.helper()\n",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRepo(t, tc.files)
			linked := func() bool {
				return slices.ContainsFunc(r.edges(), func(e string) bool {
					return strings.Contains(e, "caller") && strings.Contains(e, " -calls-> repo/"+tc.target)
				})
			}
			calls := func(r *linkRepo) []string {
				return slices.DeleteFunc(r.edges(), func(e string) bool { return !strings.Contains(e, " -calls-> ") })
			}
			step := func(what string, want bool, changed map[string]string) {
				t.Helper()
				r.save(changed)
				require.Equal(t, want, linked(), what)
				require.Equal(t, calls(newLinkRepo(t, r.files)), calls(r), what)
			}
			require.True(t, linked())
			step("added", false, map[string]string{tc.saved: tc.with})
			step("removed", true, map[string]string{tc.saved: tc.files[tc.saved]})
			step("added again", false, map[string]string{tc.saved: tc.with})
			step("file deleted", true, map[string]string{tc.saved: ""})
		})
	}
}

func TestIndexFileBringsCallsBackWhenTheAddedMethodIsRemoved(t *testing.T) {
	files := map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.22\n",
		"lib/state.go":  "package lib\n\ntype State struct{}\n\nfunc (State) Helper() int { return 1 }\n",
		"svc/other.go":  "package svc\n\nvar X = 1\n",
		"svc/caller.go": "package svc\n\nfunc H(x any) int { return pick(x).Helper() }\n",
	}
	dir := t.TempDir()
	for rel, src := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755))
		writeFile(t, filepath.Join(dir, rel), src)
	}
	idx, g := introducedNameIndex(t, dir, registerGo)
	callers := []string{"svc/caller.go::H"}
	before := introducedNameCalls(g, callers)
	other := filepath.Join(dir, "svc/other.go")
	writeFile(t, other, files["svc/other.go"]+"\ntype Other struct{}\n\nfunc (Other) Helper() int { return 2 }\n")
	require.NoError(t, idx.IndexFile(other))
	require.NotEqual(t, before, introducedNameCalls(g, callers))
	writeFile(t, other, files["svc/other.go"])
	require.NoError(t, idx.IndexFile(other))
	require.Equal(t, before, introducedNameCalls(g, callers))
}
