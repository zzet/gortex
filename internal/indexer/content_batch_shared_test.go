package indexer

import "github.com/zzet/gortex/internal/graph"

func testContentNode(id, filePath, body string) *graph.Node {
	return &graph.Node{
		ID: id, Kind: graph.KindDoc, FilePath: filePath,
		Meta: map[string]any{"data_class": "content", "section_text": body},
	}
}
