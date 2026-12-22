package indexer

import "github.com/zzet/gortex/internal/graph"

type contractBatchStore struct {
	graph.Store
	bindingRows    map[graph.SemanticBindingSite]string
	bindingCalls   int
	bindingBatches [][]graph.SemanticBindingSite
	findCalls      int
	findBatches    [][]string
	nodesByName    map[string][]*graph.Node
}

func (s *contractBatchStore) SemanticBindingTypes(sites []graph.SemanticBindingSite) (map[graph.SemanticBindingSite]string, error) {
	s.bindingCalls++
	s.bindingBatches = append(s.bindingBatches, append([]graph.SemanticBindingSite(nil), sites...))
	out := make(map[graph.SemanticBindingSite]string)
	for _, site := range sites {
		if typeName := s.bindingRows[site]; typeName != "" {
			out[site] = typeName
		}
	}
	return out, nil
}

func (s *contractBatchStore) FindNodesByNames(names []string) map[string][]*graph.Node {
	s.findCalls++
	s.findBatches = append(s.findBatches, append([]string(nil), names...))
	out := make(map[string][]*graph.Node)
	for _, name := range names {
		if nodes := s.nodesByName[name]; len(nodes) > 0 {
			out[name] = nodes
		}
	}
	return out
}
