package graphview

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// NodesByNameContext carries cancellation through the generation-bound store
// and applies the same visibility mask as NodesByName.
func (l *GenerationLayer) NodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	nodes, err := l.handle.FindNodesByNameContext(ctx, name)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if len(l.contextPaths) == 0 {
		return nodes, err
	}
	out := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if l.servesNode(node) {
			out = append(out, node)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return out, err
}

// VisitNodesByNameContainingFoldedContext streams matching visible rows and
// returns cancellation or store errors. A false callback is a successful stop.
func (l *GenerationLayer) VisitNodesByNameContainingFoldedContext(ctx context.Context, substr string, yield func(*graph.Node) bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if yield == nil {
		return nil
	}
	err := l.handle.VisitNodesByNameContainingFoldedContext(ctx, substr, func(node *graph.Node) bool {
		if ctx.Err() != nil {
			return false
		}
		if !l.servesNode(node) {
			return true
		}
		return yield(node)
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

// FindFoldedNameCandidatesContext selects and hydrates a checked head on the
// pinned generation. Context-only files must be excluded before the limit.
func (l *GenerationLayer) FindFoldedNameCandidatesContext(ctx context.Context, needle string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, bool, error) {
	if len(l.contextPaths) > 0 {
		accept := filter.Accept
		filter.Accept = func(node *graph.Node) bool {
			return l.servesNode(node) && (accept == nil || accept(node))
		}
	}
	return l.handle.FindFoldedNameCandidatesContext(ctx, needle, limit, filter)
}

// ScanNodeSearchKeys streams the pinned generation's visible compact keys.
func (l *GenerationLayer) ScanNodeSearchKeys(ctx context.Context, pageSize int, yield func([]graph.NodeSearchKey) bool) error {
	if yield == nil || len(l.contextPaths) == 0 {
		return l.handle.ScanNodeSearchKeys(ctx, pageSize, yield)
	}
	return l.handle.ScanNodeSearchKeys(ctx, pageSize, func(keys []graph.NodeSearchKey) bool {
		// Forward runs of the borrowed page without allocating or moving keys.
		for i := 0; i < len(keys); i++ {
			start := i
			for i < len(keys) && !l.isContextPath(keys[i].FilePath) {
				i++
			}
			if i > start && !yield(keys[start:i]) {
				return false
			}
		}
		return true
	})
}
