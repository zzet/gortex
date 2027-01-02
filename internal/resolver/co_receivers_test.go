package resolver

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

func coReceiverMethods(g graph.Store, repo, file string) {
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, Language: "go", RepoPrefix: repo})
	g.AddNode(&graph.Node{ID: file + "::A.Size", Kind: graph.KindMethod, Name: "Size", FilePath: file, StartLine: 5, EndLine: 5, Language: "go", RepoPrefix: repo, Meta: map[string]any{"receiver": "A"}})
	g.AddNode(&graph.Node{ID: file + "::B.Size", Kind: graph.KindMethod, Name: "Size", FilePath: file, StartLine: 9, EndLine: 9, Language: "go", RepoPrefix: repo, Meta: map[string]any{"receiver": "B"}})
}

func mergedSizeCall(from, file string, line int, recv, other string) *graph.Edge {
	return &graph.Edge{From: from, To: "unresolved::*.Size", Kind: graph.EdgeCalls, FilePath: file, Line: line,
		Meta: map[string]any{"receiver_type": recv, graph.CoReceiversMeta: []map[string]any{{"receiver_type": other}}}}
}

// coReceiverCalls returns from's call targets; it fails on a bound row that
// still carries a merged list.
func coReceiverCalls(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var out []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			assert.Nil(t, graph.CoReceivers(e), "bound row %s keeps the list", e.To)
		}
		out = append(out, e.To)
	}
	return out
}

// A merged call is not bound by its position: the resolver binds and splits it.
func TestCoReceiversTakeNoPriorBinding(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "p/use.go::use", Kind: graph.KindFunction, Name: "use", FilePath: "p/use.go", Language: "go", StartLine: 3, EndLine: 3})
	g.AddNode(&graph.Node{ID: "p/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "p/use.go", Language: "go"})
	coReceiverMethods(g, "", "p/t.go")
	e := mergedSizeCall("p/use.go::use", "p/use.go", 3, "A", "B")
	g.AddEdge(e)
	r := New(g)
	r.SetPriorBindings(map[string]PriorBinding{
		PriorBindingKey(e.From, e.Kind, e.Line, e.To): {To: "p/t.go::A.Size", Origin: graph.OriginASTResolved, Confidence: 0.95},
	})
	r.ResolveFilesAndIncoming([]string{"p/use.go"})
	assert.ElementsMatch(t, []string{"p/t.go::A.Size", "p/t.go::B.Size"}, coReceiverCalls(t, g, "p/use.go::use"))
}

// The deferred LSP pass answers for the line, not a receiver: the row it binds
// drops the list.
func TestCoReceiversDroppedByTheDeferredLSPPass(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "p/use.go::use", Kind: graph.KindFunction, Name: "use", FilePath: "p/use.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "p/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "p/use.go", Language: "go"})
	coReceiverMethods(g, "", "p/t.go")
	g.AddEdge(mergedSizeCall("p/use.go::use", "p/use.go", 3, "X", "Y"))
	r := New(g)
	r.SetLSPHelper(&fakeLSPHelper{exts: []string{".go"}, defs: map[lspKey]lspAnswer{
		{path: "p/use.go", line: 3, name: "Size"}: {defPath: "p/t.go", defLine: 5},
	}})
	r.ResolveAll()
	assert.Equal(t, []string{"p/t.go::A.Size"}, coReceiverCalls(t, g, "p/use.go::use"))
}

// The cross-repo pass binds a merged call for one receiver: the row drops the list.
func TestCoReceiversDroppedByTheCrossRepoPass(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	coReceiverMethods(g, "repoB", "repoB/lib/b.go")
	wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/b.go")
	g.AddEdge(mergedSizeCall("repoA/pkg/a.go::Caller", "repoA/pkg/a.go", 10, "A", "B"))
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	assert.Equal(t, []string{"repoB/lib/b.go::A.Size"}, coReceiverCalls(t, g, "repoA/pkg/a.go::Caller"))
}

