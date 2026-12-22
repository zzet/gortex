//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

func TestInstallCommunitiesForTestRespectsGraphFreshness(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkg/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "pkg/a.go"})
	s := &Server{graph: g}
	fixture := &analysis.CommunityResult{NodeToComm: map[string]string{"pkg/a.go::A": "c1"}}
	installCommunitiesForTest(s, fixture)

	if got := s.getCommunities(); got != fixture {
		t.Fatalf("current fixture = %p, want %p", got, fixture)
	}

	g.AddNode(&graph.Node{ID: "pkg/b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "pkg/b.go"})
	if got := s.getCommunities(); got != nil {
		t.Fatalf("stale fixture survived graph mutation: %#v", got)
	}
}
