package graph

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetRequestedEdgeSitesKeepsOnlyRequestedKeys(t *testing.T) {
	g := New()
	call := &Edge{From: "caller", To: "call", Line: 5, Kind: EdgeCalls}
	ref := &Edge{From: "caller", To: "ref", Line: 5, Kind: EdgeImports}
	g.AddBatch(nil, []*Edge{call, ref})

	exact := EdgeSite{From: "caller", Line: 5, Kind: EdgeCalls}
	any := EdgeSite{From: "caller", Line: 5}
	legacy := g.GetEdgeCandidates(nil, []EdgeSite{exact})
	require.Equal(t, []*Edge{call}, legacy.Site(exact.From, exact.Line, ""))

	got := g.GetRequestedEdgeSites([]EdgeSite{exact, exact})
	require.Equal(t, []*Edge{call}, got.Site(exact.From, exact.Line, exact.Kind))
	require.Empty(t, got.Site(exact.From, exact.Line, ""))

	got = g.GetRequestedEdgeSites([]EdgeSite{any})
	require.Equal(t, []*Edge{call, ref}, got.Site(any.From, any.Line, ""))
	require.Empty(t, got.Site(exact.From, exact.Line, exact.Kind))

	got = g.GetRequestedEdgeSites([]EdgeSite{any, exact})
	require.Equal(t, []*Edge{call, ref}, got.Site(any.From, any.Line, ""))
	require.Equal(t, []*Edge{call}, got.Site(exact.From, exact.Line, exact.Kind))
}

func BenchmarkGetRequestedEdgeSites(b *testing.B) {
	g := New()
	sites := make([]EdgeSite, 1024)
	for i := range sites {
		from := "caller-" + strconv.Itoa(i)
		sites[i] = EdgeSite{From: from, Line: 5, Kind: EdgeCalls}
		g.AddEdge(&Edge{From: from, To: "target", Kind: EdgeCalls, Line: 5})
	}
	b.Run("both-keys", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			g.GetEdgeCandidates(nil, sites)
		}
	})
	b.Run("requested-only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			g.GetRequestedEdgeSites(sites)
		}
	})
}