// A marked Go call (`s.Code()` left open beside `want.Code()`, whose link a
// save gave back) may take a method by name but not a package function,
// which an unmarked call still takes (#3591).
func TestCoReceiverSplitTakesNoPackageFunction(t *testing.T) {
	for name, tc := range map[string]struct {
		split, method bool
		want          string
	}{
		"split off, only a function":  {split: true, want: "unresolved::*.Code"},
		"alone, only a function":      {want: "p/status.go::Code"},
		"split off, a method as well": {split: true, method: true, want: "p/t.go::Status.Code"},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "p/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "p/use.go", Language: "go"})
			g.AddNode(&graph.Node{ID: "p/use.go::use", Kind: graph.KindFunction, Name: "use", FilePath: "p/use.go", StartLine: 3, EndLine: 3, Language: "go"})
			g.AddNode(&graph.Node{ID: "p/status.go", Kind: graph.KindFile, Name: "status.go", FilePath: "p/status.go", Language: "go"})
			g.AddNode(&graph.Node{ID: "p/status.go::Code", Kind: graph.KindFunction, Name: "Code", FilePath: "p/status.go", StartLine: 3, EndLine: 3, Language: "go"})
			if tc.method {
				g.AddNode(&graph.Node{ID: "p/t.go", Kind: graph.KindFile, Name: "t.go", FilePath: "p/t.go", Language: "go"})
				g.AddNode(&graph.Node{ID: "p/t.go::Status.Code", Kind: graph.KindMethod, Name: "Code", FilePath: "p/t.go", StartLine: 5, EndLine: 5, Language: "go", Meta: map[string]any{"receiver": "Status"}})
			}
			e := &graph.Edge{From: "p/use.go::use", To: "unresolved::*.Code", Kind: graph.EdgeCalls, FilePath: "p/use.go", Line: 3,
				Meta: map[string]any{"return_usage": "condition"}}
			if tc.split {
				graph.MarkCoReceiverSplit(e)
			}
			g.AddEdge(e)
			New(g).ResolveAll()
			got := coReceiverCalls(t, g, "p/use.go::use")
			assert.Equal(t, []string{tc.want}, got)
			for _, out := range g.GetOutEdges("p/use.go::use") {
				if !graph.IsUnresolvedTarget(out.To) {
					assert.False(t, graph.CoReceiverSplit(out), "a bound row drops the mark: %v %s", out.Meta, out.Origin)
				}
			}
		})
	}
}

// The resolver's split marks the next receiver of a Go row that bound
// through its receiver type, not of one bound by name alone, which a
// cross-package guard may revert (#3591). The bound row drops the mark.
func TestSplitCoReceiversMarksBesideAReceiverTypedBind(t *testing.T) {
	for name, tc := range map[string]struct {
		file, origin string
		marked       bool
	}{
		"receiver typed": {"p/use.go", graph.OriginASTResolved, true},
		"by name":        {"p/use.go", graph.OriginTextMatched, false},
		"not go":         {"p/Use.java", graph.OriginASTResolved, false},
	} {
		pre := &graph.Edge{From: tc.file + "::use", To: "unresolved::*.Code", Kind: graph.EdgeCalls, FilePath: tc.file, Line: 3,
			Meta: map[string]any{"receiver_type": "Status", graph.CoReceiverSplitMeta: true, graph.CoReceiversMeta: []map[string]any{{"return_usage": "condition"}}}}
		bound := *pre
		bound.To, bound.Origin = "p/t.go::Status.Code", tc.origin
		bound.Meta = maps.Clone(pre.Meta)
		next, ok := splitCoReceivers(pre, &bound)
		assert.True(t, ok, name)
		assert.Equal(t, tc.marked, graph.CoReceiverSplit(next.call), name)
		assert.Nil(t, graph.CoReceivers(next.call), name)
		assert.False(t, graph.CoReceiverSplit(&bound), name)
		assert.Nil(t, graph.CoReceivers(&bound), name)
	}
}

