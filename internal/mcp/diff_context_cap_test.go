package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// manyEditedFunctionsRepo commits files functions, one per file, each with a
// parameter and a local, then edits every one of them on the signature line
// and the local's line, so the diff overlaps the function, its parameter and
// its local.
func manyEditedFunctionsRepo(t *testing.T, files int) string {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)
	src := func(i, factor int, note string) string {
		return fmt.Sprintf("package pkg\n\nfunc Quote%02d(units int) int {%s\n\tbase := units * %d\n\treturn base + 1\n}\n", i, note, factor)
	}
	for i := range files {
		write(fmt.Sprintf("pkg/quote%02d.go", i), src(i, 100, ""))
	}
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")
	for i := range files {
		write(fmt.Sprintf("pkg/quote%02d.go", i), src(i, 101, " // revised"))
	}
	run("add", ".")
	run("commit", "-m", "change")
	return dir
}

func TestDiffContextCapCountsDeclarationsAndReportsOmittedFiles(t *testing.T) {
	for _, tc := range []struct {
		name          string
		files         int
		wantReturned  int
		wantTruncated bool
	}{
		// 32 edited functions fit under the 50-row cap once parameters and
		// locals stop taking rows of their own.
		{name: "32 files fit", files: 32, wantReturned: 32},
		// Past the cap the reply still counts every changed file.
		{name: "55 files truncate", files: 55, wantReturned: 50, wantTruncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := manyEditedFunctionsRepo(t, tc.files)
			g := graph.New()
			idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			kinds := map[graph.NodeKind]bool{}
			for _, n := range g.NodesInFilesByKind([]string{"pkg/quote00.go"}, []graph.NodeKind{graph.KindParam, graph.KindLocal}) {
				kinds[n.Kind] = true
			}
			require.True(t, kinds[graph.KindParam] && kinds[graph.KindLocal], "fixture must index a parameter and a local: %v", kinds)

			srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "format": "json"}
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, toolText(res))

			var got struct {
				Files        []diffFileGroup `json:"files"`
				TotalFiles   int             `json:"total_files"`
				OmittedFiles int             `json:"omitted_files"`
				Truncated    bool            `json:"truncated"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
			for _, f := range got.Files {
				for _, sym := range f.Symbols {
					require.NotContains(t, []string{string(graph.KindParam), string(graph.KindLocal)}, sym.Kind, "%s took a row of its own", sym.ID)
				}
			}
			require.Len(t, got.Files, tc.wantReturned)
			require.Equal(t, tc.files, got.TotalFiles, "total_files must count every changed file")
			require.Equal(t, tc.files-tc.wantReturned, got.OmittedFiles)
			require.Equal(t, tc.wantTruncated, got.Truncated)
		})
	}
}
