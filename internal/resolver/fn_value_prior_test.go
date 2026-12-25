package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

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

// The record of two saves with one gate run is the first one's for its files
// and the second one's for a file that only the second read.
func TestFnValuePriorOfTwoSaves(t *testing.T) {
	of := func(target string, files ...string) *FnValuePrior {
		p := NewFnValuePrior()
		for _, file := range files {
			use := func(to, via string) *graph.Edge {
				return &graph.Edge{From: file + "::f", To: to, Kind: graph.EdgeReferences, FilePath: file, Line: 3, Meta: map[string]any{"via": via, metaFnValueName: "h"}}
			}
			p.AddFile(file, []*graph.Node{{ID: file + "::f", Kind: graph.KindFunction, Name: "f"}}, map[string][]*graph.Edge{file + "::f": {
				use(graph.FnValuePlaceholderMarker+"h", fnValueCandidateVia), use(target, fnValueRegistrationVia),
			}})
		}
		return p
	}
	targets := func(p *FnValuePrior, file string) (out []string) {
		candidate := &graph.Edge{From: file + "::f", FilePath: file, Meta: map[string]any{}}
		regs, _ := p.reusable(candidate, "h", nil)
		for _, reg := range regs {
			out = append(out, reg.To)
		}
		return out
	}

	first := of("one", "a.go")
	both := first.FollowedBy(of("two", "b.go"))
	require.Equal(t, []string{"one"}, targets(both, "a.go"))
	require.Equal(t, []string{"two"}, targets(both, "b.go"))
	require.Equal(t, []string{"two"}, targets(both.FollowedBy(of("three", "b.go")), "b.go"))
	require.Nil(t, first.FollowedBy(of("three", "a.go", "b.go")))
	require.Nil(t, first.FollowedBy(nil))

	// A file whose rows stand needs no record, any other one does.
	require.NotNil(t, both.For([]string{"a.go", "b.go"}, nil))
	require.Nil(t, first.For([]string{"a.go", "b.go"}, nil))
	run := first.For([]string{"a.go", "b.go"}, []string{"b.go"})
	require.Equal(t, []string{"one"}, targets(run, "a.go"))
	require.Empty(t, targets(run, "b.go"))
	inKept := &graph.Edge{From: "b.go::f", FilePath: "b.go", Meta: map[string]any{}}
	_, ok := run.reusable(inKept, "h", nil)
	require.True(t, ok)
	_, ok = run.reusable(inKept, "h", map[string]struct{}{"h": {}})
	require.False(t, ok, "another file added or removed the name")
	require.Nil(t, (*FnValuePrior)(nil).For([]string{"a.go"}, nil))
}