// Nor does the cross-repo pass give a marked Go call a package function of
// another repo by name (#3591).
func TestCoReceiverSplitTakesNoPackageFunctionAcrossRepos(t *testing.T) {
	for _, split := range []bool{true, false} {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
		g.AddNode(&graph.Node{ID: "repoA/pkg/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
		g.AddNode(&graph.Node{ID: "repoB/lib/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "repoB/lib/b.go", Language: "go", RepoPrefix: "repoB"})
		g.AddNode(&graph.Node{ID: "repoB/lib/b.go::Code", Kind: graph.KindFunction, Name: "Code", FilePath: "repoB/lib/b.go", StartLine: 3, EndLine: 3, Language: "go", RepoPrefix: "repoB"})
		wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/b.go")
		e := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::*.Code", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 10,
			Meta: map[string]any{"return_usage": "condition"}}
		if split {
			graph.MarkCoReceiverSplit(e)
		}
		g.AddEdge(e)
		New(g).ResolveAll()
		NewCrossRepo(g).ResolveAll()
		want := "repoB/lib/b.go::Code"
		if split {
			want = "unresolved::*.Code"
		}
		assert.Equal(t, []string{want}, coReceiverCalls(t, g, "repoA/pkg/a.go::Caller"), "split %v", split)
	}
}

// The incremental skip must not carry a marked call over to one that lost the
// mark with the call bound beside it: alone, the call may take a package
// function (#3591).
func TestEdgeShapeSeparatesCoReceiverSplit(t *testing.T) {
	r := New(graph.New())
	split := &graph.Edge{From: "p/use.go::use", To: "unresolved::*.Code", Kind: graph.EdgeCalls, FilePath: "p/use.go",
		Meta: map[string]any{graph.CoReceiverSplitMeta: true}}
	alone := &graph.Edge{From: split.From, To: split.To, Kind: split.Kind, FilePath: split.FilePath}
	assert.NotEqual(t, r.edgeShape(split), r.edgeShape(alone))
}

// A marked Go call inside a method (`sc.creds.String()` split off beside
// `sc.CallCredsConfigs().String()` in ServerConfig.String) may take another
// method of the caller's type but not the calling method itself, which an
// unmarked call still takes (#3591).
func TestCoReceiverSplitTakesNotTheCallingMethod(t *testing.T) {
	for name, tc := range map[string]struct {
		name  string
		split bool
		want  string
	}{
		"split off, the caller's own name": {name: "String", split: true, want: "unresolved::*.String"},
		"alone, the caller's own name":     {name: "String", want: "p/c.go::Config.String"},
		"split off, another method":        {name: "Bytes", split: true, want: "p/c.go::Config.Bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "p/c.go", Kind: graph.KindFile, Name: "c.go", FilePath: "p/c.go", Language: "go"})
			g.AddNode(&graph.Node{ID: "p/c.go::Config.String", Kind: graph.KindMethod, Name: "String", FilePath: "p/c.go", StartLine: 3, EndLine: 6, Language: "go", Meta: map[string]any{"receiver": "Config"}})
			g.AddNode(&graph.Node{ID: "p/c.go::Config.Bytes", Kind: graph.KindMethod, Name: "Bytes", FilePath: "p/c.go", StartLine: 8, EndLine: 8, Language: "go", Meta: map[string]any{"receiver": "Config"}})
			e := &graph.Edge{From: "p/c.go::Config.String", To: "unresolved::*." + tc.name, Kind: graph.EdgeCalls, FilePath: "p/c.go", Line: 4,
				Meta: map[string]any{"recv_field": "creds"}}
			if tc.split {
				graph.MarkCoReceiverSplit(e)
			}
			g.AddEdge(e)
			New(g).ResolveAll()
			assert.Equal(t, []string{tc.want}, coReceiverCalls(t, g, "p/c.go::Config.String"))
		})
	}
}
