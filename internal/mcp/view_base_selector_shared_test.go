package mcp

import (
	"maps"

	"github.com/zzet/gortex/internal/graph"
)

const (
	// baseSelectorOwnNode lives in the graph the selector names.
	baseSelectorOwnNode = "repo/edit.go::Old"
	// baseSelectorForeignNode lives only in the sibling repository, which no
	// answer about this graph may contain.
	baseSelectorForeignNode = "other/other.go::Other"
	baseSelectorForeignFile = "other/other.go"
	baseSelectorForeignRepo = "other"
)

func baseSelectorArgs(graphID string, extra map[string]any) map[string]any {
	args := map[string]any{"view": map[string]any{"kind": "base", "graph_id": graphID}}
	maps.Copy(args, extra)
	return args
}

// graph.Store is the type Server.graph holds (server.go), and it declares the
// batched file-node door. This assignment fails to compile if that stops
// being true, which is what keeps the batch the production path rather than a
// lucky type assertion.
var _ fileNodesBatchReader = (graph.Store)(nil)
