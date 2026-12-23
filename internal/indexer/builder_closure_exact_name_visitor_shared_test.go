package indexer

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type closureExactVisitorBase struct {
	LayerBase
	nodes       []*graph.Node
	err         error
	visits      int
	legacyCalls int
	ignoreStop  bool
	entered     chan struct{}
	block       bool
}

func (b *closureExactVisitorBase) FindNodesByName(string) []*graph.Node {
	b.legacyCalls++
	panic("materialized exact-name lookup used")
}
func (b *closureExactVisitorBase) VisitNodesByNameContext(ctx context.Context, _ string, yield func(*graph.Node) bool) error {
	if b.entered != nil {
		close(b.entered)
	}
	if b.block {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, node := range b.nodes {
		b.visits++
		if !yield(node) && !b.ignoreStop {
			return ctx.Err()
		}
	}
	return b.err
}
