package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Neutral persist-middleware shape: several members of one options type rank
// above the type itself; folding promotes the owner ahead of its first
// member without evicting anything.
func newOwnerFoldFixture(t *testing.T) (*Server, *graph.Graph) {
	t.Helper()
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repo/mw/persist.ts::PersistOptions", Kind: graph.KindType, Name: "PersistOptions", FilePath: "repo/mw/persist.ts", Language: "typescript"},
		{ID: "repo/mw/persist.ts::PersistOptions.serialize", Kind: graph.KindMethod, Name: "serialize", FilePath: "repo/mw/persist.ts", Language: "typescript"},
		{ID: "repo/mw/persist.ts::PersistOptions.hydrate", Kind: graph.KindMethod, Name: "hydrate", FilePath: "repo/mw/persist.ts", Language: "typescript"},
		{ID: "repo/mw/other.ts::unrelated", Kind: graph.KindFunction, Name: "unrelated", FilePath: "repo/mw/other.ts", Language: "typescript"},
	}, []*graph.Edge{
		{From: "repo/mw/persist.ts::PersistOptions.serialize", To: "repo/mw/persist.ts::PersistOptions", Kind: graph.EdgeMemberOf},
		{From: "repo/mw/persist.ts::PersistOptions.hydrate", To: "repo/mw/persist.ts::PersistOptions", Kind: graph.EdgeMemberOf},
	})
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil), g
}
