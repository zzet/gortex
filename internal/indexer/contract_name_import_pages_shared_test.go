package indexer

import "github.com/zzet/gortex/internal/graph"

func namePageNode(id string) *graph.Node {
	return &graph.Node{ID: "a/" + id, Name: "Match", Kind: graph.KindFunction, RepoPrefix: "a", FilePath: "a/f.go", Meta: map[string]any{"doc": id}}
}
