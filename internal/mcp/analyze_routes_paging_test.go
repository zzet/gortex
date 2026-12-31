//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A routes answer cut by limit or by the byte budget names a cursor, and the
// pages it leads to hold every route once, in the order of the whole answer.
func TestAnalyzeRoutes_PagesHoldEveryRouteOnce(t *testing.T) {
	const routes = 60
	srv := newContractTierServer(t, graph.New())
	var want []string
	for i := range routes {
		path := fmt.Sprintf("/v1/items/%03d", i)
		id := "http::GET::" + path
		want = append(want, path)
		addContractNode(srv.graph, id, "http", map[string]any{"method": "GET", "path": path})
		addHandlesRouteEdge(srv.graph, fmt.Sprintf("handlers/items.go::Item%03d", i), id, "handlers/items.go", i+1)
	}

	compactPath := regexp.MustCompile(`(?m)^http GET +(\S+)`)
	compactNext := regexp.MustCompile(`truncated \(60 total, next_cursor=(\S+)\)`)
	read := map[string]func(t *testing.T, text string) (paths []string, next string){
		"json": func(t *testing.T, text string) (paths []string, next string) {
			var out struct {
				Routes []struct {
					Path string `json:"path"`
				} `json:"routes"`
				Total     int    `json:"total"`
				Truncated bool   `json:"truncated"`
				Next      string `json:"next_cursor"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &out))
			require.Equal(t, routes, out.Total, "total counts every page")
			require.Equal(t, out.Next != "", out.Truncated)
			for _, r := range out.Routes {
				paths = append(paths, r.Path)
			}
			return paths, out.Next
		},
		"gcx": func(t *testing.T, text string) (paths []string, next string) {
			dec := wire.NewDecoder(strings.NewReader(text))
			header, err := dec.Header()
			require.NoError(t, err)
			rows, err := dec.All()
			require.NoError(t, err)
			for _, r := range rows {
				paths = append(paths, r["Path"])
			}
			next = header.Meta["next_cursor"]
			if next != "" {
				require.Equal(t, fmt.Sprint(routes), header.Meta["total"])
			}
			return paths, next
		},
		"compact": func(_ *testing.T, text string) (paths []string, next string) {
			for _, m := range compactPath.FindAllStringSubmatch(text, -1) {
				paths = append(paths, m[1])
			}
			if m := compactNext.FindStringSubmatch(text); m != nil {
				next = m[1]
			}
			return paths, next
		},
	}
	for _, tc := range []struct {
		name, format string
		args         map[string]any
		pages        int // 0: more than one
	}{
		{"json whole", "json", map[string]any{"max_bytes": 1 << 20}, 1},
		{"json limit", "json", map[string]any{"limit": 25}, 3},
		{"json limit that fits exactly", "json", map[string]any{"limit": 30}, 2},
		{"json budget", "json", map[string]any{"max_bytes": 2000}, 0},
		{"json budget under limit", "json", map[string]any{"max_bytes": 2000, "limit": 25}, 0},
		{"gcx whole", "gcx", map[string]any{"max_bytes": 1 << 20}, 1},
		{"gcx limit", "gcx", map[string]any{"limit": 25}, 3},
		{"gcx budget", "gcx", map[string]any{"max_bytes": 1000}, 0},
		{"gcx budget under limit", "gcx", map[string]any{"max_bytes": 1000, "limit": 25}, 0},
		{"compact limit", "compact", map[string]any{"limit": 25}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"kind": "routes", "format": tc.format}
			if tc.format == "compact" {
				args = map[string]any{"kind": "routes", "compact": true}
			}
			for key, value := range tc.args {
				args[key] = value
			}
			var got []string
			pages := 0
			for {
				req := mcplib.CallToolRequest{}
				req.Params.Name = "analyze"
				req.Params.Arguments = args
				res, err := srv.handleAnalyze(t.Context(), req)
				require.NoError(t, err)
				require.False(t, res.IsError, "%s", resultText(res))
				text := resultText(res)
				if budget, ok := tc.args["max_bytes"].(int); ok {
					require.LessOrEqual(t, len(text), budget)
				}
				paths, next := read[tc.format](t, text)
				require.NotEmpty(t, paths)
				got = append(got, paths...)
				pages++
				if next == "" {
					break
				}
				require.LessOrEqual(t, pages, routes, "the cursor must move on")
				args["cursor"] = next
			}
			require.Equal(t, want, got)
			if tc.pages > 0 {
				require.Equal(t, tc.pages, pages)
			} else {
				require.Greater(t, pages, 1)
			}
		})
	}
}
