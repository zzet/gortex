package mcp

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// slowFileNodesStore answers whole-file node reads only after delay, as a
// busy store does. Every other read goes straight to the graph.
type slowFileNodesStore struct {
	*graph.Graph
	delay time.Duration
	reads atomic.Int32
}

func (s *slowFileNodesStore) LayerContractFileNodesContext(ctx context.Context, repo string, paths []string) (map[string][]*graph.Node, error) {
	s.reads.Add(1)
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	return s.Graph.LayerContractFileNodesContext(ctx, repo, paths)
}
