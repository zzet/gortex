package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type completedNameRows struct {
	graph.Reader
	rows       []*graph.Node
	counts     map[string]int
	calls      [][]string
	finish     error
	cancel     context.CancelFunc
	unexpected bool
}

func (r *completedNameRows) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	return r.VisitNodesByNamesContext(ctx, []string{name}, yield)
}
func (r *completedNameRows) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	r.calls = append(r.calls, append([]string(nil), names...))
	for _, name := range names {
		for _, n := range r.rows {
			if n.Name == name {
				if !yield(n) {
					return ctx.Err()
				}
			}
		}
		for i := 0; i < r.counts[name]; i++ {
			if !yield(&graph.Node{ID: "a/ignored", Name: name, Kind: graph.KindContract, RepoPrefix: "a"}) {
				return ctx.Err()
			}
		}
	}
	if r.unexpected {
		if !yield(nil) {
			return ctx.Err()
		}
		if !yield(&graph.Node{ID: "a/outside::Other", Name: "Other", Kind: graph.KindContract, RepoPrefix: "a"}) {
			return ctx.Err()
		}
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.finish != nil {
		return r.finish
	}
	return ctx.Err()
}
func completedNameEvidence(t *testing.T, r graph.Reader) *contractFollowupEvidence {
	t.Helper()
	s := newFTSStore(t)
	return &contractFollowupEvidence{Store: s, scratch: s, ctx: t.Context(), core: r, allowedRepos: map[string]bool{"a": true}}
}
