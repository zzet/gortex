//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
)

func TestExternalWritePendingSourceBodyKeepsRiderHonest(t *testing.T) {
	selectedProjectionRegistry(t)
	s, path, _, original := acknowledgedCanonicalFile(t)
	ctx := func() *requestView {
		rider := graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorBase})
		rider.MarkExact(rider.RequestedView)
		return &requestView{rider: rider}
	}

	exact := s.attachViewRider(withRequestView(t.Context(), ctx()), mcplib.NewToolResultText(`{"source":"func Target() {}","complete":true}`))
	require.Equal(t, true, metaFreshness(t, exact)["exact"])
	require.NotContains(t, metaFreshness(t, exact), "fallback_reason")

	external := []byte(strings.Replace(string(original), "func Target()", "// external write\nfunc Target()", 1))
	require.NotEqual(t, original, external)
	require.NoError(t, os.WriteFile(path+".external", external, 0600))
	require.NoError(t, os.Rename(path+".external", path))
	pendingFileProjections.markSuspect(path)

	// Exercise the actual terminal producer with an otherwise exact rider.
	// Checked ownership scheduling belongs to its registered interleaving tests.
	call := mcplib.CallToolRequest{}
	call.Params.Name = "get_symbol_source"
	call.Params.Arguments = map[string]any{"id": "main.go::Target", "format": "json"}
	pending, err := s.projectionTransitionPendingResult(withRequestView(t.Context(), ctx()), call, "main.go", "external_write")
	require.NoError(t, err)
	require.NotNil(t, pending)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, pending)), &body))
	require.Equal(t, false, body["complete"])
	require.Equal(t, "pending", body["source_state"])
	require.Equal(t, "external_write", body["source_reason"])
	require.NotContains(t, body, "source")
	freshness, ok := body["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "pending", freshness["graph_freshness"])
	envelope := metaFreshness(t, pending)
	require.Equal(t, false, envelope["exact"])
	require.Equal(t, "source_body_pending", envelope["fallback_reason"])
	require.Equal(t, envelope["exact"], freshness["exact"])
	require.Equal(t, envelope["fallback_reason"], freshness["fallback_reason"])
}
