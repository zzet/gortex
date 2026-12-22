package query

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A read that carries `guard_reverted` names a function or method the
// cross-package guard would not let it bind to. While it is unresolved, a
// dependency walk has lost a possible callee there, as it has at an unresolved
// call, and must say so on every route the walk can take.

const (
	revertSeed  = "r/a.go::Seed"
	revertChild = "r/b.go::Callee0"
)

// revertStore is a store that records which bulk read a walk used.
type revertStore interface {
	graph.Store
	usedRoute() string
}

type revertMemoryStore struct {
	*graph.Graph
	route string
}

func (s *revertMemoryStore) usedRoute() string { return s.route }

func (s *revertMemoryStore) BFS(seeds []string, dir graph.Direction, kinds []graph.EdgeKind, maxDepth, limit int) ([]graph.BFSHop, error) {
	s.route += "capability "
	return s.Graph.BFS(seeds, dir, kinds, maxDepth, limit)
}

type revertSQLiteStore struct {
	*store_sqlite.Store
	route string
}

func (s *revertSQLiteStore) usedRoute() string { return s.route }

func (s *revertSQLiteStore) BFSContext(ctx context.Context, seeds []string, dir graph.Direction, kinds []graph.EdgeKind, maxDepth, limit int) ([]graph.BFSHop, error) {
	s.route += "capability "
	return s.Store.BFSContext(ctx, seeds, dir, kinds, maxDepth, limit)
}

func (s *revertSQLiteStore) BFS(seeds []string, dir graph.Direction, kinds []graph.EdgeKind, maxDepth, limit int) ([]graph.BFSHop, error) {
	return s.BFSContext(context.Background(), seeds, dir, kinds, maxDepth, limit)
}

func (s *revertSQLiteStore) ExpandFrontier(ids []string, forward bool, kinds []graph.EdgeKind, limit int) []graph.FrontierHop {
	if s.route == "" {
		s.route = "expander "
	}
	return s.Store.ExpandFrontier(ids, forward, kinds, limit)
}

func (s *revertSQLiteStore) BFSAdmissionFilteredContext(ctx context.Context, request graph.BFSAdmissionRequest, filter graph.OutlineEdgeFilter) (graph.BFSAdmissionSnapshot, bool, error) {
	snapshot, handled, err := s.Store.BFSAdmissionFilteredContext(ctx, request, filter)
	if handled {
		s.route += "admission "
	}
	return snapshot, handled, err
}

func openRevertMemory(*testing.T) revertStore { return &revertMemoryStore{Graph: graph.New()} }

func openRevertSQLite(t *testing.T) revertStore {
	t.Helper()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "revert.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return &revertSQLiteStore{Store: s}
}

// revertRoutes are the ways a forward walk reads the graph: the options that
// select a route, the number of callees the seed needs for it, and the bulk
// read it makes, which is none for a walk node by node. A scoped walk goes node
// by node from a seed with few callees and takes a snapshot for a wider one.
var revertRoutes = []struct {
	name    string
	open    func(*testing.T) revertStore
	opts    QueryOptions
	callees int
	route   string
}{
	{"memory/capability", openRevertMemory, QueryOptions{}, 1, "capability "},
	{"memory/per node", openRevertMemory, QueryOptions{RepoAllow: map[string]bool{"r": true}}, 1, ""},
	{"sqlite/capability", openRevertSQLite, QueryOptions{}, 1, "capability "},
	{"sqlite/frontier expander", openRevertSQLite, QueryOptions{IncludeDispatch: true}, 1, "expander "},
	{"sqlite/per node", openRevertSQLite, QueryOptions{RepoAllow: map[string]bool{"r": true}}, 1, ""},
	{"sqlite/per node, unscoped", openRevertSQLite, QueryOptions{ExcludeTests: true}, 1, ""},
	{"sqlite/admission snapshot", openRevertSQLite, QueryOptions{RepoAllow: map[string]bool{"r": true}}, bfsAdmissionMinFanout, "admission "},
}

func addRevertFunction(g graph.Store, id string) {
	file, name, _ := strings.Cut(id, "::")
	g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: file, Language: "go", RepoPrefix: "r"})
}

