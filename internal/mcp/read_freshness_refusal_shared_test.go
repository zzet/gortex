package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func requireReadFreshnessContract(t *testing.T, result *mcplib.CallToolResult, code string) {
	t.Helper()
	require.NotNil(t, result)
	require.True(t, result.IsError, "a retry contract must never turn the refused first response into success")
	require.True(t, metadataTransientRefusal(result), "only exact data-free typed refusals bypass successful freshness decoration")
	var body struct {
		Code      string         `json:"error_code"`
		Retriable bool           `json:"retriable"`
		Data      map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(result)), &body), "typed transient refusal must survive actual MCP result encoding: %s", resultText(result))
	require.Equal(t, code, body.Code)
	require.True(t, body.Retriable)
	require.Equal(t, "read_only", body.Data["retry_scope"])
	require.Equal(t, false, body.Data["delivery_unknown"])
}

func fmtReadSHA(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
