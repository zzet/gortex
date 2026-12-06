package mcp

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestIndexHealthResourceReportsPendingProjectionDivergenceBeforeFirstEdit(t *testing.T) {
	f := newProjectionFixture(t)
	srv := NewServer(query.NewEngine(f.g), f.g, f.idx, nil, zap.NewNop(), nil)
	previous := pendingFileProjections
	t.Cleanup(func() { pendingFileProjections = previous })

	const uri = "gortex://index-health"
	const sessionID = "projection-startup-health"
	readHealth := func(t *testing.T, server *Server) map[string]any {
		t.Helper()
		ctx := WithSessionCWD(WithSessionID(t.Context(), sessionID), f.dir)
		frame, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "resources/read",
			"params":  map[string]string{"uri": uri},
		})
		require.NoError(t, err)
		reply := server.MCPServer().HandleMessage(ctx, frame)
		require.NotNil(t, reply)
		encoded, err := json.Marshal(reply)
		require.NoError(t, err)
		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      int             `json:"id"`
			Error   json.RawMessage `json:"error"`
			Result  *struct {
				Contents []struct {
					URI      string `json:"uri"`
					MIMEType string `json:"mimeType"`
					Text     string `json:"text"`
				} `json:"contents"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(encoded, &envelope))
		require.Equal(t, "2.0", envelope.JSONRPC)
		require.Equal(t, 1, envelope.ID)
		require.Empty(t, envelope.Error)
		require.NotNil(t, envelope.Result)
		require.Len(t, envelope.Result.Contents, 1)
		content := envelope.Result.Contents[0]
		require.Equal(t, uri, content.URI)
		require.Equal(t, "application/json", content.MIMEType)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(content.Text), &payload))
		return payload
	}

	t.Run("disabled", func(t *testing.T) {
		t.Setenv("GORTEX_PROJECTION", "0")
		pendingFileProjections = newPendingProjections()
		require.False(t, pendingFileProjections.enabled)
		payload := readHealth(t, srv)
		require.Equal(t, "ready", payload["status"])
		require.NotContains(t, payload, "pending_projection")
	})

	t.Setenv("GORTEX_PROJECTION", "1")
	registry := newPendingProjections()
	require.True(t, registry.enabled)
	pendingFileProjections = registry

	t.Run("no_indexer", func(t *testing.T) {
		unsupported := NewServer(query.NewEngine(f.g), f.g, nil, nil, zap.NewNop(), nil)
		payload := readHealth(t, unsupported)
		require.Equal(t, "no indexer available", payload["error"])
		require.NotContains(t, payload, "pending_projection")
	})

	t.Run("before_first_edit", func(t *testing.T) {
		require.Empty(t, registry.snap.Load().entries)
		require.Zero(t, registry.published.Load())
		require.Zero(t, registry.retired.Load())
		payload := readHealth(t, srv)
		require.Equal(t, "ready", payload["status"])
		projection, ok := payload["pending_projection"].(map[string]any)
		require.True(t, ok, "enabled initialized registry must report the startup counter")
		require.Equal(t, true, projection["enabled"])
		require.Equal(t, float64(0), projection["projection_divergence"], "the wire must contain a numeric zero")
	})

	t.Run("after_checked_retirement", func(t *testing.T) {
		entry := f.edit("a.go", "package p\n\nfunc Edited() {}\n")
		require.NoError(t, f.idx.IndexFile(filepath.Join(f.dir, "a.go")))
		entry.layer.AddNode(entry.graphPath, &graph.Node{
			ID: "a.go::Phantom", Kind: graph.KindFunction, FilePath: "a.go",
		})
		require.NoError(t, registry.publish(entry))
		require.Equal(t, 1, registry.retire(f.g))

		payload := readHealth(t, srv)
		require.Equal(t, "ready", payload["status"])
		projection, ok := payload["pending_projection"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, float64(1), projection["published"])
		require.Equal(t, float64(1), projection["retired"])
		require.Equal(t, float64(1), projection["projection_divergence"], "report the live checked retirement counter")
	})
}
