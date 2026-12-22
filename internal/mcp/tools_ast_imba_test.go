//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestSearchAST_Imba(t *testing.T) {
	for _, tc := range []struct{ language, file, source string }{
		{"imba", "view.imba", "export def render\n  draw()\n"},
		{"imba", "view.imba2", "def render\n\tdraw()\n"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			srv, _ := setupTestServer(t)
			file := writeTempGoFile(t, srv, tc.file, tc.source)
			srv.graph.AddNode(&graph.Node{
				ID: file, Kind: graph.KindFile, Name: file, FilePath: file,
				Language: tc.language, StartLine: 1, EndLine: 3,
			})
			srv.graph.AddNode(&graph.Node{
				ID: file + "::render", Kind: graph.KindFunction, Name: "render", FilePath: file,
				Language: tc.language, StartLine: 1, EndLine: 3,
			})
			out := callSearchAST(t, srv, map[string]any{
				"pattern": "(call_expression) @match", "language": tc.language,
			})
			if got, _ := out["total"].(float64); got != 1 {
				t.Fatalf("expected one call, got %v", out)
			}
			match := out["matches"].([]any)[0].(map[string]any)
			if match["symbol_id"] != file+"::render" {
				t.Errorf("expected render to enclose the call, got %v", match)
			}
		})
	}
}
