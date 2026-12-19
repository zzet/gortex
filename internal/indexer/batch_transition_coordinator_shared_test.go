package indexer

import (
	"time"

	"github.com/zzet/gortex/internal/graph"
)

const batchTransitionTestTimeout = 5 * time.Second

// Keep bounded reads available while intercepting the publication gates.
type topologyTestStore interface {
	graph.Store
	graph.ImpactEdgeReader
}
