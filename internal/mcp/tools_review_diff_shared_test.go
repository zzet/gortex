package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/review"
)

type reviewDiffOut struct {
	Verdict  string               `json:"verdict"`
	Summary  string               `json:"summary"`
	Total    int                  `json:"total"`
	Checks   *review.ReviewChecks `json:"checks"`
	Comments []struct {
		File     string `json:"file"`
		Line     int    `json:"line"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
		Rule     string `json:"rule"`
		Category string `json:"category"`
		Source   string `json:"source"`
	} `json:"comments"`
	FileRisk []review.FileRisk `json:"file_risk"`
}

func decodeReviewDiff(t *testing.T, res *mcplib.CallToolResult) reviewDiffOut {
	t.Helper()
	require.False(t, res.IsError, "review errored: %s", toolText(res))
	var out reviewDiffOut
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	return out
}

type reviewPackDiffOut struct {
	Verdict        string               `json:"verdict"`
	Summary        string               `json:"summary"`
	Total          int                  `json:"total"`
	Checks         *review.ReviewChecks `json:"checks"`
	ChangedSymbols []classifiedSymbol   `json:"changed_symbols"`
	FileRisk       []review.FileRisk    `json:"file_risk"`
	Findings       []inlineComment      `json:"findings"`
	Pack           *review.ReviewPack   `json:"pack"`
}

func decodeReviewPackDiff(t *testing.T, res *mcplib.CallToolResult) reviewPackDiffOut {
	t.Helper()
	require.False(t, res.IsError, "review_pack errored: %s", toolText(res))
	var out reviewPackDiffOut
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	return out
}

func initReviewDiffGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGitT(t, dir, "init", "-b", "main")
	runGitT(t, dir, "config", "user.email", "t@t")
	runGitT(t, dir, "config", "user.name", "t")
	runGitT(t, dir, "config", "diff.mnemonicPrefix", "false")
	runGitT(t, dir, "config", "diff.noprefix", "false")
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
	}
	runGitT(t, dir, "add", ".")
	runGitT(t, dir, "commit", "-m", "base")
	runGitT(t, dir, "tag", "base-ref")
	return dir
}

func callReviewPackCtx(t *testing.T, ctx context.Context, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "review_pack"
	req.Params.Arguments = args
	res, err := srv.handleReviewPack(ctx, req)
	require.NoError(t, err)
	return res
}
