package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type localizationDeclarationCall struct {
	file  string
	scope graph.LocalizationNodeScope
	limit int
}

type localizationDeclarationSpyReader struct {
	graph.Reader
	files     map[string][]*graph.Node
	totals    map[string]int
	fileCalls map[string]int
	calls     []localizationDeclarationCall
	err       error
}

func (reader *localizationDeclarationSpyReader) GetFileNodes(string) []*graph.Node {
	panic("localization declarations must never use the legacy full-row reader")
}

func (reader *localizationDeclarationSpyReader) FindFileNodesBounded(
	_ context.Context,
	file string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	if reader.fileCalls == nil {
		reader.fileCalls = make(map[string]int)
	}
	reader.fileCalls[file]++
	reader.calls = append(reader.calls, localizationDeclarationCall{file: file, scope: scope, limit: limit})
	if reader.err != nil {
		return graph.BoundedNodeProjection{}, reader.err
	}

	admitted := make([]*graph.Node, 0, min(len(reader.files[file]), limit))
	for _, node := range reader.files[file] {
		if scope.Allows(node) {
			admitted = append(admitted, node)
		}
	}
	total := len(admitted)
	if configured, ok := reader.totals[file]; ok {
		total = configured
	}
	truncated := total > limit
	observed := total
	if observed > limit+1 {
		observed = limit + 1
	}
	if len(admitted) > limit {
		admitted = admitted[:limit]
	}
	return graph.BoundedNodeProjection{Nodes: admitted, Total: observed, Truncated: truncated}, nil
}

func newLocalizationDeclarationTestCache(reader graph.Reader) *localizationFileDeclarationCache {
	return newLocalizationFileDeclarationCache(
		context.Background(), reader, graph.LocalizationNodeScope{},
	)
}
