package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func contractEnvelope(t *testing.T, srv *Server, args map[string]any) changeEnvelope {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = args
	res, err := srv.handleChangeContract(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "change_contract errored: %s", toolResultText(res))
	var env changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &env))
	return env
}

func hasErrorRiskGate(env changeEnvelope) bool {
	for _, r := range env.Reasons {
		if r.Family == "risk_gate" && r.Severity == "error" {
			return true
		}
	}
	return false
}

func ackRiskSymbols(t *testing.T, srv *Server, ids ...string) {
	t.Helper()
	res, err := srv.handleChangeContract(t.Context(), makeReq("change_contract", map[string]any{
		"source": "symbols", "symbols": strings.Join(ids, ","), "ack": true,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, "ack errored: %s", toolResultText(res))
	var resp struct {
		Acked []string `json:"acked"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &resp))
	require.ElementsMatch(t, ids, resp.Acked)
}
