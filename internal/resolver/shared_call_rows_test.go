package resolver

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Two calls of one line share a row when the guess for one is the function that
// the other names. The guard takes such a guess back only from a row of its own,
// whichever of the two is written first. The row keeps the origin of the other
// call: answers hide a link that rests on a name only.
func TestGuardLeavesARowThatAnotherCallHolds(t *testing.T) {
	const (
		caller = "pkg/a/a.go::Caller"
		target = "pkg/b/b.go::Target"
	)
	call := func(to string, line int) *graph.Edge {
		return &graph.Edge{From: caller, To: to, Kind: graph.EdgeCalls, FilePath: "pkg/a/a.go", Line: line}
	}
	guess := func() *graph.Edge { return call("unresolved::Target", 5) }
	member := func() *graph.Edge { return call("unresolved::*.Target", 5) }
	named := func() *graph.Edge { return call("unresolved::extern::example.org/pkg/b::Target", 5) }
	checked := func() *graph.Edge {
		edge := call(target, 5)
		edge.Origin, edge.Confidence = graph.OriginASTResolved, 0.9
		return edge
	}
	own := func(edge *graph.Edge) *graph.Edge {
		copied := *edge
		copied.Meta = maps.Clone(edge.Meta)
		return &copied
	}
	all := func(r *Resolver) { r.ResolveAll() }
	save := func(file string) func(r *Resolver) {
		return func(r *Resolver) { r.ResolveFilesAndIncoming([]string{file}) }
	}
	for backend, open := range map[string]func(*testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": openIdentitySQLite,
	} {
		for order, edges := range map[string][]*graph.Edge{
			"named call first":           {named(), guess()},
			"guess first":                {guess(), named()},
			"guess of a member first":    {member(), named()},
			"linked before":              {checked(), guess()},
			"linked before, no origin":   {call(target, 5), member()},
			"came back, then the guess":  {restubbedCall(caller, "pkg/a/a.go", 5, "Target", target, "", 0), member()},
			"the guess, then came back":  {member(), restubbedCall(caller, "pkg/a/a.go", 5, "Target", target, "", 0)},
			"two guesses":                {guess(), member()},
			"guess in its row":           {guess()},
			"guess of a member, its row": {member()},
			"named in its row":           {named()},
			"named on the next line":     {guess(), call("unresolved::extern::example.org/pkg/b::Target", 6)},
		} {
			for scope, resolve := range map[string]func(r *Resolver){
				"whole": all, "caller saved": save("pkg/a/a.go"), "function saved": save("pkg/b/b.go"), "name declared elsewhere": save("pkg/d/d.go"),
			} {
				t.Run(backend+"/"+order+"/"+scope, func(t *testing.T) {
					g := open(t)
					guardFixture(t, g, own(edges[0]))
					g.AddBatch([]*graph.Node{
						{ID: "pkg/d/d.go", Kind: graph.KindFile, Name: "d.go", FilePath: "pkg/d/d.go", Language: "go"},
						{ID: "pkg/d/d.go::Target", Kind: graph.KindType, Name: "Target", FilePath: "pkg/d/d.go", Language: "go"},
					}, nil)
					for _, edge := range edges[1:] {
						g.AddBatch(nil, []*graph.Edge{own(edge)})
					}
					resolve(scopedResolver(t, g))
					linked := map[int]*graph.Edge{}
					for _, edge := range g.GetOutEdges(caller) {
						if edge.Kind == graph.EdgeCalls && edge.To == target {
							linked[edge.Line] = edge
						}
					}
					switch order {
					case "two guesses", "guess in its row", "guess of a member, its row":
						assert.Empty(t, linked)
					case "named in its row", "named call first", "guess first", "guess of a member first":
						if scope != "whole" && scope != "caller saved" {
							return // Such a save does not resolve the named call.
						}
						fallthrough
					case "linked before", "linked before, no origin":
						require.Contains(t, linked, 5)
						assert.NotEqual(t, graph.OriginTextMatched, linked[5].Origin)
					case "came back, then the guess", "the guess, then came back":
						if scope == "function saved" {
							require.Contains(t, linked, 5)
						}
					case "named on the next line":
						assert.NotContains(t, linked, 5)
					}
				})
			}
		}
	}
}

