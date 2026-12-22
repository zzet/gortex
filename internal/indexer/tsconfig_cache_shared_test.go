package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// gateHoldingReindexStore wraps a real SQLite store and holds its real writer
// gate across the first ReindexEdgesApplied call, releasing it as soon as the
// timed-out rebind returns false so subsequent digest writes see a free gate.
type gateHoldingReindexStore struct {
	*store_sqlite.Store
	holdOnce     sync.Once
	dropped      atomic.Int32
	droppedEdges atomic.Int32
}

func (s *gateHoldingReindexStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesApplied(batch)
}

func (s *gateHoldingReindexStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *gateHoldingReindexStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	var release func()
	s.holdOnce.Do(func() {
		var err error
		release, err = s.HoldWriteGate(context.Background())
		if err != nil {
			panic(err)
		}
	})
	if release != nil {
		defer release()
	}
	applied := s.Store.ReindexEdgesTryApplied(batch, maxWait)
	if !applied {
		s.dropped.Add(1)
		s.droppedEdges.Add(int32(len(batch)))
	}
	return applied
}

// failingResolveStore fails a whole-graph resolve at its pending-edge read.
type failingResolveStore struct {
	graph.Store
	err error
}

func (s failingResolveStore) BeginUnresolvedEdgeScan(context.Context) (graph.UnresolvedEdgeScan, error) {
	return graph.UnresolvedEdgeScan{}, s.err
}

func (s failingResolveStore) ReadUnresolvedEdgePage(context.Context, graph.UnresolvedEdgeScan, int64, int, int) (graph.UnresolvedEdgePage, error) {
	return graph.UnresolvedEdgePage{}, s.err
}

// Both targets declare the same symbol, so name-only fallback cannot stand
// in for an alias-directed binding.
func aliasRebindFixture(t *testing.T, root string) string {
	t.Helper()
	configPath := filepath.Join(root, "tsconfig.json")
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["old/*"]}}}`)
	writeFileMk(t, filepath.Join(root, "old/auth.ts"), "export function useRedirect() { return 1 }\n")
	writeFileMk(t, filepath.Join(root, "new/auth.ts"), "export function useRedirect() { return 2 }\n")
	writeFileMk(t, filepath.Join(root, "pages/index.ts"), "import { useRedirect } from '~/auth'\nexport function run() { return useRedirect() }\n")
	return configPath
}
