package mcp

import (
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// setAnalysisStageHook installs a checkpoint hook for one test.
func setAnalysisStageHook(t *testing.T, hook func(stage string)) {
	t.Helper()
	previous := analysisStageHook
	analysisStageHook = hook
	t.Cleanup(func() { analysisStageHook = previous })
}

// writeOverlayNode commits one graph write to the analysed generation.
func writeOverlayNode(t *testing.T, server *Server, id string) {
	t.Helper()
	server.graph.AddBatch([]*graph.Node{
		{ID: "pkg/overlay.go::" + id, Kind: graph.KindFunction, Name: id, FilePath: "pkg/overlay.go", Language: "go"},
	}, nil)
}

type countingAnalysisStore struct {
	graph.Store
	counts atomic.Int64
}

func (c *countingAnalysisStore) NodeCount() int { c.counts.Add(1); return c.Store.NodeCount() }
func (c *countingAnalysisStore) EdgeCount() int { c.counts.Add(1); return c.Store.EdgeCount() }

// ViewGeneration keeps the wrapped handle's generation axis: the analysis is
// keyed on the generation s.graph reads.
func (c *countingAnalysisStore) ViewGeneration() int64 {
	if scoped, ok := c.Store.(viewGenerationScoped); ok {
		return scoped.ViewGeneration()
	}
	return 0
}
