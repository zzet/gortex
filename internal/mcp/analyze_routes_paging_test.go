//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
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
			require.Equal(t, fmt.Sprint(len(rows)), header.Meta["rows"], "rows counts this page")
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
		{"json small budget", "json", map[string]any{"max_bytes": 1500}, 0},
		{"json budget under limit", "json", map[string]any{"max_bytes": 2000, "limit": 25}, 0},
		{"gcx whole", "gcx", map[string]any{"max_bytes": 1 << 20}, 1},
		{"gcx limit", "gcx", map[string]any{"limit": 25}, 3},
		{"gcx budget", "gcx", map[string]any{"max_bytes": 1000}, 0},
		{"gcx budget under limit", "gcx", map[string]any{"max_bytes": 1000, "limit": 25}, 0},
		{"compact whole", "compact", map[string]any{"max_bytes": 1 << 20}, 1},
		{"compact limit", "compact", map[string]any{"limit": 25}, 3},
		{"compact budget", "compact", map[string]any{"max_bytes": 900}, 0},
		{"compact budget under limit", "compact", map[string]any{"max_bytes": 900, "limit": 25}, 0},
		{"compact token budget", "compact", map[string]any{"max_tokens": 200}, 0},
		{"gcx token budget", "gcx", map[string]any{"max_tokens": 200}, 0},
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
				res := analyzeRoutesAsServed(t, srv, req, graphview.StateComplete)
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

// A budget too small for one row is refused with the size that is enough: an
// empty page would name the cursor it was read from.
func TestAnalyzeRoutes_BudgetUnderOneRowIsAnError(t *testing.T) {
	srv := newContractTierServer(t, graph.New())
	for i := range 20 {
		id := fmt.Sprintf("http::GET::/v1/items/%03d", i)
		addContractNode(srv.graph, id, "http", map[string]any{"method": "GET", "path": fmt.Sprintf("/v1/items/%03d", i)})
		addHandlesRouteEdge(srv.graph, fmt.Sprintf("handlers/items.go::Item%03d", i), id, "handlers/items.go", i+1)
	}
	needs := regexp.MustCompile(`max_bytes of at least (\d+)`)
	for _, state := range []graphview.CapabilityState{graphview.StateComplete, graphview.StateBuilding} {
		for _, args := range []map[string]any{
			{"format": "json"}, {"format": "toon"}, {"format": "gcx"}, {"compact": true},
		} {
			t.Run(fmt.Sprint(state, args), func(t *testing.T) {
				call := func(maxBytes int) *mcplib.CallToolResult {
					args["kind"], args["max_bytes"] = "routes", maxBytes
					req := mcplib.CallToolRequest{}
					req.Params.Name = "analyze"
					req.Params.Arguments = args
					return analyzeRoutesAsServed(t, srv, req, state)
				}
				res := call(70)
				require.True(t, res.IsError, "%s", resultText(res))
				found := needs.FindStringSubmatch(resultText(res))
				require.NotNil(t, found, "%s", resultText(res))
				enough, err := strconv.Atoi(found[1])
				require.NoError(t, err)
				res = call(enough)
				require.False(t, res.IsError, "%s", resultText(res))
				require.Contains(t, resultText(res), "/v1/items/000")
				require.LessOrEqual(t, len(resultText(res)), enough)
				// Every budget from there on is kept, not only this one.
				for budget := enough; budget < enough+400; budget += 7 {
					require.LessOrEqual(t, len(resultText(call(budget))), budget)
				}
			})
		}
	}
}

// analyzeRoutesAsServed answers req with the contract analysis fields that the
// server adds to the finished page, which count against its byte budget too.
func analyzeRoutesAsServed(t *testing.T, srv *Server, req mcplib.CallToolRequest, state graphview.CapabilityState) *mcplib.CallToolResult {
	t.Helper()
	status := &contractConsumerStatus{mode: contractConsumerRequired, state: state, fresh: true, consulted: true}
	ctx := context.WithValue(t.Context(), contractConsumerContextKey{}, status)
	res, err := srv.handleAnalyze(ctx, req)
	require.NoError(t, err)
	return decorateContractConsumerResult(ctx, res)
}
