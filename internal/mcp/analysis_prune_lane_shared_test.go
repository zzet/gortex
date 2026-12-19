package mcp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// pruneRecorder is an analysis-generation writer whose prune records when it
// ran and, when block is set, runs until its context ends.
type pruneRecorder struct {
	graph.AnalysisGenerationStore
	calls    atomic.Int64
	startedN atomic.Int64 // UnixNano of the last prune start
	block    bool
	ended    chan time.Time
}

func (p *pruneRecorder) PruneAnalysisGenerations(ctx context.Context, _, _ int) (int64, error) {
	p.calls.Add(1)
	p.startedN.Store(time.Now().UnixNano())
	if p.block {
		<-ctx.Done()
		p.ended <- time.Now()
		return 0, ctx.Err()
	}
	return 0, nil
}

func withEditLane(t *testing.T, busy *atomic.Bool) {
	t.Helper()
	previous, previousWait := editLaneBusyForTest, analysisPruneLaneWait
	editLaneBusyForTest = busy.Load
	t.Cleanup(func() { editLaneBusyForTest, analysisPruneLaneWait = previous, previousWait })
}
