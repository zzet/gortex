package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func selectedProjectionRegistry(t *testing.T) {
	t.Helper()
	previous := pendingFileProjections
	pendingFileProjections = newPendingProjections()
	t.Cleanup(func() { pendingFileProjections = previous })
}

func projectedCarryFixture(t *testing.T, selected bool) (*Server, context.Context, string) {
	t.Helper()
	selectedProjectionRegistry(t)
	srv, root := newRelationFixture(t)
	var reader graph.Reader = srv.graph
	if selected {
		layer := graph.NewOverlayLayer()
		layer.MarkFile("target.go", false)
		layer.AddNode("target.go", &graph.Node{ID: "target.go::SelectedTarget", Name: "Target", FilePath: "target.go", Kind: graph.KindFunction})
		layer.AddEdge(&graph.Edge{From: "caller.go::Caller", To: "target.go::SelectedTarget", Kind: graph.EdgeCalls, FilePath: "caller.go", Line: 4})
		reader = graph.NewOverlaidView(srv.graph, layer)
	}
	ctx := t.Context()
	if selected {
		ctx = withRequestView(ctx, &requestView{reader: reader, viewRoot: root, kind: requestViewKindWorktree})
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "caller.go"), []byte("package p\n\n// Current caller documentation.\nfunc Caller() {\n Target()\n}\n"), 0o644))
	return srv, ctx, "caller.go::Caller"
}
