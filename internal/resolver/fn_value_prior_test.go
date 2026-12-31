package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Only an unchanged file can rely on the distance from field to method.
func TestFnValuePriorMethodValueOffset(t *testing.T) {
	const file, from, method = "p.go", "p.go::show", "p.go::Box.Weight"
	nodes := []*graph.Node{
		{ID: from, Kind: graph.KindFunction, Name: "show", FilePath: file},
		{ID: method, Kind: graph.KindMethod, Name: "Weight", FilePath: file},
	}
	candidate := func() *graph.Edge {
		return &graph.Edge{
			From: from, To: graph.FnValuePlaceholderMarker + "Weight", Kind: graph.EdgeReferences, FilePath: file, Line: 5,
			Meta: map[string]any{"via": fnValueCandidateVia, metaFnValueName: "Weight"},
		}
	}
	g := graph.New()
	checked := candidate()
	checked.Meta["fn_value_offset"] = int64(2)
	g.AddBatch(nodes, []*graph.Edge{checked})
	require.Equal(t, 1, ResolveFnValueCallbacks(g))
	t.Run("standing", func(t *testing.T) {
		prior := NewFnValuePrior()
		prior.AddFile("other.go", nil, nil)
		require.Zero(t, resolveFnValueCallbacksWithPrior(g, nil, prior))
		refs := g.GetInEdges(method)
		require.Len(t, refs, 1)
		require.Equal(t, 7, refs[0].Line)
	})
	t.Run("reparsed", func(t *testing.T) {
		prior := NewFnValuePrior()
		prior.AddFile(file, nodes, g.GetOutEdgesByNodeIDs([]string{from}))
		fresh := graph.New()
		fresh.AddBatch(nodes, []*graph.Edge{candidate()})
		require.Equal(t, 1, ResolveFnValueCallbacksForFiles(fresh, []string{file}, prior))
		refs := fresh.GetInEdges(method)
		require.Len(t, refs, 1)
		require.Equal(t, 5, refs[0].Line)
		require.NotContains(t, refs[0].Meta, "fn_value_offset")
	})
}

// A candidate whose registration gave way to a promoted read in the prior is
// reused while the read is there, and resolved once it is gone.
func TestFnValuePriorResolvesOnceThePromotedReadIsGone(t *testing.T) {
	const file = "src.go"
	for _, tc := range []struct {
		name, handler, from string
	}{
		{"same_registrar", file + "::handle", file + "::register"},
		{"renamed_registrar", file + "::handle", file + "::registerAll"},
		{"duplicate_declaration", file + "::T.handle_L9", file + "::register"},
	} {
		for _, readStays := range []bool{true, false} {
			name := tc.name + "/read_gone"
			if readStays {
				name = tc.name + "/read_stays"
			}
			t.Run(name, func(t *testing.T) {
				rows := func(from string, line int) (candidate, read *graph.Edge) {
					candidate = &graph.Edge{
						From: from, To: graph.FnValuePlaceholderMarker + "handle",
						Kind: graph.EdgeReferences, FilePath: file, Line: line,
						Meta: map[string]any{"via": fnValueCandidateVia, metaFnValueName: "handle"},
					}
					read = &graph.Edge{From: from, To: tc.handler, Kind: graph.EdgeReferences, FilePath: file, Line: line}
					return candidate, read
				}
				function := func(id, name string) *graph.Node {
					return &graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: file}
				}
				handler := function(tc.handler, "handle")

				const priorFrom = file + "::register"
				candidate, read := rows(priorFrom, 3)
				prior := NewFnValuePrior()
				prior.AddFile(file, []*graph.Node{function(priorFrom, "register"), handler},
					map[string][]*graph.Edge{priorFrom: {candidate, read}})

				g := graph.New()
				candidate, read = rows(tc.from, 5)
				edges := []*graph.Edge{candidate}
				if readStays {
					edges = append(edges, read)
				}
				g.AddBatch([]*graph.Node{function(tc.from, "register"), handler}, edges)

				landed := ResolveFnValueCallbacksForFiles(g, []string{file}, prior)
				if readStays {
					require.Zero(t, landed)
					return
				}
				require.Equal(t, 1, landed)
				in := g.GetInEdges(tc.handler)
				require.Len(t, in, 1)
				require.True(t, isFnValueRegistration(in[0]))
				require.Equal(t, 5, in[0].Line)
			})
		}
	}
}

