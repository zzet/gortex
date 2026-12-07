package graph

import (
	"strconv"
	"testing"
)

func TestFindEdgesByIdentitiesUsesCompleteLogicalKeyAndCurrentPayload(t *testing.T) {
	store := New()
	first := &Edge{
		From: "repo:a", To: "repo:b", Kind: EdgeCalls,
		FilePath: "repo/a.go", Line: 17,
		Confidence: 0.4, Origin: "parser", Meta: map[string]any{"version": "old"},
	}
	sameSite := &Edge{
		From: "repo:a", To: "repo:c", Kind: EdgeCalls,
		FilePath: "repo/a.go", Line: 17,
		Confidence: 0.8, Origin: "lsp", Meta: map[string]any{"version": "other"},
	}
	store.AddEdge(first)
	store.AddEdge(sameSite)

	firstKey := EdgeIdentityFor(first)
	sameSiteKey := EdgeIdentityFor(sameSite)
	found := store.FindEdgesByIdentities([]EdgeIdentity{sameSiteKey, sameSiteKey})
	if len(found) != 1 {
		t.Fatalf("exact lookup returned %d edges, want 1", len(found))
	}
	if found[sameSiteKey] != sameSite {
		t.Fatalf("exact lookup returned wrong same-site edge: %#v", found[sameSiteKey])
	}
	if found[firstKey] != nil {
		t.Fatalf("exact lookup leaked unrequested same-site edge: %#v", found[firstKey])
	}

	if !store.RemoveEdge(first.From, first.To, first.Kind) {
		t.Fatal("RemoveEdge did not remove old payload")
	}
	replacement := &Edge{
		From: first.From, To: first.To, Kind: first.Kind,
		FilePath: first.FilePath, Line: first.Line,
		Confidence: 0.95, ConfidenceLabel: "high", Origin: "watcher",
		Tier: "confirmed", CrossRepo: true, Meta: map[string]any{"version": "new"},
	}
	store.AddEdge(replacement)

	found = store.FindEdgesByIdentities([]EdgeIdentity{firstKey, sameSiteKey})
	if len(found) != 2 {
		t.Fatalf("exact lookup after replacement returned %d edges, want 2", len(found))
	}
	if found[firstKey] != replacement {
		t.Fatalf("exact lookup returned stale same-key payload: %#v", found[firstKey])
	}
	if got := found[firstKey].Meta["version"]; got != "new" {
		t.Fatalf("replacement metadata = %v, want new", got)
	}
}

func TestFindEdgesByIdentitiesRejectsWrongBucketPosition(t *testing.T) {
	g := New()
	edge := &Edge{From: "caller", To: "found", Kind: EdgeCalls}
	g.AddEdge(edge)
	present := EdgeIdentityFor(edge)
	missing := present
	missing.To = "missing"
	if got := g.FindEdgesByIdentities([]EdgeIdentity{missing, present, missing}); len(got) != 1 || got[present] != edge {
		t.Fatalf("lookup with duplicate misses returned %#v", got)
	}

	// Simulate a hash hit at the wrong position. An exact identity lookup
	// must not report it even when the index points at a valid edge.
	s := g.shardFor(edge.From)
	s.outEdgeIdx[edge.From][hashEdgeKey(edgeKey(missing))] = 0
	if got := g.FindEdgesByIdentities([]EdgeIdentity{missing, present, missing}); len(got) != 1 || got[present] != edge {
		t.Fatalf("lookup with wrong bucket position returned %#v", got)
	}
}

func BenchmarkFindEdgesByIdentities(b *testing.B) {
	for _, n := range []int{1, 64, 1024} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			g := New()
			keys := make([]EdgeIdentity, 0, n)
			for i := 0; i < n; i++ {
				e := &Edge{From: "caller-" + strconv.Itoa(i), To: "target", Kind: EdgeCalls}
				g.AddEdge(e)
				keys = append(keys, EdgeIdentityFor(e))
			}
			b.ReportAllocs()
			for b.Loop() {
				if got := g.FindEdgesByIdentities(keys); len(got) != n {
					b.Fatalf("got %d edges, want %d", len(got), n)
				}
			}
		})
	}
}
