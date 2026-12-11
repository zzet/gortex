package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// slowImpactReader wraps a graph.Reader without implementing graph.Store so
// AnalyzeImpactContext runs fillImpactLive and hits GetInEdgesByNodeIDsContext,
// where each call sleeps for delay (honoring ctx cancellation).
type slowImpactReader struct {
	graph.Reader
	delay time.Duration
	calls atomic.Int64
}

func (r *slowImpactReader) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	r.calls.Add(1)
	if r.delay > 0 {
		timer := time.NewTimer(r.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	all := r.Reader.GetInEdgesByNodeIDs(ids)
	out := make(map[string][]*graph.Edge, len(all))
	count := 0
	for _, id := range ids {
		for _, edge := range all[id] {
			if count >= limit {
				return out, true, nil
			}
			out[id] = append(out[id], edge)
			count++
		}
	}
	return out, false, nil
}

// multiFileDiffRepo creates a git repository with n changed Go files between
// tag "base-ref" and HEAD, plus an unchanged callers file with two callers into
// File1 so File1 carries MEDIUM risk while Files 2..n carry LOW risk.
func multiFileDiffRepo(t *testing.T, n int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.mnemonicPrefix", "false")
	run("config", "diff.noprefix", "false")

	write := func(rel, src string) {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}

	files := make([]string, n)
	for i := range n {
		rel := fmt.Sprintf("pkg/f%d.go", i+1)
		files[i] = rel
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\treturn %d\n}\n", i+1, i+1))
	}
	// Two direct callers of Fn1 lift pkg/f1.go to MEDIUM risk (directDeps >= 2).
	write("pkg/callers.go", "package pkg\n\nfunc CallerA() int {\n\treturn Fn1()\n}\n\nfunc CallerB() int {\n\treturn Fn1()\n}\n")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	for i, rel := range files {
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\tv := %d\n\treturn v\n}\n", i+1, i+10))
	}
	run("add", ".")
	run("commit", "-m", "change")
	return dir, files
}

func TestDiffImpactPhaseBudget(t *testing.T) {
	t.Run("no deadline uses max budget", func(t *testing.T) {
		got := diffImpactPhaseBudget(context.Background(), 3*time.Second)
		require.Equal(t, 3*time.Second, got)
	})

	t.Run("spacious deadline capped at max budget", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		got := diffImpactPhaseBudget(ctx, 3*time.Second)
		require.Equal(t, 3*time.Second, got)
	})

	t.Run("tight deadline leaves serialization reserve", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		got := diffImpactPhaseBudget(ctx, 3*time.Second)
		require.Greater(t, got, time.Second)
		require.LessOrEqual(t, got, 1500*time.Millisecond)
	})

	t.Run("expired deadline returns zero", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		got := diffImpactPhaseBudget(ctx, 3*time.Second)
		require.Zero(t, got)
	})
}

