package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type endpointReplayRowsReader struct {
	graph.Reader
	rows     []*graph.Node
	repeat   int
	err      error
	badBatch bool
	guard    *contractReadGuard
	calls    int
}

func (r *endpointReplayRowsReader) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	return r.visit(ctx, []string{name}, yield)
}
func (r *endpointReplayRowsReader) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	return r.visit(ctx, names, yield)
}
func (r *endpointReplayRowsReader) visit(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	r.calls++
	if !r.guard.recorded() {
		return graph.ErrContractProjectionIncomplete
	}
	if len(names) > 1 && r.badBatch {
		yield(nil)
		return r.err
	}
	for _, name := range names {
		for _, node := range r.rows {
			if node.Name == name {
				for range max(1, r.repeat) {
					if !yield(node) {
						return ctx.Err()
					}
				}
			}
		}
	}
	if r.err != nil {
		return r.err
	}
	return ctx.Err()
}
func endpointReplayEvidence(t *testing.T, r *endpointReplayRowsReader, names ...string) *contractFollowupEvidence {
	t.Helper()
	guard := &contractReadGuard{open: true}
	r.guard = guard
	b := &contractEndpointReplayBatch{}
	for _, name := range names {
		b.add(name)
	}
	return &contractFollowupEvidence{ctx: t.Context(), core: r, guard: guard, ledger: newContractUnitLedger(), endpointReplay: b, allowedRepos: map[string]bool{"repo": true}}
}
