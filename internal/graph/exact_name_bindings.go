package graph

import (
	"context"
	"sort"
	"strings"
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
	FindNodesByNameBindingCapped(ctx context.Context, name string, scope NodeScope, filter NameBindingFilter, bindingLimit int) ([]*Node, bool, error)
}

// NameBindingFilter narrows a capped exact-name read before the cap counts,
// so the kept bindings are ones the caller can show. Nodes it rejects are
// not returned.
type NameBindingFilter struct {
	// PathPrefixes are repo-relative, slash-boundary path prefixes.
	PathPrefixes []string
	// Accept is a pure predicate; it must not read the graph under a lock.
	Accept func(*Node) bool
}

// Allows reports whether n passes the filter.
func (f NameBindingFilter) Allows(n *Node) bool {
	if n == nil {
		return false
	}
	if len(f.PathPrefixes) > 0 && !RepoRelativePathUnder(n.FilePath, n.RepoPrefix, f.PathPrefixes) {
		return false
	}
	return f.Accept == nil || f.Accept(n)
}

// RepoRelativePathUnder reports whether filePath, made relative to its
// repository, equals one of prefixes or lies below one of them.
func RepoRelativePathUnder(filePath, repo string, prefixes []string) bool {
	rel := strings.ReplaceAll(filePath, "\\", "/")
	if repo != "" {
		rel = strings.TrimPrefix(rel, repo+"/")
	}
	for _, prefix := range prefixes {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

// FindNodesByNameBindingCappedContext returns the scoped exact-name matches
// FindNodesByNameScopedContext returns that pass filter, with the bindings
// among them limited to the bindingLimit lowest IDs. Declarations come
// first, then the kept bindings, each in ID order. truncated reports that
// more bindings passed the filter than were returned. Readers without the
// capability, the in-memory graph among them, keep their own scoped lookup
// and are filtered and capped here.
func FindNodesByNameBindingCappedContext(ctx context.Context, reader Reader, name string, scope NodeScope, filter NameBindingFilter, bindingLimit int) (nodes []*Node, truncated bool, err error) {
	ctx = normalizeNameLookupContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if reader == nil {
		return nil, false, nil
	}
	if capped, ok := BindReadContext(reader, ctx).(BindingCappedNameReader); ok {
		nodes, truncated, err := capped.FindNodesByNameBindingCapped(ctx, name, scope, filter, bindingLimit)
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
		if !filter.Allows(n) {
			continue
		}
		if IsBindingKind(n.Kind) {
			bindings.add(n)
			continue
		}
		nodes = append(nodes, n)
	}
	sortNodesByID(nodes)
	return append(nodes, bindings.kept...), bindings.truncated, nil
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
