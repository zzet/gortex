//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// All filters select the same 8,192 files. The literal-directory case is the
// streaming control. A rare hit keeps the result size and enrichment equal.
func BenchmarkSearchTextBroadPaths(b *testing.B) {
	root := b.TempDir()
	const files = 8192
	known := make(map[string]int64, files)
	body := []byte("package sample\n" + strings.Repeat("// ordinary Go source line\n", 40))
	const needle = "RareSearchBenchmarkMarker"
	for i := range files {
		name := fmt.Sprintf("pkg/%03d/f%04d.go", i/64, i)
		file := filepath.Join(root, name)
		if i%64 == 0 {
			require.NoError(b, os.MkdirAll(filepath.Dir(file), 0o755))
		}
		if i == files-1 {
			body = append(body, "// "+needle+"\n"...)
		}
		require.NoError(b, os.WriteFile(file, body, 0o644))
		known[name] = 1
	}
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(root)
	idx.SetFileMtimes(known)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	for range 3 {
		require.Len(b, idx.GrepText(b.Context(), needle, 10), 1)
	}
	for _, tc := range []struct{ name, filter string }{
		{"unscoped", ""}, {"all", "**"}, {"go", "**/*.go"}, {"stream", "pkg/**/*.go"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			options := map[string]any{"limit": 10}
			if tc.filter != "" {
				options["path"] = tc.filter
			}
			args := map[string]any{"operation": "text", "query": needle, "options": options}
			req := makeReq("search", args)
			b.ReportAllocs()
			for b.Loop() {
				res, err := srv.handleFacade(b.Context(), "search", req)
				if err != nil || res.IsError || !strings.Contains(toolResultText(res), "f8191.go") {
					b.Fatalf("wrong result for %q: %v, %v", tc.filter, res, err)
				}
			}
		})
	}
}