func addRevertEdge(g graph.Store, from, to string, kind graph.EdgeKind, line int) {
	file, _, _ := strings.Cut(from, "::")
	g.AddEdge(&graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: line, Origin: graph.OriginASTResolved, Confidence: 0.9})
}

func addRevertedRead(g graph.Store, from, to string, line int) {
	file, _, _ := strings.Cut(from, "::")
	g.AddEdge(&graph.Edge{From: from, To: to, Kind: graph.EdgeReads, FilePath: file, Line: line, Meta: map[string]any{"guard_reverted": true}})
}

// addExternalCall adds a call from the seed out of the indexed code. The callee
// has a node, because the frontier expander leaves out a target without one.
func addExternalCall(g graph.Store, to string, line int) {
	g.AddNode(&graph.Node{ID: to, Kind: graph.KindFunction, Name: strings.TrimPrefix(to, "external::"), Language: "go"})
	addRevertEdge(g, revertSeed, to, graph.EdgeCalls, line)
}

// revertWalk is GetDependencies from the seed over one route.
type revertWalk func(depth, limit int) *SubGraph

// forEachRevertRoute runs test on every route, over a graph in which the seed
// calls Callee0, Callee1 and so on: the route's number of callees, or
// minCallees if that is more.
func forEachRevertRoute(t *testing.T, minCallees int, test func(t *testing.T, g graph.Store, callees int, walk revertWalk)) {
	for _, rt := range revertRoutes {
		t.Run(rt.name, func(t *testing.T) {
			g := rt.open(t)
			callees := max(rt.callees, minCallees)
			addRevertFunction(g, revertSeed)
			for i := range callees {
				callee := fmt.Sprintf("r/b.go::Callee%d", i)
				addRevertFunction(g, callee)
				addRevertEdge(g, revertSeed, callee, graph.EdgeCalls, 101+i)
			}
			walk := func(depth, limit int) *SubGraph {
				opts := rt.opts
				opts.Depth, opts.Limit = depth, limit
				return NewEngine(g).GetDependencies(revertSeed, opts)
			}
			require.Len(t, walk(1, 50).Nodes, 1+callees)
			require.Equal(t, rt.route, g.usedRoute(), "the walk took another route than this case is about")
			test(t, g, callees, walk)
		})
	}
}

func TestGetDependencies_GuardRevertedReadIsABoundary(t *testing.T) {
	boundary := func(from, target string) graph.EpistemicBoundary {
		return graph.EpistemicBoundary{SeedID: from, Target: target, EdgeKind: "reads",
			Reason: graph.BoundaryDynamicDispatch, Direction: "callees"}
	}
	for _, tc := range []struct {
		depth int
		want  []graph.EpistemicBoundary
	}{
		// At depth 1 the walk reaches the callee but does not expand it.
		{1, []graph.EpistemicBoundary{boundary(revertSeed, "*.Handle")}},
		{2, []graph.EpistemicBoundary{boundary(revertSeed, "*.Handle"), boundary(revertChild, "Free")}},
	} {
		t.Run(fmt.Sprintf("depth %d", tc.depth), func(t *testing.T) {
			forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
				addRevertedRead(g, revertSeed, "unresolved::*.Handle", 10)
				addRevertedRead(g, revertChild, "r::unresolved::Free", 11)
				addRevertEdge(g, revertSeed, "unresolved::limit", graph.EdgeReads, 12)

				sg := walk(tc.depth, 50)
				assert.ElementsMatch(t, tc.want, sg.Boundaries)
				assert.True(t, sg.LowerBound, "a possible callee is missing from the walk")
			})
		})
	}
}

// A read that is not reverted, and a reverted read that found a target such as
// a parameter, hide no callee.
func TestGetDependencies_OtherReadsAreNoBoundary(t *testing.T) {
	forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
		addRevertEdge(g, revertSeed, "unresolved::limit", graph.EdgeReads, 10)
		param := revertSeed + "#param:Free"
		g.AddNode(&graph.Node{ID: param, Kind: graph.KindParam, Name: "Free", FilePath: "r/a.go", Language: "go", RepoPrefix: "r"})
		addRevertedRead(g, revertSeed, param, 11)

		sg := walk(2, 50)
		assert.Empty(t, sg.Boundaries)
		assert.False(t, sg.LowerBound)
	})
}

