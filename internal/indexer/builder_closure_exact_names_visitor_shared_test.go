package indexer

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph"
)

type closureExactNamesBase struct {
	LayerBase
	nodes          []*graph.Node
	err            error
	batchCalls     int
	singleCalls    int
	visits         int
	names          []string
	seenContext    context.Context
	adjacencyCalls int
	keys           []string
	entered        chan struct{}
}

func (b *closureExactNamesBase) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	b.batchCalls++
	b.names = append([]string(nil), names...)
	b.seenContext = ctx
	if b.entered != nil {
		close(b.entered)
		<-ctx.Done()
		return ctx.Err()
	}
	for _, n := range b.nodes {
		b.visits++
		if !yield(n) {
			return ctx.Err()
		}
	}
	return b.err
}
func (b *closureExactNamesBase) VisitNodesByNameContext(context.Context, string, func(*graph.Node) bool) error {
	b.singleCalls++
	return errors.New("unexpected single-name fallback")
}
func (b *closureExactNamesBase) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	b.adjacencyCalls++
	b.keys = append([]string(nil), ids...)
	return map[string][]*graph.Edge{ids[0]: {{FilePath: "caller.go"}}}
}
func (b *closureExactNamesBase) GetOutEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	b.adjacencyCalls++
	return nil
}
