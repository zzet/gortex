package graph

import (
	"context"
	"strings"
)

type exactNameContextReader interface {
	FindNodesByNameContext(context.Context, string) ([]*Node, error)
}

type containingNameContextReader interface {
	FindNodesByNameContainingContext(context.Context, string, int) ([]*Node, error)
}

type layerExactNameContextReader interface {
	NodesByNameContext(context.Context, string) ([]*Node, error)
}

type layerFoldedNameContextVisitor interface {
	VisitNodesByNameContainingFoldedContext(context.Context, string, func(*Node) bool) error
}

func normalizeNameLookupContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// FindNodesByNameContext carries request cancellation through readers that
// support it and brackets a legacy contextless read with cancellation checks.
func FindNodesByNameContext(ctx context.Context, reader Reader, name string) ([]*Node, error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, nil
	}
	if contextual, ok := reader.(exactNameContextReader); ok {
		nodes, err := contextual.FindNodesByNameContext(ctx, name)
		if err != nil {
			return nodes, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nodes, nil
	}
	nodes := reader.FindNodesByName(name)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}

// FindNodesByNameContainingContext carries request cancellation through
// readers that support it and brackets a legacy contextless read with checks.
func FindNodesByNameContainingContext(ctx context.Context, reader Reader, substr string, limit int) ([]*Node, error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, nil
	}
	if contextual, ok := reader.(containingNameContextReader); ok {
		nodes, err := contextual.FindNodesByNameContainingContext(ctx, substr, limit)
		if err != nil {
			return nodes, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nodes, nil
	}
	nodes := reader.FindNodesByNameContaining(substr, limit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}

// FindNodesByNameContext is the request-aware sibling of FindNodesByName.
func (v *OverlaidView) FindNodesByNameContext(ctx context.Context, name string) ([]*Node, error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []*Node
	if v.layer != nil {
		var nodes []*Node
		if contextual, ok := v.layer.(layerExactNameContextReader); ok {
			var err error
			nodes, err = contextual.NodesByNameContext(ctx, name)
			if err != nil {
				return out, err
			}
		} else {
			nodes = v.layer.NodesByName(name)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for _, node := range nodes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out = append(out, node)
		}
	}
	if v.base == nil {
		return out, ctx.Err()
	}
	baseNodes, err := FindNodesByNameContext(ctx, v.base, name)
	if err != nil {
		return out, err
	}
	for _, node := range baseNodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if v.baseNodeVisible(node) {
			out = append(out, node)
		}
	}
	return out, ctx.Err()
}

// FindNodesByNameContainingContext is the request-aware sibling of
// FindNodesByNameContaining.
func (v *OverlaidView) FindNodesByNameContainingContext(ctx context.Context, substr string, limit int) ([]*Node, error) {
	return v.FindNodesByNameContainingFilteredContext(ctx, substr, limit, NameSearchFilter{})
}

// FindNodesByNameContainingFilteredContext applies scope and upper-layer
// ownership before either layer consumes the candidate budget, then returns
// the smallest node IDs across the layer and visible base, cut at the limit.
func (v *OverlaidView) FindNodesByNameContainingFilteredContext(ctx context.Context, substr string, limit int, filter NameSearchFilter) ([]*Node, error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if substr == "" {
		return nil, nil
	}
	needle := strings.ToLower(substr)
	var layerNodes []*Node
	if v.layer != nil {
		switch bounded := v.layer.(type) {
		case layerFoldedNameContextVisitor:
			err := bounded.VisitNodesByNameContainingFoldedContext(ctx, substr, func(node *Node) bool {
				if ctx.Err() != nil {
					return false
				}
				if node == nil || node.Name == "" || !strings.Contains(strings.ToLower(node.Name), needle) {
					return true
				}
				if !filter.Allows(node) {
					return true
				}
				layerNodes = append(layerNodes, node)
				return limit <= 0 || len(layerNodes) < limit
			})
			if err != nil {
				return layerNodes, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		case interface {
			VisitNodesByNameContainingFolded(string, func(*Node) bool)
		}:
			bounded.VisitNodesByNameContainingFolded(substr, func(node *Node) bool {
				if ctx.Err() != nil {
					return false
				}
				if node == nil || node.Name == "" || !strings.Contains(strings.ToLower(node.Name), needle) {
					return true
				}
				if !filter.Allows(node) {
					return true
				}
				layerNodes = append(layerNodes, node)
				return limit <= 0 || len(layerNodes) < limit
			})
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		default:
			named := v.layer.NamedNodes()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for name, bucket := range named {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if !strings.Contains(strings.ToLower(name), needle) {
					continue
				}
				for _, node := range bucket {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if !filter.Allows(node) {
						continue
					}
					layerNodes = append(layerNodes, node)
				}
			}
		}
	}
	if v.base == nil {
		return smallestNameMatches(layerNodes, nil, limit), ctx.Err()
	}
	baseFilter := filter
	baseFilter.Accept = func(node *Node) bool { return v.baseNodeVisible(node) && filter.Allows(node) }
	if _, ok := v.base.(FilteredContainingNameReader); ok {
		// The base supplies its own smallest `limit` visible IDs; an ID the
		// layer contributes can rank anywhere among them.
		remaining := 0
		if limit > 0 {
			remaining = limit
		}
		candidates, err := FindNodesByNameContainingFilteredContext(ctx, v.base, substr, remaining, baseFilter)
		return smallestNameMatches(layerNodes, candidates, limit), err
	}
	if limit <= 0 {
		candidates, err := FindNodesByNameContainingContext(ctx, v.base, substr, 0)
		if err != nil {
			return smallestNameMatches(layerNodes, nil, limit), err
		}
		var baseNodes []*Node
		for _, node := range candidates {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if baseFilter.Allows(node) {
				baseNodes = append(baseNodes, node)
			}
		}
		return smallestNameMatches(layerNodes, baseNodes, limit), ctx.Err()
	}

	maxInt := int(^uint(0) >> 1)
	fetch := limit
	if fetch < maxInt/2 {
		fetch *= 2
	} else {
		fetch = maxInt
	}
	for {
		candidates, err := FindNodesByNameContainingContext(ctx, v.base, substr, fetch)
		if err != nil {
			return smallestNameMatches(layerNodes, nil, limit), err
		}
		baseNodes := make([]*Node, 0, min(limit, len(candidates)))
		for _, node := range candidates {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !baseFilter.Allows(node) {
				continue
			}
			baseNodes = append(baseNodes, node)
			if len(baseNodes) >= limit {
				break
			}
		}
		if len(baseNodes) >= limit || len(candidates) < fetch || fetch == maxInt {
			return smallestNameMatches(layerNodes, baseNodes, limit), ctx.Err()
		}
		if fetch > maxInt/2 {
			fetch = maxInt
		} else {
			fetch *= 2
		}
	}
}
