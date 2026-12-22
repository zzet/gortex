package indexer

import (
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type refuseBindingInvalidation struct{ *store_sqlite.Store }

func (s refuseBindingInvalidation) ReindexEdgesApplied([]graph.EdgeReindex) bool { return false }

func (s refuseBindingInvalidation) ReindexEdgesTryApplied(batch []graph.EdgeReindex, _ time.Duration) bool {
	return s.ReindexEdgesApplied(batch)
}
