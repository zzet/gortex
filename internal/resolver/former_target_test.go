package resolver

import (
	"cmp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A reference whose target went away goes back to it with the origin that the link
// had, before the rules for a name could choose, if it is still the same declaration.
func TestReferenceGoesBackToItsTarget(t *testing.T) {
	const area, calls = "app/lib/area.rb", "app/lib/calls.rb"
	method := func(id, sign string) *graph.Node {
		return &graph.Node{ID: area + "::" + id, Kind: graph.KindMethod, Name: "width", FilePath: area, Language: "ruby", RepoPrefix: "app",
			Meta: map[string]any{"receiver": "Area", "signature": sign}}
	}
	param := func(typ string) *graph.Node {
		return &graph.Node{ID: area + "::Area.width#param:a@0", Kind: graph.KindParam, Name: "a", FilePath: area, Language: "ruby", RepoPrefix: "app", Meta: map[string]any{"type": typ}}
	}
	inModule := func(n *graph.Node) *graph.Node {
		n.Meta["scope_mod"] = "inner"
		return n
	}
	own := func() []*graph.Node { return []*graph.Node{method("Area.width", "def width(a)"), param("int")} }
	other := method("Wall.width", "def width(a)")
	for _, tc := range []struct {
		name string
		now  []*graph.Node
		back bool
	}{
		{"the same", own(), true},
		{"another signature", []*graph.Node{method("Area.width", "def width(a, b)"), param("int")}, false},
		{"another type of its parameter", []*graph.Node{method("Area.width", "def width(a)"), param("string")}, false},
		{"beside another one of the name", append(own(), method("Area.width_L9", "def width(a)")), false},
		{"in another module", []*graph.Node{inModule(method("Area.width", "def width(a)")), param("int")}, false},
		{"the second of two, now the first", []*graph.Node{method("Area.width", "def width(b)"), param("int")}, false},
		{"gone", []*graph.Node{other}, false},
	} {
		for _, passes := range []int{1, 2} { // the first may look at the call while its target is away
			g := graph.New()
			g.AddNode(&graph.Node{ID: calls + "::run", Kind: graph.KindMethod, Name: "run", FilePath: calls, Language: "ruby", RepoPrefix: "app"})
			call := &graph.Edge{From: calls + "::run", To: area + "::Area.width", Kind: graph.EdgeCalls, FilePath: calls, Line: 3, Origin: graph.OriginTextMatched, Confidence: 0.4}
			graph.StashRestubProvenance(call)
			NewTargetMarks(own(), nil).Note(call, own()[0])
			call.To = graph.UnresolvedMarker + "width"
			for pass := range passes {
				if pass == passes-1 {
					g.AddBatch(tc.now, nil)
				}
				r := New(g)
				back := r.linkFormerTarget(call, &ResolveStats{})
				require.Equal(t, tc.back && pass == passes-1, back, "%s, pass %d", tc.name, pass)
				if !back {
					graph.RestoreRestubProvenance(call) // as after each try
					require.Equal(t, area+"::Area.width", graph.FormerTargets(call)[0].ID)
					require.False(t, graph.HasRestubProvenance(call))
				}
			}
			if tc.back {
				require.Equal(t, area+"::Area.width", call.To)
				require.Equal(t, graph.OriginTextMatched, call.Origin)
				require.InDelta(t, 0.4, call.Confidence, 0)
				require.Empty(t, call.Meta)
			}
		}
	}
}

// The ID of all overloads but the first contains their line.
func TestReferenceGoesBackToAnOverloadOnAnotherLine(t *testing.T) {
	const area, calls = "app/lib/Area.java", "app/lib/Calls.java"
	overloads := func(signatures ...string) []*graph.Node { // by ID, signature
		var all []*graph.Node
		for i := 0; i < len(signatures); i += 2 {
			all = append(all, &graph.Node{ID: area + "::Area." + signatures[i], Kind: graph.KindMethod, Name: "width", FilePath: area, Language: "java", RepoPrefix: "app",
				Meta: map[string]any{"signature": signatures[i+1]}})
		}
		return all
	}
	for _, tc := range []struct {
		name        string
		before, now []*graph.Node
		want        []string // for each one before
	}{
		{"below a new line", overloads("width", "width(a)", "width_L9", "width(a, b)"), overloads("width", "width(a)", "width_L10", "width(a, b)"), []string{"width", "width_L10"}},
		{"below as many new lines as there are between two", overloads("width", "width(a)", "width_L9", "width(a, b)", "width_L11", "width(b)"), overloads("width", "width(a)", "width_L11", "width(a, b)", "width_L13", "width(b)"), []string{"width", "width_L11", "width_L13"}},
		{"in another order", overloads("width", "width(a)", "width_L9", "width(a, b)"), overloads("width", "width(a, b)", "width_L12", "width(a)"), []string{"width_L12", "width"}},
		{"one of them changed", overloads("width", "width(a)", "width_L9", "width(a, b)"), overloads("width", "width(a)", "width_L10", "width(a, c)"), []string{"", ""}},
		{"nothing tells them apart, below a new line", overloads("width", "width(a)", "width_L9", "width(a)"), overloads("width", "width(a)", "width_L10", "width(a)"), []string{"", ""}},
		{"nothing tells them apart, on the same lines", overloads("width", "width(a)", "width_L9", "width(a)"), overloads("width", "width(a)", "width_L9", "width(a)"), []string{"width", "width_L9"}},
	} {
		for i, target := range tc.before {
			g := graph.New()
			g.AddBatch(append(tc.now, &graph.Node{ID: calls + "::Calls.run", Kind: graph.KindMethod, Name: "run", FilePath: calls, Language: "java", RepoPrefix: "app"}), nil)
			call := &graph.Edge{From: calls + "::Calls.run", To: target.ID, Kind: graph.EdgeCalls, FilePath: calls, Line: 3}
			graph.StashRestubProvenance(call)
			var fresh []*graph.Node
			for _, n := range tc.now {
				parsed := *n
				parsed.ID = strings.TrimPrefix(n.ID, "app/")
				fresh = append(fresh, &parsed)
			}
			marks := NewTargetMarks(tc.before, fresh)
			require.Equal(t, tc.want[i] != "" && area+"::Area."+tc.want[i] != target.ID, marks.Shifted(target), "%s, %s", tc.name, target.ID)
			marks.Note(call, target)
			call.To = graph.UnresolvedMarker + "width"
			require.Equal(t, tc.want[i] != "", New(g).linkFormerTarget(call, &ResolveStats{}), "%s, %s", tc.name, target.ID)
			if tc.want[i] != "" {
				require.Equal(t, area+"::Area."+tc.want[i], call.To, tc.name)
			}
		}
	}
}

// A reference that a rule has linked elsewhere while its target was away goes back when
// that target goes away in turn, as with a type that has another name for a while.
func TestReferenceRemembersTheTargetBefore(t *testing.T) {
	const area, calls = "app/lib/area.rb", "app/lib/calls.rb"
	method := func(owner string) *graph.Node {
		return &graph.Node{ID: area + "::" + owner + ".width", Kind: graph.KindMethod, Name: "width", FilePath: area, Language: "ruby", RepoPrefix: "app"}
	}
	g := graph.New()
	g.AddNode(&graph.Node{ID: calls + "::run", Kind: graph.KindMethod, Name: "run", FilePath: calls, Language: "ruby", RepoPrefix: "app"})
	call := &graph.Edge{From: calls + "::run", Kind: graph.EdgeCalls, FilePath: calls, Line: 3}
	save := func(from, to string) {
		call.To = method(from).ID
		graph.StashRestubProvenance(call)
		NewTargetMarks([]*graph.Node{method(from)}, nil).Note(call, method(from))
		call.To = graph.UnresolvedMarker + "width"
		g.EvictFile(area)
		g.AddNode(method(to))
	}
	call.Origin = graph.OriginTextMatched
	for _, name := range []string{"Wall", "Side"} {
		save("Area", name)
		require.False(t, New(g).linkFormerTarget(call, &ResolveStats{}))
		call.To, call.Origin = method(name).ID, graph.OriginASTResolved // by its name
		graph.RestoreRestubProvenance(call)
		require.Equal(t, area+"::Area.width", graph.FormerTargets(call)[0].ID)
		save(name, "Area")
		require.True(t, New(g).linkFormerTarget(call, &ResolveStats{}))
		require.Equal(t, area+"::Area.width", call.To)
		require.Equal(t, graph.OriginTextMatched, call.Origin)
		require.Empty(t, call.Meta)
	}
}

// A reference that belongs elsewhere by now does not go back to the first file when its
// present target is away for a moment, though that file declares its name again.
func TestReferenceForgetsATargetInAnotherFile(t *testing.T) {
	const calls = "app/lib/calls.rb"
	method := func(file string) *graph.Node {
		return &graph.Node{ID: file + "::Area.width", Kind: graph.KindMethod, Name: "width", FilePath: file, Language: "ruby", RepoPrefix: "app"}
	}
	first, second := method("app/lib/first.rb"), method("app/lib/second.rb")
	g := graph.New()
	g.AddNode(&graph.Node{ID: calls + "::run", Kind: graph.KindMethod, Name: "run", FilePath: calls, Language: "ruby", RepoPrefix: "app"})
	g.AddNode(first)
	call := &graph.Edge{From: calls + "::run", Kind: graph.EdgeCalls, FilePath: calls, Line: 3}
	away := func(n *graph.Node) {
		call.To = n.ID
		graph.StashRestubProvenance(call)
		NewTargetMarks([]*graph.Node{n}, nil).Note(call, n)
		call.To = graph.UnresolvedMarker + "width"
		g.EvictFile(n.FilePath)
	}
	away(first)
	g.AddNode(second)
	call.To = second.ID
	graph.RestoreRestubProvenance(call)
	g.AddNode(first)
	away(second)
	require.False(t, New(g).linkFormerTarget(call, &ResolveStats{}))
	graph.RestoreRestubProvenance(call)
	g.AddNode(second)
	require.True(t, New(g).linkFormerTarget(call, &ResolveStats{}))
	require.Equal(t, second.ID, call.To)
}

// The guard takes a proven link back only from a Go call that remembers the method of
// another type.
func TestGuardLeavesProvenLinksWithoutMemory(t *testing.T) {
	const one, two, use = "app/one/one.go", "app/two/two.go", "app/use/use.go"
	node := func(kind graph.NodeKind, file, id, name string) *graph.Node {
		return &graph.Node{ID: file + "::" + id, Kind: kind, Name: name, FilePath: file, Language: "go", RepoPrefix: "app", Meta: map[string]any{}}
	}
	for _, tc := range []struct {
		name, was, origin string
		stays             bool
	}{
		{"without memory", "", graph.OriginASTResolved, true},
		{"of another type", one + "::Config.Check", graph.OriginASTResolved, false},
		{"of another type, confirmed by a language server", one + "::Config.Check", graph.OriginLSPResolved, true},
		{"of the same method", two + "::Config.Check", graph.OriginASTResolved, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			method := node(graph.KindMethod, two, "Config.Check", "Check")
			method.Meta["receiver"] = "Config"
			call := &graph.Edge{From: use + "::Keep", To: cmp.Or(tc.was, "unresolved::*.Check"), Kind: graph.EdgeCalls, FilePath: use, Line: 5, Origin: tc.origin, Meta: map[string]any{}}
			if tc.was != "" {
				graph.StashRestubProvenance(call)
				graph.MarkRestub(call, "mark", one)
				call.To = "unresolved::*.Check"
				graph.RestoreRestubProvenance(call)
			}
			call.To, call.Origin, call.Confidence = method.ID, tc.origin, 0.9
			g.AddBatch([]*graph.Node{node(graph.KindType, one, "Config", "Config"), node(graph.KindType, two, "Config", "Config"), method, node(graph.KindFunction, use, "Keep", "Keep")}, []*graph.Edge{call})
			job := reindexJob{edge: call, kind: call.Kind, oldTo: "unresolved::*.Check", newTo: method.ID, origin: tc.origin, confidence: 0.9}
			require.Equal(t, tc.was != "", guardCandidateJob(&job))
			New(g).guardCrossPackageCallEdges([]reindexJob{job}, map[string]map[string]struct{}{use: {"app/use": {}}})
			require.Equal(t, tc.stays, call.To == method.ID, call.To)
		})
	}
}
