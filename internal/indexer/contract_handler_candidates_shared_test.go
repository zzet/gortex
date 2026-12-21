package indexer

import "github.com/zzet/gortex/internal/graph"

type handlerDeclarationTestStore struct {
	graph.Store
	declarations map[string][]*graph.Node
}

func (s *handlerDeclarationTestStore) contractHandlerDeclarations([]string) (map[string][]*graph.Node, bool) {
	return s.declarations, true
}
