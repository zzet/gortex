//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"fmt"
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

func TestDiffContextInterleavesFilesRoundRobin(t *testing.T) {
	type diffReply struct {
		Files        []diffFileGroup `json:"files"`
		TotalFiles   int             `json:"total_files"`
		TotalSymbols int             `json:"total_symbols"`
		OmittedFiles int             `json:"omitted_files"`
		Truncated    bool            `json:"truncated"`
		NextCursor   string          `json:"next_cursor"`
	}
	callDiff := func(t *testing.T, srv *Server, args map[string]any) diffReply {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = args
		res, err := srv.handleDiffContext(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		var out diffReply
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
		return out
	}

	t.Run("unequal_files_every_changed_file_appears_on_page_1", func(t *testing.T) {
		dir, run, write := initDiffBudgetRepo(t)
		writeMany := func(ver string) {
			var big strings.Builder
			big.WriteString("package pkg\n\n")
			for i := 0; i < 40; i++ {
				fmt.Fprintf(&big, "func Big%02d() string { return %q }\n", i, fmt.Sprintf("%s-big-%02d", ver, i))
			}
			write("pkg/a_big.go", big.String())
			for f := 0; f < 20; f++ {
				write(fmt.Sprintf("pkg/b_%02d.go", f), fmt.Sprintf("package pkg\n\nfunc Small%02d() string { return %q }\n", f, fmt.Sprintf("%s-small-%02d", ver, f)))
			}
		}
		writeMany("base")
		run("add", ".")
		run("commit", "-m", "base")
		run("tag", "base-ref")
		writeMany("head")
		run("add", ".")
		run("commit", "-m", "head")

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 21, p1.TotalFiles)
		require.Equal(t, 60, p1.TotalSymbols)
		require.Equal(t, 0, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.NotEmpty(t, p1.NextCursor)
		require.Len(t, p1.Files, 21, "all 21 files must appear on page 1")
		require.Equal(t, "pkg/a_big.go", p1.Files[0].FilePath)
		require.Len(t, p1.Files[0].Symbols, 30)
		for f := 0; f < 20; f++ {
			require.Equal(t, fmt.Sprintf("pkg/b_%02d.go", f), p1.Files[f+1].FilePath)
			require.Len(t, p1.Files[f+1].Symbols, 1)
		}

		p2 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1.NextCursor})
		require.False(t, p2.Truncated)
		require.Equal(t, 0, p2.OmittedFiles)
		require.Empty(t, p2.NextCursor)
		require.Len(t, p2.Files, 1)
		require.Equal(t, "pkg/a_big.go", p2.Files[0].FilePath)
		require.Len(t, p2.Files[0].Symbols, 10)

		seen := make(map[string]bool, 60)
		for _, f := range append(p1.Files, p2.Files...) {
			for _, sym := range f.Symbols {
				require.False(t, seen[sym.ID], "duplicate symbol %s", sym.ID)
				seen[sym.ID] = true
			}
		}
		require.Len(t, seen, 60)
	})

	t.Run("equal_multi_symbol_files_round_robin_and_compact", func(t *testing.T) {
		srv, _, wantIDs := buildLargeDiffFixture(t, 120)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 4, p1.TotalFiles)
		require.Equal(t, 60, p1.TotalSymbols)
		require.Equal(t, 0, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.Len(t, p1.Files, 4)
		require.Len(t, p1.Files[0].Symbols, 13)
		require.Len(t, p1.Files[1].Symbols, 13)
		require.Len(t, p1.Files[2].Symbols, 12)
		require.Len(t, p1.Files[3].Symbols, 12)

		p2 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": p1.NextCursor})
		require.False(t, p2.Truncated)
		require.Equal(t, 0, p2.OmittedFiles)
		require.Len(t, p2.Files, 4)
		require.Len(t, p2.Files[0].Symbols, 2)
		require.Len(t, p2.Files[1].Symbols, 2)
		require.Len(t, p2.Files[2].Symbols, 3)
		require.Len(t, p2.Files[3].Symbols, 3)

		// Compact mode also distributes the 50-row cap across all 4 files and pages cleanly.
		cReq1 := mcplib.CallToolRequest{}
		cReq1.Params.Name = "diff_context"
		cReq1.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true}
		cRes1, err := srv.handleDiffContext(t.Context(), cReq1)
		require.NoError(t, err)
		require.False(t, cRes1.IsError, toolText(cRes1))
		cText1 := toolText(cRes1)
		require.Contains(t, cText1, "... truncated (60 total symbols, 0 of 4 files omitted, next_cursor=")
		for _, fp := range []string{"pkg/file1.go", "pkg/file2.go", "pkg/file3.go", "pkg/file4.go"} {
			require.Contains(t, cText1, fp+"::")
		}
		_, after, ok := strings.Cut(cText1, "next_cursor=")
		require.True(t, ok)
		cCur, _, ok := strings.Cut(after, ")")
		require.True(t, ok)

		cReq2 := mcplib.CallToolRequest{}
		cReq2.Params.Name = "diff_context"
		cReq2.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "compact": true, "cursor": cCur}
		cRes2, err := srv.handleDiffContext(t.Context(), cReq2)
		require.NoError(t, err)
		require.False(t, cRes2.IsError, toolText(cRes2))
		cLines1 := strings.Split(strings.TrimSpace(cText1), "\n")
		cLines2 := strings.Split(strings.TrimSpace(toolText(cRes2)), "\n")
		require.Len(t, cLines1, 51) // 50 symbol lines + 1 truncation line
		require.Len(t, cLines2, 10)
		var compactIDs []string
		for _, ln := range append(cLines1[:50], cLines2...) {
			id, _, _ := strings.Cut(ln, " ")
			compactIDs = append(compactIDs, id)
		}
		require.ElementsMatch(t, wantIDs, compactIDs)
	})

	t.Run("more_than_50_files_keeps_risk_then_path_priority", func(t *testing.T) {
		dir, run, write := initDiffBudgetRepo(t)
		writeRepo := func(ver string) {
			for f := 0; f < 54; f++ {
				write(fmt.Sprintf("pkg/a_low%02d.go", f), fmt.Sprintf(
					"package pkg\n\nfunc Low%02dA() string { return %q }\nfunc Low%02dB() string { return %q }\n",
					f, fmt.Sprintf("%s-%02d-a", ver, f), f, fmt.Sprintf("%s-%02d-b", ver, f),
				))
			}
			write("pkg/z_hot.go", fmt.Sprintf(
				"package pkg\n\nfunc HotA() string { return %q }\nfunc HotB() string { return HotA() + %q }\n",
				ver, ver,
			))
			var callers strings.Builder
			callers.WriteString("package pkg\n\n")
			for c := 0; c < 12; c++ {
				fmt.Fprintf(&callers, "func Caller%02d() string { return HotA() }\n", c)
			}
			write("pkg/callers.go", callers.String())
		}
		writeRepo("base")
		run("add", ".")
		run("commit", "-m", "base")
		run("tag", "base-ref")
		writeRepo("head")
		run("add", ".")
		run("commit", "-m", "head")

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.Equal(t, 55, p1.TotalFiles)
		require.Equal(t, 110, p1.TotalSymbols)
		require.Equal(t, 5, p1.OmittedFiles)
		require.True(t, p1.Truncated)
		require.Len(t, p1.Files, 50)
		require.Equal(t, "pkg/z_hot.go", p1.Files[0].FilePath, "higher-risk file must sort first even when alphabetically last")
		for _, f := range p1.Files {
			require.Len(t, f.Symbols, 1, "page 1 must take 1 declaration per file across the top 50 files")
		}

		var seen []string
		for _, f := range p1.Files {
			for _, sym := range f.Symbols {
				seen = append(seen, sym.ID)
			}
		}
		cur := p1.NextCursor
		for page := 1; cur != "" && page < 10; page++ {
			next := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0, "cursor": cur})
			require.Equal(t, 0, next.OmittedFiles, "page %d must report 0 unseen files once remaining 5 files are returned", page+1)
			for _, f := range next.Files {
				for _, sym := range f.Symbols {
					seen = append(seen, sym.ID)
				}
			}
			cur = next.NextCursor
		}
		require.Empty(t, cur)
		require.Len(t, seen, 110)
		uniq := make(map[string]bool, len(seen))
		for _, id := range seen {
			require.False(t, uniq[id], "duplicate symbol %s", id)
			uniq[id] = true
		}
	})

	t.Run("tight_max_bytes_interleaves_files", func(t *testing.T) {
		srv, _, wantIDs := buildLargeDiffFixture(t, 200)
		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2000})
		require.True(t, p1.Truncated)
		require.Equal(t, 0, p1.OmittedFiles)
		require.Len(t, p1.Files, 4, "tight budget page 1 must include symbols from all 4 files rather than starving later files")

		var seen []string
		for _, f := range p1.Files {
			for _, sym := range f.Symbols {
				seen = append(seen, sym.ID)
			}
		}
		cur := p1.NextCursor
		for page := 1; cur != "" && page < 40; page++ {
			next := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 2000, "cursor": cur})
			for _, f := range next.Files {
				for _, sym := range f.Symbols {
					seen = append(seen, sym.ID)
				}
			}
			cur = next.NextCursor
		}
		require.Empty(t, cur)
		require.Len(t, seen, len(wantIDs))
		require.ElementsMatch(t, wantIDs, seen)
	})

	t.Run("legacy_cursor_prefixes_rejected", func(t *testing.T) {
		srv, _, _ := buildLargeDiffFixture(t, 120)
		p1 := callDiff(t, srv, map[string]any{"scope": "compare", "base_ref": "base-ref", "max_bytes": 0})
		require.NotEmpty(t, p1.NextCursor)
		off, sig := decodeTaggedCursor(p1.NextCursor)
		require.True(t, strings.HasPrefix(sig, diffCursorModeRisk))
		hash := strings.TrimPrefix(sig, diffCursorModeRisk)

		for _, legacyPrefix := range []string{"r:", "p:"} {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "diff_context"
			req.Params.Arguments = map[string]any{
				"scope":     "compare",
				"base_ref":  "base-ref",
				"max_bytes": 0,
				"cursor":    encodeResumeCursor(off, legacyPrefix+hash),
			}
			res, err := srv.handleDiffContext(t.Context(), req)
			require.NoError(t, err)
			require.True(t, res.IsError, "legacy %q cursor must be invalidated", legacyPrefix)
			require.Contains(t, toolText(res), "cursor invalidated")
		}
	})
}
