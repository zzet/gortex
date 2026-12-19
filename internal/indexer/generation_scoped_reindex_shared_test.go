package indexer

import "github.com/zzet/gortex/internal/graph"

type allGenerationCapabilityHidingStore struct {
	graph.Store
}

var _ graph.Store = allGenerationCapabilityHidingStore{}
