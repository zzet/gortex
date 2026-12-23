package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// reviewFamilyServer wires a fully constructed server (engine included —
// the diff-context section walks callers through it) over a base graph.
func reviewFamilyServer(t *testing.T, g *graph.Graph) *Server {
	t.Helper()
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
}
