package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// The same unresolved member call must receive the same speculative fan-out
// when a caller is re-parsed after a save as it receives on a cold index.
func TestJavaOverrideDispatchOnIncrementalCaller(t *testing.T) {
	const base = "repo/gson/JsonReader.java"
	const sub = "repo/gson/JsonTreeReader.java"
	const use = "repo/graph/Factory.java"
	const caller = use + "::Factory.read"
	const method = ".nextString"
	for _, mode := range []string{"full", "incremental", "outgoing"} {
		t.Run(mode, func(t *testing.T) {
			g := graph.New()
			for _, f := range []string{base, sub, use} {
				g.AddNode(&graph.Node{ID: f, Kind: graph.KindFile, Name: f, FilePath: f, Language: "java", RepoPrefix: "repo"})
			}
			g.AddNode(&graph.Node{ID: base + "::JsonReader", Kind: graph.KindType, Name: "JsonReader", FilePath: base, Language: "java", RepoPrefix: "repo"})
			g.AddNode(&graph.Node{ID: sub + "::JsonTreeReader", Kind: graph.KindType, Name: "JsonTreeReader", FilePath: sub, Language: "java", RepoPrefix: "repo", Meta: map[string]any{"scope_parent": "JsonReader"}})
			for _, n := range []struct{ path, recv string }{{base, "JsonReader"}, {sub, "JsonTreeReader"}} {
				g.AddNode(&graph.Node{ID: n.path + "::" + n.recv + method, Kind: graph.KindMethod, Name: "nextString", FilePath: n.path, Language: "java", RepoPrefix: "repo", Meta: map[string]any{"receiver": n.recv}})
			}
			g.AddNode(&graph.Node{ID: caller, Kind: graph.KindMethod, Name: "read", FilePath: use, Language: "java", RepoPrefix: "repo", Meta: map[string]any{"receiver": "Factory"}})
			g.AddEdge(&graph.Edge{From: caller, To: "unresolved::*.nextString", Kind: graph.EdgeCalls, FilePath: use, Line: 12})
			r := New(g)
			switch mode {
			case "full":
				require.NotNil(t, r.ResolveAll())
			case "incremental":
				require.NotNil(t, r.ResolveFilesAndIncoming([]string{use}))
			case "outgoing":
				require.NotNil(t, r.ResolveFilesOutgoing([]string{use}))
			}
			got := map[string]bool{}
			for _, e := range g.GetOutEdges(caller) {
				if e.Kind != graph.EdgeCalls || e.Line != 12 {
					continue
				}
				got[e.To] = e.IsSpeculative() && e.Meta["dispatch"] == "override"
			}
			require.Equal(t, map[string]bool{base + "::JsonReader" + method: true, sub + "::JsonTreeReader" + method: true}, got)
		})
	}
}

// Incremental dispatch must walk only named parents, not enumerate unrelated
// type nodes on every save. Keep matching the existing full-pass hierarchy
// even with duplicate type names, generic parent spellings and cycles.
func TestJavaDispatchLazyHierarchyMatchesFull(t *testing.T) {
	g := graph.New()
	for _, tc := range []struct{ id, name, parent, lang string }{
		{"a::Reader", "Reader", "pkg.Root<T>", "java"},
		{"b::Reader", "Reader", "Other", "java"},
		{"a::Tree", "Tree", "Reader", "java"},
		{"a::Other", "Other", "Tree", "java"},
		{"a::Root", "Root", "", "java"},
		{"k::Reader", "Reader", "Unrelated", "kotlin"},
	} {
		g.AddNode(&graph.Node{ID: tc.id, Name: tc.name, Kind: graph.KindType, Language: tc.lang, Meta: map[string]any{"scope_parent": tc.parent}})
	}
	candidates := []*graph.Node{
		{ID: "reader.next", Kind: graph.KindMethod, Meta: map[string]any{"receiver": "Reader"}},
		{ID: "tree.next", Kind: graph.KindMethod, Meta: map[string]any{"receiver": "Tree"}},
	}
	want := javaTypeAncestors(g)
	guard := hierarchyGuardStore{Store: g, t: t}
	got := javaDispatchAncestors(guard, true)(candidates)
	require.Equal(t, want["Reader"], got["Reader"])
	require.Equal(t, want["Tree"], got["Tree"])
	require.True(t, javaOverridesRelated(candidates, got))
	require.NotContains(t, got["Reader"], "Unrelated")
}
