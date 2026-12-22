package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type coreEdgeTimingReads struct{ raw, full, checkedNodes, kinds int }

type coreEdgeTimingReader struct {
	graph.Store
	reads coreEdgeTimingReads
	err   error
}

func (r *coreEdgeTimingReader) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.reads.raw++
	return r.Store.GetOutEdgesByNodeIDs(ids)
}
func (r *coreEdgeTimingReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	r.reads.full++
	return r.Store.GetNodesByIDs(ids)
}
func (r *coreEdgeTimingReader) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.reads.checkedNodes++
	return r.Store.GetNodesByIDs(ids), nil
}
func (r *coreEdgeTimingReader) GetNodeKindsByIDsContext(ctx context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	r.reads.kinds++
	// Isolate the edge-endpoint failure after an actual outgoing read. CSR
	// presence failures have separate controls and must not hide this phase.
	if r.err != nil && r.reads.raw > 0 {
		return nil, r.err
	}
	return graph.GetNodeKindsByIDsContext(ctx, r.Store, ids)
}
