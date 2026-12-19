package mcp

import (
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type walObservationSpy struct {
	graph.Store
	stats store_sqlite.WALReclaimStats
	reads atomic.Int64
}

func (s *walObservationSpy) WALReclaimStats() store_sqlite.WALReclaimStats {
	s.reads.Add(1)
	return s.stats
}

func (*walObservationSpy) DBStats() (int64, int64) {
	panic("MCP WAL observations must not stat store files")
}

func (*walObservationSpy) CloseCheckpointEstimate() (time.Duration, int64) {
	panic("MCP WAL observations must not inspect the wal-index")
}
