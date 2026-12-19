package indexer

import "github.com/zzet/gortex/internal/graph"

func metadataRegressionNodes() []*graph.Node {
	return []*graph.Node{
		{ID: "sample.go", Kind: graph.KindFile, Name: "sample.go", FilePath: "sample.go"},
		{ID: "sample.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "sample.go"},
		{ID: "sample.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "sample.go"},
		{ID: "sample.go::Z", Kind: graph.KindFunction, Name: "Z", FilePath: "sample.go"},
	}
}
