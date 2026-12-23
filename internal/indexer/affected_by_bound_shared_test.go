package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// receiptBackends are the two graph.Store implementations that bear mutation
// receipts. "sqlite" is the production backend.
func receiptBackends() []struct {
	name  string
	build func(t *testing.T) graph.Store
} {
	return []struct {
		name  string
		build func(t *testing.T) graph.Store
	}{
		{"memory", func(t *testing.T) graph.Store { return graph.New() }},
		{"sqlite", newSqliteGraph},
	}
}