func TestDiffContextAndPRReviewContextShareOneImpactBudget(t *testing.T) {
	const fileCount = 6
	dir, files := multiFileDiffRepo(t, fileCount)

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	// 1. Baseline with no budget pressure: per-file risks are complete and exact.
	baseDiffReq := mcplib.CallToolRequest{}
	baseDiffReq.Params.Name = "diff_context"
	baseDiffReq.Params.Arguments = map[string]any{
		"scope":    "compare",
		"base_ref": "base-ref",
		"format":   "json",
	}
	baseDiffRes, err := srv.handleDiffContext(t.Context(), baseDiffReq)
	require.NoError(t, err)
	require.False(t, baseDiffRes.IsError, toolText(baseDiffRes))

	var baseDiff struct {
		Files    []diffFileGroup `json:"files"`
		Complete bool            `json:"complete"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolText(baseDiffRes)), &baseDiff))
	require.True(t, baseDiff.Complete, "unpressured diff_context must be complete")
	require.Len(t, baseDiff.Files, fileCount)
	baseRisks := make(map[string]string, fileCount)
	for _, fg := range baseDiff.Files {
		baseRisks[fg.FilePath] = fg.Risk
	}
	require.Equal(t, "MEDIUM", baseRisks[files[0]], "f1.go with two callers stays MEDIUM")
	for _, f := range files[1:] {
		require.Equal(t, "LOW", baseRisks[f], "%s with no callers stays LOW", f)
	}

	basePRReq := mcplib.CallToolRequest{}
	basePRReq.Params.Name = "pr_review_context"
	basePRReq.Params.Arguments = map[string]any{
		"scope":        "compare",
		"base_ref":     "base-ref",
		"sections":     "diff_context",
		"verify":       false,
		"audit_config": false,
		"format":       "json",
	}
	basePRRes, err := srv.handlePRReviewContext(t.Context(), basePRReq)
	require.NoError(t, err)
	require.False(t, basePRRes.IsError, toolText(basePRRes))

	var basePR struct {
		Complete    bool                `json:"complete"`
		DiffContext []diffContextSymbol `json:"diff_context"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolText(basePRRes)), &basePR))
	require.True(t, basePR.Complete, "unpressured pr_review_context must be complete")
	require.Len(t, basePR.DiffContext, fileCount)
	for _, sym := range basePR.DiffContext {
		require.Equal(t, baseRisks[sym.File], sym.Risk, "pr_review_context risk must match baseline for %s", sym.File)
	}

	// 2. Slow reader over 6 changed files under a tight shared budget:
	//    one impact budget bounds the whole loop instead of multiplying per file,
	//    unscored files are marked UNKNOWN (never LOW), and complete is false.
	origBudget := diffImpactMaxBudget
	diffImpactMaxBudget = 150 * time.Millisecond
	t.Cleanup(func() { diffImpactMaxBudget = origBudget })

	slow := &slowImpactReader{Reader: g, delay: 120 * time.Millisecond}
	slowCtx := withRequestView(t.Context(), &requestView{
		kind:     requestViewKindWorktree,
		viewRoot: dir,
		reader:   slow,
	})

	t.Run("diff_context stops past shared budget", func(t *testing.T) {
		slow.calls.Store(0)
		res, err := srv.handleDiffContext(slowCtx, baseDiffReq)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Files    []diffFileGroup `json:"files"`
			Complete bool            `json:"complete"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		require.False(t, got.Complete, "exhausted budget must mark diff_context incomplete")
		require.Len(t, got.Files, fileCount)

		// No further walks run once the shared budget expires.
		require.Less(t, slow.calls.Load(), int64(fileCount), "shared budget must stop before walking all %d files", fileCount)

		unknownCount := 0
		for _, fg := range got.Files {
			if fg.Risk == riskUnknown {
				unknownCount++
			}
		}
		require.GreaterOrEqual(t, unknownCount, fileCount-2, "unscored files must be marked UNKNOWN, never LOW: %+v", got.Files)
		// Any unscored file must never fall back to LOW (files[2:] were not reached).
		for _, fg := range got.Files {
			if fg.FilePath == files[fileCount-1] {
				require.Equal(t, riskUnknown, fg.Risk, "tail file past budget must be UNKNOWN, never LOW")
			}
		}
	})

	t.Run("pr_review_context sections=diff_context shares one budget", func(t *testing.T) {
		slow.calls.Store(0)
		res, err := srv.handlePRReviewContext(slowCtx, basePRReq)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Verdict     string              `json:"verdict"`
			Complete    bool                `json:"complete"`
			Impact      *prReviewImpact     `json:"impact"`
			DiffContext []diffContextSymbol `json:"diff_context"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		require.False(t, got.Complete, "exhausted budget must mark pr_review_context incomplete")
		require.NotEqual(t, prReviewPass, got.Verdict, "incomplete impact must not report PASS")
		require.Len(t, got.DiffContext, fileCount)

		// Composite + per-file walks share the single budget (would be >= 7 calls if renewed per file).
		require.Less(t, slow.calls.Load(), int64(fileCount), "shared budget must stop before walking all %d files", fileCount)

		unknownCount := 0
		for _, sym := range got.DiffContext {
			if sym.Risk == riskUnknown {
				unknownCount++
			}
		}
		require.GreaterOrEqual(t, unknownCount, fileCount-2, "unscored files in pr_review_context must be UNKNOWN: %+v", got.DiffContext)
	})

	t.Run("request deadline reserve bounds impact before request expires", func(t *testing.T) {
		// Restore the full 3 s cap so only the request deadline minus
		// serialization reserve caps the impact phase.
		diffImpactMaxBudget = defaultDiffImpactBudget
		t.Cleanup(func() { diffImpactMaxBudget = 150 * time.Millisecond })

		// 9 total depth calls across composite (2) + f1 (2) + f2..f6 (5) at 150 ms
		// each would take 1350 ms unbounded. A 1200 ms request deadline reserves
		// 300 ms for serialization, capping impact at 900 ms so the call returns
		// cleanly before the request deadline with unscored files marked UNKNOWN.
		slowReserve := &slowImpactReader{Reader: g, delay: 150 * time.Millisecond}
		reserveBaseCtx := withRequestView(t.Context(), &requestView{
			kind:     requestViewKindWorktree,
			viewRoot: dir,
			reader:   slowReserve,
		})
		reqCtx, cancel := context.WithTimeout(reserveBaseCtx, 1200*time.Millisecond)
		defer cancel()

		// Use explicit ids to avoid git-subprocess variance on slow CI runners.
		ids := fmt.Sprintf("%s::Fn1,%s::Fn2,%s::Fn3,%s::Fn4,%s::Fn5,%s::Fn6",
			files[0], files[1], files[2], files[3], files[4], files[5])
		req := mcplib.CallToolRequest{}
		req.Params.Name = "pr_review_context"
		req.Params.Arguments = map[string]any{
			"ids":          ids,
			"sections":     "diff_context",
			"verify":       false,
			"audit_config": false,
			"format":       "json",
		}

		res, err := srv.handlePRReviewContext(reqCtx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, "serialization reserve must allow response before request deadline: %s", toolText(res))

		var got struct {
			Complete    bool                `json:"complete"`
			DiffContext []diffContextSymbol `json:"diff_context"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		require.False(t, got.Complete, "request-derived budget expiry must mark response incomplete")
		require.Less(t, slowReserve.calls.Load(), int64(9), "shared budget must stop before composite + all per-file walks")

		unknownCount := 0
		for _, sym := range got.DiffContext {
			if sym.Risk == riskUnknown {
				unknownCount++
			}
		}
		require.GreaterOrEqual(t, unknownCount, 1, "at least one unscored file must be marked UNKNOWN: %+v", got.DiffContext)
	})
}
