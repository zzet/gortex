package resolver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type fakeProber struct {
	hit      bool
	decl     RemoteDecl
	calls    int
	lastName string
	lastHint string
}

func (f *fakeProber) ProbeDeclaration(_ context.Context, name, importHint string) (RemoteDecl, bool) {
	f.calls++
	f.lastName = name
	f.lastHint = importHint
	if !f.hit {
		return RemoteDecl{}, false
	}
	return f.decl, true
}

// stitchFixture builds a graph with a caller whose unresolved call to
// `Helper` has no local target. withImport controls whether the caller
// file carries an import edge (the evidence hint).
func stitchFixture(withImport bool) (*graph.Graph, *graph.Edge) {
	g := graph.New()
	return g, addStitchCaller(g, withImport)
}

func addStitchCaller(g graph.Store, withImport bool) *graph.Edge {
	g.AddNode(&graph.Node{
		ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA",
	})
	if withImport {
		wireImport(g, "repoA/pkg/a.go", "extmod", "extmod/mod.go")
	}
	edge := &graph.Edge{
		From: "repoA/pkg/a.go::Caller", To: "unresolved::Helper",
		Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 5,
	}
	g.AddEdge(edge)
	return edge
}

func hitDecl() RemoteDecl {
	return RemoteDecl{
		Slug: "remoteB", RemoteID: "rb/lib/c.go::Helper", Kind: graph.KindFunction,
		RepoPrefix: "rb", WorkspaceID: "wsB", File: "rb/lib/c.go", Line: 12,
	}
}

// (a) bare name + no import hint -> the evidence gate blocks the probe.
func TestStitch_NoImportHint_NeverProbes(t *testing.T) {
	g, edge := stitchFixture(false)
	cr := NewCrossRepo(g)
	p := &fakeProber{hit: true, decl: hitDecl()}
	cr.EnableRemoteStitch(p, 100)
	cr.ResolveAll()

	if p.calls != 0 {
		t.Errorf("with no import hint the prober must NOT be called; calls=%d", p.calls)
	}
	if edge.To != "unresolved::Helper" {
		t.Errorf("edge must stay unresolved; got %q", edge.To)
	}
}

// (b) import hint + remote miss -> probed, but no mint.
func TestStitch_ImportHint_RemoteMiss_NoMint(t *testing.T) {
	g, edge := stitchFixture(true)
	cr := NewCrossRepo(g)
	p := &fakeProber{hit: false}
	cr.EnableRemoteStitch(p, 100)
	cr.ResolveAll()

	if p.calls == 0 {
		t.Error("with an import hint the prober should be consulted")
	}
	if p.lastHint == "" {
		t.Error("the prober must receive a non-empty import hint")
	}
	if edge.To != "unresolved::Helper" {
		t.Errorf("a remote miss must not mint; edge.To=%q", edge.To)
	}
}

// (c) import hint + remote hit -> proxy minted, edge rewritten with honest
// provenance.
func TestStitch_ImportHint_RemoteHit_Mints(t *testing.T) {
	g, edge := stitchFixture(true)
	cr := NewCrossRepo(g)
	p := &fakeProber{hit: true, decl: hitDecl()}
	cr.EnableRemoteStitch(p, 100)
	stats := cr.ResolveAll()
	require.Equal(t, 1, stats.CrossRepoEdges)
	require.Zero(t, stats.Unresolved)
	require.True(t, stats.Mutated())

	pid := graph.ProxyNodeID("remoteB", "rb/lib/c.go::Helper")
	if edge.To != pid {
		t.Fatalf("edge should point at the proxy %q; got %q", pid, edge.To)
	}
	if edge.Origin != graph.OriginTextMatched {
		t.Errorf("stitched edge must be honest (text_matched), got %q", edge.Origin)
	}
	if !edge.CrossRepo {
		t.Error("stitched edge must be marked CrossRepo")
	}
	n := g.GetNode(pid)
	if n == nil || !graph.IsProxyNode(n) {
		t.Fatalf("proxy node should exist and be IsProxyNode; got %+v", n)
	}
	if n.Origin != "remote:remoteB" || !n.Stub {
		t.Errorf("proxy node fields wrong: %+v", n)
	}
}

func TestStitch_DiscardedProxyStaysUnresolved(t *testing.T) {
	checkUnresolvedSQLiteCall(t, &fakeProber{hit: true, decl: hitDecl()})
}

func TestStitch_SQLiteRemoteMiss(t *testing.T) {
	checkUnresolvedSQLiteCall(t, &fakeProber{})
}

func checkUnresolvedSQLiteCall(t *testing.T, p *fakeProber) {
	t.Helper()
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	g := newCrossRepoCandidateStore(t, "sqlite").Store
	caller := addStitchCaller(g, true)
	cr := NewCrossRepo(g)
	cr.EnableRemoteStitch(p, 100)

	stats, err := cr.ResolveAllContext(context.Background())
	require.NoError(t, err)
	require.Positive(t, p.calls)
	edges := g.GetOutEdges(caller.From)
	require.Len(t, edges, 1)
	require.Equal(t, "unresolved::Helper", edges[0].To)
	require.Zero(t, stats.CrossRepoEdges)
	require.Equal(t, 1, stats.Unresolved)
	require.False(t, stats.Mutated())
}

func TestStitch_DiscardedProxyDoesNotHideParkedLinkWrite(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1024")
	g := newCrossRepoCandidateStore(t, "sqlite").Store
	caller := addStitchCaller(g, true)
	// The old target is gone. Writing the link back by name is a mutation
	// even though neither call resolves.
	parked := &graph.Edge{
		From: caller.From, To: "repoB/pkg/gone.go::Gone", CrossRepo: true,
		Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 6,
	}
	graph.ParkReplacedTarget(parked, "unresolved::Gone")
	g.AddEdge(parked)
	p := &fakeProber{hit: true, decl: hitDecl()}
	cr := NewCrossRepo(g)
	cr.EnableRemoteStitch(p, 100)

	stats, err := cr.ResolveAllContext(context.Background())
	require.NoError(t, err)
	require.Equal(t, "Helper", p.lastName)
	targets := make(map[int]string)
	for _, edge := range g.GetOutEdges(caller.From) {
		targets[edge.Line] = edge.To
	}
	require.Equal(t, "unresolved::Helper", targets[caller.Line])
	require.Equal(t, "unresolved::Gone", targets[parked.Line])
	require.Zero(t, stats.Resolved)
	require.Zero(t, stats.CrossRepoEdges)
	require.Equal(t, 2, stats.Unresolved)
	require.True(t, stats.Mutated())
}

// (d) budget exceeded -> mint refused, edge stays unresolved.
func TestStitch_BudgetExceeded_Refuses(t *testing.T) {
	g, edge := stitchFixture(true)
	// Pre-seed one proxy node so a budget of 1 is already full.
	g.AddNode(&graph.Node{
		ID: graph.ProxyNodeID("other", "o/z.go::Zzz"), Kind: graph.KindFunction,
		Name: "Zzz", Origin: "remote:other", Stub: true,
	})
	cr := NewCrossRepo(g)
	p := &fakeProber{hit: true, decl: hitDecl()}
	cr.EnableRemoteStitch(p, 1)
	cr.ResolveAll()

	if edge.To != "unresolved::Helper" {
		t.Errorf("over budget, the mint must be refused; edge.To=%q", edge.To)
	}
	if g.GetNode(graph.ProxyNodeID("remoteB", "rb/lib/c.go::Helper")) != nil {
		t.Error("no new proxy node should be minted over budget")
	}
}
