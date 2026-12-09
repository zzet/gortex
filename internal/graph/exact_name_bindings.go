package graph

import (
	"context"
	"sort"
)

// IsBindingKind reports whether k is a binding: a parameter, receiver or
// local, a node named after the identifier it binds. A common identifier
// (err, ctx, path) names thousands of bindings and only a few declarations.
func IsBindingKind(k NodeKind) bool {
	return k == KindParam || k == KindLocal
}

// BindingCappedNameReader is the exact-name lookup that keeps every
// declaration but at most bindingLimit bindings, so a name shared by
// thousands of parameters and locals does not load them all.
type BindingCappedNameReader interface {
	FindNodesByNameBindingCapped(ctx context.Context, name string, scope NodeScope, bindingLimit int) ([]*Node, bool, error)
}

// FindNodesByNameBindingCappedContext returns the scoped exact-name matches
// FindNodesByNameScopedContext returns, with the bindings among them limited
// to the bindingLimit lowest IDs. Declarations come first, then the kept
// bindings, each in ID order. truncated reports that more bindings matched
// than were returned. Readers without the capability keep their own scoped
// lookup and are capped here.
func FindNodesByNameBindingCappedContext(ctx context.Context, reader Reader, name string, scope NodeScope, bindingLimit int) (nodes []*Node, truncated bool, err error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if reader == nil {
		return nil, false, nil
	}
	if capped, ok := BindReadContext(reader, ctx).(BindingCappedNameReader); ok {
		nodes, truncated, err := capped.FindNodesByNameBindingCapped(ctx, name, scope, bindingLimit)
		if err != nil {
			return nodes, truncated, err
		}
		return nodes, truncated, ctx.Err()
	}
	all, err := FindNodesByNameScopedContext(ctx, reader, name, scope)
	if err != nil {
		return nil, false, err
	}
	var bindings bindingCap
	bindings.limit = bindingLimit
	for _, n := range all {
		if n != nil && IsBindingKind(n.Kind) {
			bindings.add(n)
			continue
		}
		nodes = append(nodes, n)
	}
	sortNodesByID(nodes)
	return append(nodes, bindings.kept...), bindings.truncated, nil
}

var _ BindingCappedNameReader = (*Graph)(nil)

// FindNodesByNameBindingCapped walks the name index once and retains only
// the declarations and the bindingLimit lowest-ID bindings.
func (g *Graph) FindNodesByNameBindingCapped(ctx context.Context, name string, scope NodeScope, bindingLimit int) ([]*Node, bool, error) {
	ctx = normalizeNameLookupContext(ctx)
	scoped := scope.WorkspaceID != "" || len(scope.RepoAllow) > 0
	var decls []*Node
	var bindings bindingCap
	bindings.limit = bindingLimit
	for _, s := range g.shards {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		s.mu.RLock()
		for _, n := range s.byName[name] {
			if n == nil || (scoped && !scope.Allows(n)) {
				continue
			}
			if IsBindingKind(n.Kind) {
				bindings.add(n)
			} else {
				decls = append(decls, n)
			}
		}
		s.mu.RUnlock()
	}
	sortNodesByID(decls)
	return append(decls, bindings.kept...), bindings.truncated, ctx.Err()
}

// bindingCap keeps the limit lowest-ID bindings it is given, in ID order.
type bindingCap struct {
	limit     int
	kept      []*Node
	truncated bool
}

func (c *bindingCap) add(n *Node) {
	if c.limit <= 0 {
		c.truncated = true
		return
	}
	at := sort.Search(len(c.kept), func(i int) bool { return c.kept[i].ID > n.ID })
	if len(c.kept) == c.limit {
		c.truncated = true
		if at == len(c.kept) {
			return
		}
		c.kept = c.kept[:len(c.kept)-1]
	}
	c.kept = append(c.kept, nil)
	copy(c.kept[at+1:], c.kept[at:])
	c.kept[at] = n
}
