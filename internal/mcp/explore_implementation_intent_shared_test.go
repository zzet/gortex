package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Neutral fixture: Storage.load is declared by an interface and implemented
// by DiskStorage and CloudStorage in separate files.
func newStorageFixtureServer(t *testing.T) (*Server, *graph.Graph) {
	t.Helper()
	g := graph.New()
	nodes := []*graph.Node{
		{ID: "repo/storage/storage.go::Storage", Kind: graph.KindInterface, Name: "Storage", FilePath: "repo/storage/storage.go", Language: "go"},
		{ID: "repo/storage/storage.go::Storage.load", Kind: graph.KindMethod, Name: "load", FilePath: "repo/storage/storage.go", Language: "go"},
		{ID: "repo/storage/disk.go::DiskStorage", Kind: graph.KindType, Name: "DiskStorage", FilePath: "repo/storage/disk.go", Language: "go"},
		{ID: "repo/storage/disk.go::DiskStorage.load", Kind: graph.KindMethod, Name: "load", FilePath: "repo/storage/disk.go", Language: "go"},
		{ID: "repo/storage/cloud.go::CloudStorage", Kind: graph.KindType, Name: "CloudStorage", FilePath: "repo/storage/cloud.go", Language: "go"},
		{ID: "repo/storage/cloud.go::CloudStorage.load", Kind: graph.KindMethod, Name: "load", FilePath: "repo/storage/cloud.go", Language: "go"},
	}
	edges := []*graph.Edge{
		{From: "repo/storage/storage.go::Storage.load", To: "repo/storage/storage.go::Storage", Kind: graph.EdgeMemberOf},
		{From: "repo/storage/disk.go::DiskStorage", To: "repo/storage/storage.go::Storage", Kind: graph.EdgeImplements},
		{From: "repo/storage/cloud.go::CloudStorage", To: "repo/storage/storage.go::Storage", Kind: graph.EdgeImplements},
		{From: "repo/storage/disk.go::DiskStorage.load", To: "repo/storage/disk.go::DiskStorage", Kind: graph.EdgeMemberOf},
		{From: "repo/storage/cloud.go::CloudStorage.load", To: "repo/storage/cloud.go::CloudStorage", Kind: graph.EdgeMemberOf},
	}
	g.AddBatch(nodes, edges)
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil), g
}
