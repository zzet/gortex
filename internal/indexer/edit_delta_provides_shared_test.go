package indexer

import "github.com/zzet/gortex/internal/graph"

// providesChainLayer can place a source outside the paths the layer covers.
type providesChainLayer struct {
	*graph.OverlayLayer
	generation int64
	detached   *graph.Node
}

func (l *providesChainLayer) GenerationID() int64 { return l.generation }

func (l *providesChainLayer) OwnsNodeIdentity(id string) bool {
	return (l.detached != nil && id == l.detached.ID) || l.OverlayLayer.OwnsNodeIdentity(id)
}

func (l *providesChainLayer) NodeByID(id string) *graph.Node {
	if l.detached != nil && id == l.detached.ID {
		return l.detached
	}
	return l.OverlayLayer.NodeByID(id)
}
