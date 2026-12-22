package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// searchSymbolsVisibilityAnswer is the part of a search_symbols answer the
// visibility claim is about: the typed page and the raw content section that
// rides beside it when the page is empty.
type searchSymbolsVisibilityAnswer struct {
	Results []struct {
		Name string `json:"name"`
		File string `json:"file_path"`
	} `json:"results"`
	ContentMatches *struct {
		Matches []struct {
			Path string `json:"path"`
			Text string `json:"text"`
		} `json:"matches"`
	} `json:"content_matches"`
}

func (w *worktreeSearchStack) searchSymbols(t *testing.T, cwd, query string) searchSymbolsVisibilityAnswer {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": query}
	ctx := WithSessionCWD(WithSessionID(context.Background(), wtSearchSession), cwd)
	res, err := w.srv.wrapToolHandler(w.srv.handleSearchSymbols)(ctx, req)
	if err != nil {
		t.Fatalf("search_symbols %q from %s: %v", query, cwd, err)
	}
	text := viewResultText(t, res)
	if res.IsError {
		t.Fatalf("search_symbols %q from %s was refused: %s", query, cwd, text)
	}
	var answer searchSymbolsVisibilityAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatalf("decode search_symbols %q: %v\n%s", query, err, text)
	}
	return answer
}
