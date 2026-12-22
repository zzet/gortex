package storetest

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// testDeadCodeOwnBindings checks every dead-code candidate path a backend
// implements: a member_of edge from one of a function's or method's own
// bindings ("<id>#...": a local, a closure, a type parameter) is no use of it.
//
// Given T with an unexported method dead that declares a local, a function
// lonely with a local, closure and type parameter, a method called with a
// local and a caller, and a function listed attached from listedx#local:y
// (another symbol's binding, which shares listed's ID as a plain prefix),
// when candidates are read with the analyzer's allowlist or with any edge
// counting, then dead, lonely and caller are candidates, called is not (a real
// call), T is not (its methods are member_of T) and listed is not.
func testDeadCodeOwnBindings(t *testing.T, factory Factory) {
	s := factory(t)
	const (
		typ      = "a/own.go::T"
		dead     = "a/own.go::T.dead"
		called   = "a/own.go::T.called"
		caller   = "a/own.go::caller"
		lonely   = "a/own.go::lonely"
		listed   = "a/own.go::listed"
		trapFrom = "a/own.go::listedx#local:y"
	)
	node := func(id string, kind graph.NodeKind) *graph.Node {
		return &graph.Node{ID: id, Name: id, Kind: kind, FilePath: "a/own.go", RepoPrefix: "a", StartLine: 1, EndLine: 2, Language: "go"}
	}
	for _, n := range []*graph.Node{
		node(typ, graph.KindType), node(dead, graph.KindMethod), node(dead+"#local:v@+1", graph.KindLocal),
		node(called, graph.KindMethod), node(called+"#local:v@+1", graph.KindLocal), node(caller, graph.KindFunction),
		node(lonely, graph.KindFunction), node(lonely+"#local:x@+1", graph.KindLocal),
		node(lonely+"#closure@+2", graph.KindClosure), node(lonely+"#tparam:T", graph.KindGenericParam),
		node(listed, graph.KindFunction), node(trapFrom, graph.KindLocal),
	} {
		s.AddNode(n)
	}
	for i, e := range []*graph.Edge{
		mkEdge(dead+"#local:v@+1", dead, graph.EdgeMemberOf),
		mkEdge(dead, typ, graph.EdgeMemberOf),
		mkEdge(called+"#local:v@+1", called, graph.EdgeMemberOf),
		mkEdge(called, typ, graph.EdgeMemberOf),
		mkEdge(caller, called, graph.EdgeCalls),
		mkEdge(lonely+"#local:x@+1", lonely, graph.EdgeMemberOf),
		mkEdge(lonely+"#closure@+2", lonely, graph.EdgeMemberOf),
		mkEdge(lonely+"#tparam:T", lonely, graph.EdgeMemberOf),
		mkEdge(trapFrom, listed, graph.EdgeMemberOf),
	} {
		e.Line = i + 1
		s.AddEdge(e)
	}

	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType}
	want := []string{caller, dead, lonely}
	slices.Sort(want)
	for name, incoming := range map[string]map[graph.NodeKind][]graph.EdgeKind{
		// analysis.incomingUsageKinds for these kinds.
		"allowlist": {
			graph.KindFunction: {graph.EdgeCalls, graph.EdgeReferences, graph.EdgeMemberOf, graph.EdgeInstantiates},
			graph.KindMethod:   {graph.EdgeCalls, graph.EdgeReferences, graph.EdgeMemberOf, graph.EdgeImplements, graph.EdgeInstantiates},
			graph.KindType:     {graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeMemberOf, graph.EdgeImplements, graph.EdgeExtends, graph.EdgeComposes, graph.EdgeTypedAs, graph.EdgeReturns},
		},
		"any_edge": {},
	} {
		paths := 0
		check := func(path string, got []*graph.Node) {
			t.Helper()
			paths++
			if ids := sortNodeIDs(got); !slices.Equal(ids, want) {
				t.Errorf("%s %s = %v, want %v", name, path, ids, want)
			}
		}
		if dc, ok := s.(graph.DeadCodeCandidator); ok {
			check("DeadCodeCandidates", dc.DeadCodeCandidates(kinds, incoming))
		}
		if scoped, ok := s.(graph.ScopedDeadCodeReader); ok {
			check("DeadCodeCandidatesInRepos(nil)", scoped.DeadCodeCandidatesInRepos(kinds, incoming, nil))
			check("DeadCodeCandidatesInRepos(a)", scoped.DeadCodeCandidatesInRepos(kinds, incoming, []string{"a"}))
		}
		if filtered, ok := s.(graph.FilteredScopedDeadCodeReader); ok {
			got, err := filtered.DeadCodeCandidatesInReposFiltered(kinds, incoming, nil, graph.OutlineEdgeFilter{})
			if err != nil {
				t.Fatal(err)
			}
			check("DeadCodeCandidatesInReposFiltered", got)
		}
		if scoped, ok := s.(graph.NodeScopedDeadCodeReader); ok {
			check("DeadCodeCandidatesInScope", scoped.DeadCodeCandidatesInScope(kinds, incoming, nil, graph.NodeScope{}, graph.DeadCodeCandidateExclusions{}))
		}
		if scoped, ok := s.(graph.FilteredNodeScopedDeadCodeReader); ok {
			got, err := scoped.DeadCodeCandidatesInScopeFiltered(kinds, incoming, []string{"a"}, graph.NodeScope{}, graph.OutlineEdgeFilter{}, graph.DeadCodeCandidateExclusions{})
			if err != nil {
				t.Fatal(err)
			}
			check("DeadCodeCandidatesInScopeFiltered", got)
		}
		if paths == 0 {
			t.Skip("backend implements no dead-code candidate path")
		}
	}
}
