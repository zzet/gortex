package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graphview"
)

// newSearchTextRequest is one search_text call with nothing but a query on it.
func newSearchTextRequest(query string) mcplib.CallToolRequest {
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_text"
	req.Params.Arguments = map[string]any{"query": query}
	return req
}

// searchTextMatchPaths reads the paths a search_text answer reported.
func searchTextMatchPaths(t *testing.T, res *mcplib.CallToolResult) []string {
	t.Helper()
	var obj struct {
		Matches []struct {
			Path string `json:"path"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(viewResultText(t, res)), &obj); err != nil {
		t.Fatalf("unmarshal search_text result: %v\n%s", err, viewResultText(t, res))
	}
	out := make([]string, 0, len(obj.Matches))
	for _, m := range obj.Matches {
		out = append(out, m.Path)
	}
	return out
}

// assertNamesTextCapability pins that a refusal is legible as the one it is:
// the capability the view cannot serve, by name.
func assertNamesTextCapability(t *testing.T, res *mcplib.CallToolResult) {
	t.Helper()
	assertToolError(t, res, string(graphview.CodeCapabilityUnavailable))
	if text := viewResultText(t, res); !strings.Contains(text, string(graphview.CapSearchText)) {
		t.Errorf("the refusal does not name the capability:\n%s", text)
	}
}
