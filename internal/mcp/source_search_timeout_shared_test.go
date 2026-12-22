package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func sourceSearchTextContext(root string) context.Context {
	return withRequestView(context.Background(), &requestView{sourceScope: "text", viewRoot: root})
}

func callSourceSearchText(t *testing.T, srv *Server, ctx context.Context, args map[string]any) (*mcplib.CallToolResult, error) {
	t.Helper()
	return srv.handleSearchText(ctx, makeReq("search_text", args))
}

func stripQueryJSON(t *testing.T, payload map[string]any) string {
	t.Helper()
	copy := make(map[string]any, len(payload))
	for key, value := range payload {
		if key == "query" {
			continue
		}
		copy[key] = value
	}
	data, err := json.Marshal(copy)
	require.NoError(t, err)
	return string(data)
}
