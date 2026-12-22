package indexer

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// The selected production visitor is synchronous/read-only. This observer
// reads private scratch to witness page boundaries; it never reenters evidence
// or writes derived rows during a visit. Those rows arise between lookups.
type namePageObservedReader struct {
	graph.Reader
	before func(int, *graph.Node)
	finish func()
}

func (r *namePageObservedReader) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	return r.VisitNodesByNamesContext(ctx, []string{name}, yield)
}
func (r *namePageObservedReader) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	ordinal := 0
	err := graph.VisitNodesByNamesContext(ctx, r.Reader, names, func(n *graph.Node) bool {
		ordinal++
		if r.before != nil {
			r.before(ordinal, n)
		}
		return yield(n)
	})
	if r.finish != nil {
		r.finish()
	}
	return err
}
