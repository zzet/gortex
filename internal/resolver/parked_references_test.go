package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A pass that may not look at all the references waiting for the names of a save
// says so, and still links the Rust calls that the save has parked: the names with
// the fewest first, as far as the limit goes.
func TestRefusedPassLinksParkedRustCalls(t *testing.T) {
	const file, calls, limit = "app/src/arg.rs", "app/src/calls.rs", graph.MaxIncomingSourceCandidateRows
	for _, tc := range []struct {
		name         string
		parked, open map[string]int
		linked       map[string]int
		refused      bool
		over         int
	}{
		{"below the limit", map[string]int{"new": 3, "long": 2}, map[string]int{"help": 5}, map[string]int{"new": 3, "long": 2}, false, 0},
		{"too many open ones", map[string]int{"new": 3, "long": 2}, map[string]int{"help": limit}, map[string]int{"new": 3, "long": 2}, true, 0},
		{"too many parked ones", map[string]int{"new": limit, "long": 2}, nil, map[string]int{"new": 0, "long": 2}, true, limit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			nodes := []*graph.Node{
				{ID: file, Kind: graph.KindFile, Name: "arg.rs", FilePath: file, Language: "rust", RepoPrefix: "app"},
				{ID: calls, Kind: graph.KindFile, Name: "calls.rs", FilePath: calls, Language: "rust", RepoPrefix: "app"},
				{ID: calls + "::run", Kind: graph.KindFunction, Name: "run", FilePath: calls, Language: "rust", RepoPrefix: "app"},
				{ID: file + "::Arg", Kind: graph.KindType, Name: "Arg", FilePath: file, Language: "rust", RepoPrefix: "app"},
			}
			for _, name := range []string{"new", "long", "help"} {
				nodes = append(nodes, &graph.Node{ID: file + "::Arg." + name, Kind: graph.KindMethod, Name: name, FilePath: file,
					Language: "rust", RepoPrefix: "app", Meta: map[string]any{"receiver": "Arg"}})
			}
			var edges []*graph.Edge
			call := func(name string) *graph.Edge {
				e := &graph.Edge{From: calls + "::run", To: file + "::Arg." + name, Kind: graph.EdgeCalls, FilePath: calls,
					Line: len(edges) + 1, Origin: graph.OriginASTResolved, Confidence: 0.9, Meta: map[string]any{"rust_recv_expr": "arg()"}}
				edges = append(edges, e)
				return e
			}
			for name, n := range tc.parked {
				for range n {
					e := call(name)
					graph.StashRestubProvenance(e)
					e.To = graph.UnresolvedMarker + name
				}
			}
			for name, n := range tc.open {
				for range n {
					e := call(name)
					e.To, e.Origin, e.Confidence = graph.UnresolvedMarker+"*."+name, "", 0
				}
			}
			g.AddBatch(nodes, edges)

			logs, observed := observedResolverLogger()
			r := New(g)
			r.SetLogger(logs)
			stats := r.ResolveFilesAndIncomingBounded([]string{file})
			require.Equal(t, tc.refused, stats.IncomingAdmissionRefused)
			require.Equal(t, tc.refused, observed.FilterMessage("resolver: incoming stub admission refused").Len() > 0)
			over := observed.FilterMessage("resolver: parked references are over the limit too").All()
			require.Equal(t, tc.over > 0, len(over) > 0)
			for _, entry := range over {
				require.EqualValues(t, tc.over, entry.ContextMap()["stay_parked"])
			}
			for name, want := range tc.linked {
				linked := g.GetInEdges(file + "::Arg." + name)
				got := 0
				for _, e := range linked {
					if e.Kind == graph.EdgeCalls {
						got++
						require.Equal(t, graph.OriginASTResolved, e.Origin)
						require.False(t, graph.HasRestubProvenance(e))
					}
				}
				require.Equal(t, want, got, name)
			}
			left := g.GetInEdges(graph.UnresolvedMarker + "new")
			require.Len(t, left, tc.over)
			for _, e := range left {
				require.True(t, graph.HasRestubProvenance(e), "a parked call that is not looked at remembers its target")
			}
		})
	}
}

// A reference whose target is back is looked at in every language, also if a save in
// between has left it open. A refused pass links nothing else.
func TestRefusedPassLinksReferencesWhoseTargetIsBack(t *testing.T) {
	const file, calls = "app/lib/area.rb", "app/lib/calls.rb"
	method := func(name, sign string) *graph.Node {
		return &graph.Node{ID: file + "::Area." + name, Kind: graph.KindMethod, Name: name, FilePath: file, Language: "ruby",
			RepoPrefix: "app", Meta: map[string]any{"receiver": "Area", "signature": sign}}
	}
	for _, between := range []bool{false, true} {
		g := graph.New()
		edges := make([]*graph.Edge, 0, graph.MaxIncomingSourceCandidateRows+3)
		for _, name := range []string{"width", "height", "depth"} {
			e := &graph.Edge{From: calls + "::run", To: file + "::Area." + name, Kind: graph.EdgeCalls, FilePath: calls,
				Line: len(edges) + 1, Origin: graph.OriginTextMatched, Confidence: 0.4}
			graph.StashRestubProvenance(e)
			was := method(name, "def "+name)
			NewTargetMarks([]*graph.Node{was}, nil).Note(e, was)
			e.To = graph.UnresolvedMarker + name
			if between {
				graph.RestoreRestubProvenance(e) // as after a pass that has not found it
			}
			edges = append(edges, e)
		}
		for range graph.MaxIncomingSourceCandidateRows {
			edges = append(edges, &graph.Edge{From: calls + "::run", To: graph.UnresolvedMarker + "width", Kind: graph.EdgeCalls, FilePath: calls, Line: len(edges) + 1})
		}
		g.AddBatch([]*graph.Node{
			{ID: file, Kind: graph.KindFile, Name: "area.rb", FilePath: file, Language: "ruby", RepoPrefix: "app"},
			{ID: calls, Kind: graph.KindFile, Name: "calls.rb", FilePath: calls, Language: "ruby", RepoPrefix: "app"},
			{ID: calls + "::run", Kind: graph.KindMethod, Name: "run", FilePath: calls, Language: "ruby", RepoPrefix: "app"},
			method("width", "def width"), method("height", "def height(unit)"),
		}, edges)
		require.True(t, New(g).ResolveFilesAndIncomingBounded([]string{file}).IncomingAdmissionRefused)
		back := g.GetInEdges(file + "::Area.width")
		require.Len(t, back, 1)
		require.Equal(t, 1, back[0].Line)
		require.Equal(t, graph.OriginTextMatched, back[0].Origin)
		require.Empty(t, back[0].Meta)
		require.Len(t, g.GetInEdges(graph.UnresolvedMarker+"depth"), 1)
	}
}