// A walk that does not follow references, or that runs backwards, loses
// nothing at a reverted read.
func TestOtherWalksReportNoBoundaryAtAGuardRevertedRead(t *testing.T) {
	for name, run := range map[string]func(*Engine, string, QueryOptions) *SubGraph{
		"get_call_chain": (*Engine).GetCallChain,
		"get_dependents": (*Engine).GetDependents,
		"get_callers":    (*Engine).GetCallers,
	} {
		for _, rt := range revertRoutes {
			t.Run(name+"/"+rt.name, func(t *testing.T) {
				g := rt.open(t)
				addRevertFunction(g, revertSeed)
				addRevertedRead(g, revertSeed, "unresolved::Free", 10)
				for i := range rt.callees {
					peer := fmt.Sprintf("r/b.go::Callee%d", i)
					addRevertFunction(g, peer)
					addRevertEdge(g, revertSeed, peer, graph.EdgeCalls, 101+i)
					addRevertEdge(g, peer, revertSeed, graph.EdgeCalls, 101+i)
					addRevertedRead(g, peer, "unresolved::Free", 10)
				}

				opts := rt.opts
				opts.Depth, opts.Limit = 2, 50
				sg := run(NewEngine(g), revertSeed, opts)
				require.Equal(t, rt.route, g.usedRoute(), "the walk took another route than this case is about")
				require.Len(t, sg.Nodes, 1+rt.callees)
				assert.Empty(t, sg.Boundaries)
				assert.False(t, sg.LowerBound)
			})
		}
	}
}

func TestGetDependencies_GuardRevertedReadBoundaryIsListedOnce(t *testing.T) {
	forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
		addRevertedRead(g, revertSeed, "unresolved::Free", 10)
		addRevertEdge(g, revertSeed, "unresolved::Free", graph.EdgeCalls, 11)
		addRevertedRead(g, revertSeed, "unresolved::Free", 12)
		addRevertedRead(g, revertSeed, "unresolved::Handle", 13)
		addRevertedRead(g, revertSeed, "unresolved::Handle", 14)

		var targets []string
		for _, b := range walk(2, 50).Boundaries {
			targets = append(targets, b.Target)
		}
		assert.ElementsMatch(t, []string{"Free", "Handle"}, targets, "one source and target make one boundary")
	})
}

func TestGetDependencies_GuardRevertedReadsKeepTheBoundaryCap(t *testing.T) {
	forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
		addExternalCall(g, "external::call", 200)
		for i := range 60 {
			addRevertedRead(g, revertSeed, fmt.Sprintf("unresolved::Value%d", i), 201+i)
		}
		boundaries := walk(1, 200).Boundaries
		require.Len(t, boundaries, 50)
		assert.Equal(t, "calls", boundaries[0].EdgeKind, "the walk's own boundaries come first")
	})
}

// A call out of the indexed code hides no callee in it, so a list full of such
// calls says nothing about a missing one. A reverted read that no longer fits in
// the list still does.
func TestGetDependencies_GuardRevertedReadPastTheBoundaryCapIsALowerBound(t *testing.T) {
	forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
		for i := range 60 {
			addExternalCall(g, fmt.Sprintf("external::call%d", i), 201+i)
		}
		sg := walk(1, 200)
		require.Len(t, sg.Boundaries, 50)
		require.False(t, sg.LowerBound)

		addRevertedRead(g, revertSeed, "unresolved::Free", 10)
		sg = walk(1, 200)
		assert.Len(t, sg.Boundaries, 50)
		assert.True(t, sg.LowerBound, "a possible callee is missing from the walk")
	})
}

