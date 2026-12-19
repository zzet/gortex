package indexer

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type capturedRepoNameCounter struct {
	graph.Reader
	store                  *store_sqlite.Store
	broad, scoped, decoded int
}

func (r *capturedRepoNameCounter) observe(yield func(*graph.Node) bool) func(*graph.Node) bool {
	return func(n *graph.Node) bool { r.decoded++; return yield(n) }
}
func (r *capturedRepoNameCounter) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	r.broad++
	return r.store.VisitNodesByNameContext(ctx, name, r.observe(yield))
}
func (r *capturedRepoNameCounter) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	r.broad++
	return r.store.VisitNodesByNamesContext(ctx, names, r.observe(yield))
}
func (r *capturedRepoNameCounter) VisitNodesByNamesInRepoContext(ctx context.Context, names []string, repo string, yield func(*graph.Node) bool) error {
	r.scoped++
	return r.store.VisitNodesByNamesInRepoContext(ctx, names, repo, r.observe(yield))
}
