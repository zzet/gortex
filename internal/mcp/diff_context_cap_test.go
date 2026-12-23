//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func TestReviewDiffContextScopeSelection(t *testing.T) {
	dir, run, write := initDiffBudgetRepo(t)
	write("feature.go", "package p\n\nfunc Feature() int { return 1 }\n")
	write("guide.md", "# Published guide\n")
	run("add", ".")
	run("commit", "-m", "base")
	write("feature.go", "package p\n\nfunc Feature() int { return 2 }\n")
	run("commit", "-am", "feature")
	write("staged.go", "package p\n\nfunc Staged() {}\n")
	run("add", "staged.go")
	write("guide.md", "# Unrelated working notes\n")
	srv := indexedSiblingServer(t, dir)

	call := func(t *testing.T, scope, base string) *mcplib.CallToolResult {
		t.Helper()
		options := map[string]any{"max_tokens": 1900}
		args := map[string]any{
			"operation": "diff_context",
			"options":   options,
			"output":    map[string]any{"format": "json"},
		}
		if base != "" {
			options["base_ref"] = base
		}
		if scope != "" {
			args["source"] = map[string]any{"scope": scope}
		}
		res, err := srv.handleFacade(t.Context(), "review", makeReq("review", args))
		require.NoError(t, err)
		return res
	}

	for _, tc := range []struct {
		name, scope, base string
		wantFiles         []string
	}{
		{"implicit compare", "", "HEAD^", []string{"feature.go"}},
		{"padded ref", "", "  HEAD^\t", []string{"feature.go"}},
		{"blank ref", "", " \t ", []string{"guide.md"}},
		{"blank ref with staged scope", "staged", " ", []string{"staged.go"}},
		{"explicit compare", "compare", "HEAD^", []string{"feature.go"}},
		{"compare defaults to main at HEAD", "compare", "", nil},
		{"default", "", "", []string{"guide.md"}},
		{"unstaged", "unstaged", "", []string{"guide.md"}},
		{"staged", "staged", "", []string{"staged.go"}},
		{"all", "all", "", []string{"guide.md", "staged.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, tc.scope, tc.base)
			require.False(t, res.IsError, toolText(res))
			var got struct {
				Files []diffFileGroup `json:"files"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
			var paths []string
			for _, file := range got.Files {
				paths = append(paths, file.FilePath)
			}
			require.ElementsMatch(t, tc.wantFiles, paths)
			if strings.TrimSpace(tc.base) != "" {
				require.Len(t, got.Files[0].Symbols, 1)
				require.Equal(t, "Feature", got.Files[0].Symbols[0].Name)
			}
		})
	}

	for _, scope := range []string{"unstaged", "staged", "all"} {
		res := call(t, scope, "main")
		require.True(t, res.IsError, scope)
		require.Contains(t, toolText(res), "base_ref")
		require.Contains(t, toolText(res), "compare")
	}
	require.True(t, call(t, "typo", "").IsError, "an unknown scope must not fall back to unstaged")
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
