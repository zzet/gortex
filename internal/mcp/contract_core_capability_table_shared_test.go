package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Capabilities consumers probe through anonymous interfaces.
type (
	capMutationRevision interface{ MutationRevision() uint64 }
	capNodeContext      interface {
		GetNodeContext(context.Context, string) (*graph.Node, error)
	}
	capNodesByIDsContext interface {
		GetNodesByIDsContext(context.Context, []string) (map[string]*graph.Node, error)
	}
	capNameContext interface {
		FindNodesByNameContext(context.Context, string) ([]*graph.Node, error)
	}
	capNamesContext interface {
		FindNodesByNamesContext(context.Context, []string) (map[string][]*graph.Node, error)
	}
	capNameContainingContext interface {
		FindNodesByNameContainingContext(context.Context, string, int) ([]*graph.Node, error)
	}
	capAllNodesLight interface{ AllNodesLight() []*graph.Node }
	capStatsContext  interface {
		StatsContext(context.Context) (graph.GraphStats, error)
	}
	capRepoMemoryEstimates interface {
		AllRepoMemoryEstimates() map[string]graph.RepoMemoryEstimate
	}
	capFileNodesContext interface {
		GetFileNodesContext(context.Context, string) []*graph.Node
	}
	capFilePayloadAbsentContext interface {
		FilePayloadAbsentContext(context.Context, string, string) (bool, error)
	}
	capNodesByIDs interface {
		GetNodesByIDs([]string) map[string]*graph.Node
	}
	capInEdgesByNodeIDsContext interface {
		GetInEdgesByNodeIDsContext(context.Context, []string, int) (map[string][]*graph.Edge, bool, error)
	}
	capBFSContext interface {
		BFSContext(context.Context, []string, graph.Direction, []graph.EdgeKind, int, int) ([]graph.BFSHop, error)
	}
	capLastFirstIndexDrains interface {
		LastFirstIndexDrains() map[string]graph.FirstIndexDrain
	}
	capRepoPrefixes                interface{ RepoPrefixes() []string }
	capBulkQueryIndexesUnavailable interface{ BulkQueryIndexesUnavailable() bool }
	capSetBulkQueryReadyCallback   interface{ SetBulkQueryReadyCallback(func()) }
)

func openContractCoreCapStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "caps.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}
