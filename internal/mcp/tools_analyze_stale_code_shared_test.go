package mcp

import (
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// addBlameEnrichedNode wires a function node with synthetic
// last_authored meta — emulating what blame.EnrichGraph would have
// produced after a real run.
func addBlameEnrichedNode(g graph.Store, id, file string, line int, email, commit string, ageDays int) {
	ts := time.Now().Add(-time.Duration(ageDays*24) * time.Hour).Unix()
	g.AddNode(&graph.Node{
		ID:        id,
		Kind:      graph.KindFunction,
		Name:      id,
		FilePath:  file,
		StartLine: line,
		EndLine:   line + 1,
		Meta: map[string]any{
			"last_authored": map[string]any{
				"email":     email,
				"commit":    commit,
				"timestamp": ts,
			},
		},
	})
}
