package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func requireMutationFileViewState(t *testing.T, payload map[string]any, expected string) {
	t.Helper()
	switch view := payload["file_view"].(type) {
	case mutationFileView:
		require.Equal(t, expected, view.State)
		require.NotEmpty(t, view.DeltaState)
		require.NotEmpty(t, view.SyntaxHealth.State)
	case map[string]any:
		require.Equal(t, expected, view["state"])
		require.NotEmpty(t, view["delta_state"])
		require.Contains(t, view, "syntax_health")
	default:
		t.Fatalf("file_view must be a structured object, got %T", view)
	}
}
