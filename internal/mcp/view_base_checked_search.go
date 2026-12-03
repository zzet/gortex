package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// These optional readers preserve the named base view's repository ceiling.
func (r *baseGraphReader) FindNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	if !graph.IsSymbolSearchRead(ctx) {
		return graph.FindNodesByNameContext(ctx, struct{ graph.Reader }{r}, name)
	}
	nodes, err := graph.FindNodesByNameContext(ctx, r.base, name)
	if err != nil {
		return nil, err
	}
	return r.keep(nodes), ctx.Err()
}

func (r *baseGraphReader) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	if !graph.IsSymbolSearchRead(ctx) {
		return graph.GetNodesByIDsContext(ctx, struct{ graph.Reader }{r}, ids)
	}
	found, err := graph.GetNodesByIDsContext(ctx, r.base, ids)
	if err != nil {
		return nil, err
	}
	return r.keepIDs(found), ctx.Err()
}

func (r *baseGraphReader) FindNodesByNameContainingFilteredContext(ctx context.Context, name string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, error) {
	if !graph.IsSymbolSearchRead(ctx) {
		return graph.FindNodesByNameContainingFilteredContext(ctx, struct{ graph.Reader }{r}, name, limit, filter)
	}
	accept := filter.Accept
	filter.Accept = func(node *graph.Node) bool {
		return r.inScope(node) && (accept == nil || accept(node))
	}
	return graph.FindNodesByNameContainingFilteredContext(ctx, r.base, name, limit, filter)
}

func (r *baseGraphReader) ScanNodeSearchKeys(ctx context.Context, pageSize int, yield func([]graph.NodeSearchKey) bool) error {
	if _, ok := r.base.(graph.NodeSearchKeyScanner); !graph.IsSymbolSearchRead(ctx) || !ok {
		return graph.ScanNodeSearchKeys(ctx, struct{ graph.Reader }{r}, pageSize, yield)
	}
	if yield == nil {
		return nil
	}
	err := graph.ScanNodeSearchKeys(ctx, r.base, pageSize, func(keys []graph.NodeSearchKey) bool {
		// Sub-slices of each borrowed page already contain exactly the local
		// runs, so filtering needs neither a copy nor a second read.
		for i := 0; i < len(keys); i++ {
			start := i
			for i < len(keys) && r.ownsSearchRepo(keys[i].RepoPrefix, keys[i].FilePath) {
				i++
			}
			if i > start && !yield(keys[start:i]) {
				return false
			}
		}
		return ctx.Err() == nil
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}