// An editor buffer replaces the file of the callee, and with it the read the
// store holds for that file.
func TestGetDependencies_GuardRevertedReadOfAnOverlaidFileIsABoundary(t *testing.T) {
	for backend, open := range map[string]func(*testing.T) revertStore{"memory": openRevertMemory, "sqlite": openRevertSQLite} {
		t.Run(backend, func(t *testing.T) {
			g := open(t)
			addRevertFunction(g, revertSeed)
			addRevertFunction(g, revertChild)
			addRevertEdge(g, revertSeed, revertChild, graph.EdgeCalls, 101)
			addRevertedRead(g, revertSeed, "unresolved::Free", 10)
			addRevertedRead(g, revertChild, "unresolved::Replaced", 11)

			layer := graph.NewOverlayLayer()
			layer.MarkFile("r/b.go", false)
			layer.AddNode("r/b.go", g.GetNode(revertChild))
			layer.AddEdge(&graph.Edge{From: revertChild, To: "unresolved::Typed", Kind: graph.EdgeReads, FilePath: "r/b.go", Line: 11,
				Meta: map[string]any{"guard_reverted": true}})

			sg := NewEngine(g).WithReader(graph.NewOverlaidView(g, layer)).GetDependencies(revertSeed, QueryOptions{Depth: 2, Limit: 50})
			var targets []string
			for _, b := range sg.Boundaries {
				targets = append(targets, b.Target)
			}
			assert.ElementsMatch(t, []string{"Free", "Typed"}, targets)
			assert.True(t, sg.LowerBound, "a possible callee is missing from the walk")
		})
	}
}

// revertCancelStore ends the request when the walk expands the callee.
type revertCancelStore struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (s *revertCancelStore) GetOutEdges(id string) []*graph.Edge {
	if id == revertChild {
		s.cancel()
	}
	return s.Graph.GetOutEdges(id)
}

// A cancelled walk answers nothing, so the reads of the nodes it did expand are
// no answer either.
func TestGetDependencies_CancelledWalkReportsNoGuardRevertedRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := &revertCancelStore{Graph: graph.New(), cancel: cancel}
	addRevertFunction(g, revertSeed)
	addRevertFunction(g, revertChild)
	addRevertEdge(g, revertSeed, revertChild, graph.EdgeCalls, 101)
	addRevertedRead(g, revertSeed, "unresolved::Free", 10)

	sg := NewEngine(g).GetDependencies(revertSeed, QueryOptions{Depth: 2, Limit: 50, Context: ctx, RepoAllow: map[string]bool{"r": true}})
	require.Error(t, ctx.Err(), "the walk was cancelled at the callee")
	assert.Empty(t, sg.Nodes)
	assert.Empty(t, sg.Boundaries)
	assert.False(t, sg.LowerBound)
}

// Finding the reverted reads must not turn reads into steps of the walk, nor
// let them use up its limit. The reads precede the calls in the file, so a walk
// that counted them would reach fewer callees.
func TestGetDependencies_ReadsDoNotChangeTheWalk(t *testing.T) {
	for _, limit := range []int{3, 50} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			forEachRevertRoute(t, 3, func(t *testing.T, g graph.Store, callees int, walk revertWalk) {
				for i := range 10 {
					addRevertedRead(g, revertSeed, fmt.Sprintf("unresolved::Value%d", i), 10+i)
					addRevertEdge(g, revertSeed, fmt.Sprintf("unresolved::limit%d", i), graph.EdgeReads, 20+i)
					value := fmt.Sprintf("r/c.go::Value%d", i)
					addRevertFunction(g, value)
					addRevertEdge(g, revertSeed, value, graph.EdgeReads, 30+i)
				}
				wantNodes, wantEdges := []string{revertSeed}, []string{}
				for i := range min(callees, limit-1) {
					callee := fmt.Sprintf("r/b.go::Callee%d", i)
					wantNodes = append(wantNodes, callee)
					wantEdges = append(wantEdges, "calls "+callee)
				}

				sg := walk(1, limit)
				gotNodes, gotEdges := []string{}, []string{}
				for _, n := range sg.Nodes {
					gotNodes = append(gotNodes, n.ID)
				}
				for _, e := range sg.Edges {
					gotEdges = append(gotEdges, string(e.Kind)+" "+e.To)
				}
				assert.Equal(t, wantNodes, gotNodes)
				assert.Equal(t, wantEdges, gotEdges)
				assert.Equal(t, len(wantNodes), sg.TotalNodes)
				assert.Equal(t, len(wantEdges), sg.TotalEdges)
				assert.Equal(t, callees >= limit, sg.Truncated)
			})
		})
	}
}
