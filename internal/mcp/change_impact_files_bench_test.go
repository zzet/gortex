//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// One operation is a full 15-file pre-edit pass, not one RPC. Exercise the
// facade (including selection, freshness and serialization) without transport.
func BenchmarkChangeImpactFiles(b *testing.B) {
	for _, backend := range []string{"sqlite", "memory"} {
		for _, shared := range []bool{true, false} {
			b.Run(fmt.Sprintf("%s/shared=%t", backend, shared), func(b *testing.B) {
				g := impactBenchStore(b, backend)
				var files []string
				for i := range 15 {
					path := fmt.Sprintf("file%d.go", i)
					files = append(files, path)
					caller := i
					if shared {
						caller = 0
					}
					for j := range 4 {
						id := fmt.Sprintf("%s::F%d", path, j)
						g.AddNode(&graph.Node{ID: id, Name: fmt.Sprintf("F%d", j), FilePath: path, Kind: graph.KindFunction})
						for depth := range 3 {
							name := fmt.Sprintf("Caller%d_%d_%d", caller, j, depth)
							from := name + ".go::" + name
							if !shared || i == 0 {
								g.AddNode(&graph.Node{ID: from, Name: name, FilePath: name + ".go", Kind: graph.KindFunction})
							}
							if depth == 0 || !shared || i == 0 {
								g.AddEdge(&graph.Edge{From: from, To: id, Kind: graph.EdgeCalls, Confidence: 1})
							}
							id = from
						}
					}
				}
				s := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
				for _, mode := range []string{"separate", "batch"} {
					b.Run(mode, func(b *testing.B) {
						var requests []mcp.CallToolRequest
						add := func(target map[string]any) {
							requests = append(requests, makeReq("change", map[string]any{"operation": "impact", "target": target, "output": map[string]any{"format": "json", "summary_only": true, "max_bytes": 0}}))
						}
						want := 12
						if mode == "batch" {
							add(map[string]any{"files": files})
							if !shared {
								want *= len(files)
							}
						} else {
							for _, file := range files {
								add(map[string]any{"file": file})
							}
						}
						var result *mcp.CallToolResult
						b.ReportAllocs()
						for b.Loop() {
							for _, req := range requests {
								var err error
								result, err = s.handleFacade(b.Context(), "change", req)
								if err != nil || result.IsError {
									b.Fatalf("%v: %s", err, toolResultText(result))
								}
							}
						}
						var p struct {
							Complete bool `json:"complete"`
							Total    int  `json:"total_affected"`
						}
						if json.Unmarshal([]byte(toolResultText(result)), &p) != nil || !p.Complete || p.Total != want {
							b.Fatalf("wrong impact, want %d: %s", want, toolResultText(result))
						}
					})
				}
			})
		}
	}
}
