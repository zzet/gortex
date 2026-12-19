package mcp

import (
	"encoding/json"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func requireLocalizationHostContractMatchesVisible(
	t *testing.T,
	result *mcpgo.CallToolResult,
	envelope localizationExploreEnvelope,
) localizationHostEnvelope {
	t.Helper()
	require.NotNil(t, result)
	require.NotNil(t, result.Meta)
	host, ok := result.Meta.AdditionalFields[localizationHostMetaKey].(localizationHostEnvelope)
	require.True(t, ok, "authoritative localization metadata is missing")
	visible := localizationTerminalContract{Completion: envelope.Completion, Terminal: envelope.Terminal}
	visibleJSON, err := json.Marshal(visible)
	require.NoError(t, err)
	hostJSON, err := json.Marshal(host.Contract)
	require.NoError(t, err)
	require.JSONEq(t, string(visibleJSON), string(hostJSON))
	return host
}