// Only the links of one row trade places. The rest of a write keeps its order.
func TestNamedCallsFirstMovesOnlyTheLinksOfOneRow(t *testing.T) {
	const (
		guess  = "unresolved::Target"
		member = "unresolved::*.Target"
		named  = "unresolved::extern::example.org/pkg/b::Target"
	)
	move := func(oldTo string, line int) graph.EdgeReindex {
		return graph.EdgeReindex{OldTo: oldTo, Edge: &graph.Edge{
			From: "pkg/a/a.go::Caller", To: "pkg/b/b.go::Target", Kind: graph.EdgeCalls, FilePath: "pkg/a/a.go", Line: line,
		}}
	}
	argument := move(guess, 5)
	argument.Edge.Kind = graph.EdgeArgOf
	many := make([]graph.EdgeReindex, 40)
	swapped := make([]int, len(many))
	for i := range many {
		many[i], swapped[i] = move(guess, i+1), i
	}
	many[30] = move(named, many[11].Edge.Line)
	swapped[11], swapped[30] = 30, 11
	for name, c := range map[string]struct {
		batch []graph.EdgeReindex
		want  []int // the earlier places, in the new order
	}{
		"guess, named":                {[]graph.EdgeReindex{move(guess, 5), move(named, 5)}, []int{1, 0}},
		"named, guess":                {[]graph.EdgeReindex{move(named, 5), move(guess, 5)}, []int{0, 1}},
		"two guesses, named":          {[]graph.EdgeReindex{move(guess, 5), move(member, 5), move(named, 5)}, []int{2, 1, 0}},
		"guess, named, named":         {[]graph.EdgeReindex{move(guess, 5), move(named, 5), move(named, 5)}, []int{1, 2, 0}},
		"named, guess, named":         {[]graph.EdgeReindex{move(named, 5), move(guess, 5), move(named, 5)}, []int{0, 2, 1}},
		"another line, kind, nothing": {[]graph.EdgeReindex{argument, move(guess, 6), {}, move(named, 5)}, []int{0, 1, 2, 3}},
		"many guesses, one row":       {many, swapped},
	} {
		t.Run(name, func(t *testing.T) {
			var want []graph.EdgeReindex
			for _, place := range c.want {
				want = append(want, c.batch[place])
			}
			namedCallsFirst(c.batch)
			require.Len(t, c.batch, len(want))
			for i := range want {
				assert.Same(t, want[i].Edge, c.batch[i].Edge, "place %d", i)
			}
		})
	}
}

// A write of the guard that is refused is repeated by the next pass. It takes
// back the same guesses then, and no others.
func TestRepeatedGuardWriteLeavesARowThatAnotherCallHolds(t *testing.T) {
	const (
		caller = "pkg/a/a.go::Caller"
		target = "pkg/b/b.go::Target"
	)
	for scope, resolve := range map[string]func(r *Resolver){
		"whole":        func(r *Resolver) { r.ResolveAll() },
		"caller saved": func(r *Resolver) { r.ResolveFilesAndIncoming([]string{"pkg/a/a.go"}) },
	} {
		t.Run(scope, func(t *testing.T) {
			store := openRefusingReindexStore(t)
			store.refuseFunc = refuseOnceMatching(batchHasGuardRevert(caller))
			guardFixture(t, store, &graph.Edge{From: caller, To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: "pkg/a/a.go", Line: 5})
			store.AddBatch(nil, []*graph.Edge{
				{From: caller, To: "unresolved::extern::example.org/pkg/b::Target", Kind: graph.EdgeCalls, FilePath: "pkg/a/a.go", Line: 5},
				{From: caller, To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: "pkg/a/a.go", Line: 7},
			})
			r := scopedResolver(t, store)
			resolve(r)
			require.Equal(t, 1, store.refused)
			resolve(r)
			var lines []int
			for _, edge := range store.GetOutEdges(caller) {
				if edge.Kind == graph.EdgeCalls && edge.To == target {
					lines = append(lines, edge.Line)
				}
			}
			assert.Equal(t, []int{5}, lines, "the guess on line 7 is taken back, the call on line 5 stays")
		})
	}
}