// An earlier choice is dropped when its function isn't in the graph any more,
// also if no file of the prior declared it.
func TestFnValuePriorDropsAChoiceWhoseFunctionIsGone(t *testing.T) {
	const setup, gone, stays = "setup.c::setup", "old.c::handler", "new.c::handler"
	function := func(id, name, file string) *graph.Node {
		return &graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: file}
	}
	row := func(to, via string, line int) *graph.Edge {
		return &graph.Edge{
			From: setup, To: to, Kind: graph.EdgeReferences, FilePath: "setup.c", Line: line,
			Meta: map[string]any{"via": via, metaFnValueName: "handler", "fn_value_ungated": true},
		}
	}
	placeholder := graph.FnValuePlaceholderMarker + "handler"
	for name, tc := range map[string]struct {
		nodes []*graph.Node
		want  string
	}{
		"it is still there": {[]*graph.Node{function(gone, "handler", "old.c"), function(stays, "handler", "new.c")}, gone},
		"it is gone":        {[]*graph.Node{function(stays, "handler", "new.c")}, stays},
	} {
		t.Run(name, func(t *testing.T) {
			prior := NewFnValuePrior()
			prior.AddFile("setup.c", []*graph.Node{function(setup, "setup", "setup.c")},
				map[string][]*graph.Edge{setup: {row(placeholder, fnValueCandidateVia, 2), row(gone, fnValueRegistrationVia, 2)}})
			g := graph.New()
			g.AddBatch(append(tc.nodes, function(setup, "setup", "setup.c")), []*graph.Edge{row(placeholder, fnValueCandidateVia, 3)})
			require.Equal(t, 1, ResolveFnValueCallbacksForFiles(g, []string{"setup.c"}, prior))
			in := g.GetInEdges(tc.want)
			require.Len(t, in, 1)
			require.True(t, isFnValueRegistration(in[0]))
		})
	}
}

// A use the type check had linked to a field, a type or a constant is no
// function value: a save must not link it to a method that shares the name.
func TestFnValuePriorLeavesUsesOfFieldsAndTypesAlone(t *testing.T) {
	const (
		file   = "serve.go"
		serve  = file + "::serve"
		method = "limit.go::Limit.StatusCode"
	)
	use := func(to string, line int) *graph.Edge {
		return &graph.Edge{
			From: serve, To: to, Kind: graph.EdgeReferences, FilePath: file, Line: line,
			Meta: map[string]any{"via": fnValueCandidateVia, metaFnValueName: "StatusCode", "fn_value_ungated": true},
		}
	}
	for _, tc := range []struct {
		name, target string
		kind         graph.NodeKind
	}{
		{"field_of_a_dependency", "ext::go:net/http::Response.StatusCode", graph.KindField},
		{"field_of_the_repository", "answer.go::Answer.StatusCode", graph.KindField},
		{"type", "codes.go::StatusCode", graph.KindType},
		{"constant", "codes.go::StatusCode", graph.KindConstant},
		{"no_longer_there", "answer.go::Answer.StatusCode", ""},
	} {
		for _, own := range []bool{true, false} {
			name := tc.name + "/placeholder_linked"
			if !own {
				name = tc.name + "/separate_link"
			}
			t.Run(name, func(t *testing.T) {
				caller := &graph.Node{ID: serve, Kind: graph.KindFunction, Name: "serve", FilePath: file}
				before := []*graph.Edge{use(tc.target, 3)}
				if !own {
					before = []*graph.Edge{
						use(graph.FnValuePlaceholderMarker+"StatusCode", 3),
						{From: serve, To: tc.target, Kind: graph.EdgeReferences, FilePath: file, Line: 3},
					}
				}
				prior := NewFnValuePrior()
				prior.AddFile(file, []*graph.Node{caller}, map[string][]*graph.Edge{serve: before})

				g := graph.New()
				nodes := []*graph.Node{caller, {ID: method, Kind: graph.KindMethod, Name: "StatusCode", FilePath: "limit.go"}}
				if tc.kind != "" {
					nodes = append(nodes, &graph.Node{ID: tc.target, Kind: tc.kind, Name: "StatusCode"})
				}
				g.AddBatch(nodes, []*graph.Edge{use(graph.FnValuePlaceholderMarker+"StatusCode", 5)})

				require.Zero(t, ResolveFnValueCallbacksForFiles(g, []string{file}, prior))
				require.Empty(t, g.GetInEdges(method))
			})
		}
	}
}
