package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/gortexhq/gcx-go"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// slowImpactReader wraps a graph.Reader without implementing graph.Store so
// AnalyzeImpactContext runs fillImpactLive and hits GetInEdgesByNodeIDsContext.
// When stallAt > 0, calls before stallAt return immediately and calls at or
// after stallAt block until ctx expires. Otherwise each call sleeps for delay
// (honoring ctx cancellation).
type slowImpactReader struct {
	graph.Reader
	delay   time.Duration
	stallAt int64
	calls   atomic.Int64
}

func (r *slowImpactReader) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	return readSelectedReviewFileVersions(ctx, r.Reader, keys)
}

func (r *slowImpactReader) SearchMutationRevision() (uint64, bool) {
	return readerSearchMutationRevision(r.Reader)
}

func (r *slowImpactReader) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	n := r.calls.Add(1)
	if r.stallAt > 0 {
		if n >= r.stallAt {
			<-ctx.Done()
			return nil, true, ctx.Err()
		}
	} else if r.delay > 0 {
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
	all := r.GetInEdgesByNodeIDs(ids)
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

func initDiffBudgetRepo(t *testing.T) (string, func(args ...string), func(rel, src string)) {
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
	return dir, run, write
}

// multiFileDiffRepo creates a git repository with n changed Go files between
// tag "base-ref" and HEAD. When withCallers is true, an unchanged callers file
// adds two direct callers into File1 so File1 carries MEDIUM risk while
// Files 2..n carry LOW risk.
func multiFileDiffRepo(t *testing.T, n int, withCallers bool) (string, []string) {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)

	files := make([]string, n)
	for i := range n {
		rel := fmt.Sprintf("pkg/f%d.go", i+1)
		files[i] = rel
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\treturn %d\n}\n", i+1, i+1))
	}
	if withCallers {
		// Two direct callers of Fn1 lift pkg/f1.go to MEDIUM risk (directDeps >= 2).
		write("pkg/callers.go", "package pkg\n\nfunc CallerA() int {\n\treturn Fn1()\n}\n\nfunc CallerB() int {\n\treturn Fn1()\n}\n")
	}
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	for i, rel := range files {
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\treturn %d\n}\n", i+1, i+10))
	}
	run("add", ".")
	run("commit", "-m", "change")
	return dir, files
}

// hubDiffRepo creates a git repository with one changed Go file (pkg/hub.go)
// whose Hub function has callerCount direct callers in an unchanged file.
func hubDiffRepo(t *testing.T, callerCount int) string {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)

	write("pkg/hub.go", "package pkg\n\nfunc Hub() int {\n\treturn 1\n}\n")
	var callers strings.Builder
	callers.WriteString("package pkg\n")
	for i := range callerCount {
		fmt.Fprintf(&callers, "\nfunc Caller%02d() int {\n\treturn Hub()\n}\n", i+1)
	}
	write("pkg/callers.go", callers.String())
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	write("pkg/hub.go", "package pkg\n\nfunc Hub() int {\n\treturn 2\n}\n")
	run("add", ".")
	run("commit", "-m", "change")
	return dir
}

func requireCompleteFalse(t *testing.T, complete *bool, msgAndArgs ...any) {
	t.Helper()
	require.NotNil(t, complete, "expected complete field to be present in JSON")
	require.False(t, *complete, msgAndArgs...)
}

func decodePRReviewGCXSummary(t *testing.T, payload string) map[string]string {
	t.Helper()
	dec := wire.NewDecoder(strings.NewReader(payload))
	h, err := dec.Header()
	require.NoError(t, err)
	require.Equal(t, "pr_review_context.summary", h.Tool)
	require.Contains(t, h.Fields, "complete")
	rows, err := dec.All()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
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

	t.Run("withDiffImpactBudget honors caller-sized cap", func(t *testing.T) {
		walkCtx, cancel := withDiffImpactBudget(context.Background(), 120*time.Millisecond)
		defer cancel()
		dl, ok := walkCtx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(dl), 120*time.Millisecond)

		zeroCtx, cancelZero := withDiffImpactBudget(context.Background(), 0)
		defer cancelZero()
		require.Error(t, zeroCtx.Err())
	})
}

func TestDiffContextAndPRReviewContextShareOneImpactBudget(t *testing.T) {
	const fileCount = 6
	dir, files := multiFileDiffRepo(t, fileCount, true)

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

	baseGCXReq := mcplib.CallToolRequest{}
	baseGCXReq.Params.Name = "pr_review_context"
	baseGCXReq.Params.Arguments = map[string]any{
		"scope":        "compare",
		"base_ref":     "base-ref",
		"sections":     "diff_context",
		"verify":       false,
		"audit_config": false,
		"format":       "gcx",
	}
	baseGCXRes, err := srv.handlePRReviewContext(t.Context(), baseGCXReq)
	require.NoError(t, err)
	require.False(t, baseGCXRes.IsError, toolText(baseGCXRes))
	baseSummary := decodePRReviewGCXSummary(t, toolText(baseGCXRes))
	require.Equal(t, "true", baseSummary["complete"])

	// 2. Slow reader over 6 changed files under a tight shared budget:
	//    one impact budget bounds the whole loop instead of multiplying per file,
	//    partial walks keep their lower-bound risk, unreached files are marked
	//    UNKNOWN (never LOW), and complete is false.
	slowSrv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	slowSrv.diffImpactBudget = 150 * time.Millisecond

	slow := &slowImpactReader{Reader: g, delay: 120 * time.Millisecond}
	slowCtx := withRequestView(t.Context(), &requestView{
		kind:     requestViewKindWorktree,
		viewRoot: dir,
		reader:   slow,
	})

	t.Run("diff_context stops past shared budget", func(t *testing.T) {
		slow.calls.Store(0)
		res, err := slowSrv.handleDiffContext(slowCtx, baseDiffReq)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Files    []diffFileGroup `json:"files"`
			Complete *bool           `json:"complete"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		requireCompleteFalse(t, got.Complete, "exhausted budget must mark diff_context incomplete")
		require.Len(t, got.Files, fileCount)

		// No further walks run once the shared budget expires.
		require.Less(t, slow.calls.Load(), int64(fileCount), "shared budget must stop before walking all %d files", fileCount)

		unknownCount := 0
		for _, fg := range got.Files {
			if fg.Risk == riskUnknown {
				unknownCount++
			}
			if fg.FilePath == files[0] {
				require.Equal(t, "MEDIUM", fg.Risk, "f1.go partial walk must keep its lower-bound risk")
			}
			if fg.FilePath == files[fileCount-1] {
				require.Equal(t, riskUnknown, fg.Risk, "tail file past budget must be UNKNOWN, never LOW")
			}
		}
		require.GreaterOrEqual(t, unknownCount, fileCount-2, "unscored files must be marked UNKNOWN, never LOW: %+v", got.Files)
	})

	t.Run("pr_review_context sections=diff_context shares one budget", func(t *testing.T) {
		slow.calls.Store(0)
		res, err := slowSrv.handlePRReviewContext(slowCtx, basePRReq)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Verdict     string              `json:"verdict"`
			Complete    *bool               `json:"complete"`
			Impact      *prReviewImpact     `json:"impact"`
			DiffContext []diffContextSymbol `json:"diff_context"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		requireCompleteFalse(t, got.Complete, "exhausted budget must mark pr_review_context incomplete")
		require.NotNil(t, got.Impact)
		require.Equal(t, "MEDIUM", got.Impact.Risk, "partial composite walk must keep its lower-bound risk")
		require.NotEqual(t, prReviewPass, got.Verdict, "unscored diff_context files must not report PASS")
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

		// GCX summary row also surfaces complete=false.
		slow.calls.Store(0)
		gcxRes, err := slowSrv.handlePRReviewContext(slowCtx, baseGCXReq)
		require.NoError(t, err)
		require.False(t, gcxRes.IsError, toolText(gcxRes))
		summary := decodePRReviewGCXSummary(t, toolText(gcxRes))
		require.Equal(t, "false", summary["complete"])
	})

	t.Run("request deadline reserve bounds impact before request expires", func(t *testing.T) {
		// srv leaves diffImpactBudget at 0 (defaultDiffImpactBudget = 3 s), so
		// the 2.2 s request deadline minus the full 500 ms serialization reserve
		// caps impact at 1.7 s while keeping 500 ms of headroom under -race.
		// 9 total depth calls across composite (2) + f1 (2) + f2..f6 (5) at
		// 350 ms each would take 3.15 s unbounded.
		slowReserve := &slowImpactReader{Reader: g, delay: 350 * time.Millisecond}
		reserveBaseCtx := withRequestView(t.Context(), &requestView{
			kind:     requestViewKindWorktree,
			viewRoot: dir,
			reader:   slowReserve,
		})
		reqCtx, cancel := context.WithTimeout(reserveBaseCtx, 2200*time.Millisecond)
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
			Complete    *bool               `json:"complete"`
			DiffContext []diffContextSymbol `json:"diff_context"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		requireCompleteFalse(t, got.Complete, "request-derived budget expiry must mark response incomplete")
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

func TestDiffImpactTruncationOver50DirectCallersReportsIncomplete(t *testing.T) {
	dir := hubDiffRepo(t, 55)

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	t.Run("diff_context reports complete=false and keeps CRITICAL", func(t *testing.T) {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "diff_context"
		req.Params.Arguments = map[string]any{
			"scope":    "compare",
			"base_ref": "base-ref",
			"format":   "json",
		}
		res, err := srv.handleDiffContext(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Files    []diffFileGroup `json:"files"`
			Complete *bool           `json:"complete"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		requireCompleteFalse(t, got.Complete, "walk capped at 50 direct callers must report complete=false")
		require.Len(t, got.Files, 1)
		require.Equal(t, "CRITICAL", got.Files[0].Risk)
	})

	t.Run("pr_review_context reports complete=false and WARNs diff_context gate", func(t *testing.T) {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "pr_review_context"
		req.Params.Arguments = map[string]any{
			"scope":        "compare",
			"base_ref":     "base-ref",
			"sections":     "diff_context",
			"verify":       false,
			"audit_config": false,
			"format":       "json",
		}
		res, err := srv.handlePRReviewContext(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))

		var got struct {
			Verdict     string              `json:"verdict"`
			Complete    *bool               `json:"complete"`
			Gates       []reviewGate        `json:"gates"`
			Impact      *prReviewImpact     `json:"impact"`
			DiffContext []diffContextSymbol `json:"diff_context"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
		requireCompleteFalse(t, got.Complete, "truncated hub walk must report complete=false even with time left")
		require.Equal(t, prReviewBlock, got.Verdict)
		require.NotNil(t, got.Impact)
		require.Equal(t, "CRITICAL", got.Impact.Risk)
		require.Contains(t, got.Impact.Summary, "lower bound")
		require.Len(t, got.DiffContext, 1)
		require.Equal(t, "CRITICAL", got.DiffContext[0].Risk)

		gates := make(map[string]reviewGate, len(got.Gates))
		for _, gate := range got.Gates {
			gates[gate.Name] = gate
		}
		require.Equal(t, prReviewBlock, gates["impact"].Status)
		require.Equal(t, prReviewWarn, gates["diff_context"].Status, "truncated diff_context walk must gate WARN")
		require.Contains(t, gates["diff_context"].Detail, "truncated")

		gcxReq := mcplib.CallToolRequest{}
		gcxReq.Params.Name = "pr_review_context"
		gcxReq.Params.Arguments = map[string]any{
			"scope":        "compare",
			"base_ref":     "base-ref",
			"sections":     "diff_context",
			"verify":       false,
			"audit_config": false,
			"format":       "gcx",
		}
		gcxRes, err := srv.handlePRReviewContext(t.Context(), gcxReq)
		require.NoError(t, err)
		require.False(t, gcxRes.IsError, toolText(gcxRes))
		summary := decodePRReviewGCXSummary(t, toolText(gcxRes))
		require.Equal(t, prReviewBlock, summary["verdict"])
		require.Equal(t, "false", summary["complete"])
	})
}

func TestCutCompositeWalkKeepsPartialRiskAndReportsIncomplete(t *testing.T) {
	cases := []struct {
		name               string
		callers            int
		wantRisk           string
		wantGate           string
		wantIncompleteNote bool
	}{
		{name: "MEDIUM floor raises impact gate to WARN when cut at depth 2", callers: 2, wantRisk: "MEDIUM", wantGate: prReviewWarn, wantIncompleteNote: true},
		{name: "HIGH kept when cut at depth 2", callers: 5, wantRisk: "HIGH", wantGate: prReviewWarn},
		{name: "CRITICAL kept as BLOCK when cut at depth 2", callers: 10, wantRisk: "CRITICAL", wantGate: prReviewBlock},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := hubDiffRepo(t, tc.callers)

			g := graph.New()
			idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.NotNil(t, g.GetNode("pkg/hub.go::Hub"))

			srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
			srv.diffImpactBudget = 200 * time.Millisecond

			// Depth 1 returns all direct callers immediately; depth 2 blocks
			// until the shared impact budget expires, cutting the walk mid-way.
			slow := &slowImpactReader{Reader: g, stallAt: 2}
			slowCtx := withRequestView(t.Context(), &requestView{
				kind:     requestViewKindWorktree,
				viewRoot: dir,
				reader:   slow,
			})

			req := mcplib.CallToolRequest{}
			req.Params.Name = "pr_review_context"
			req.Params.Arguments = map[string]any{
				"ids":          "pkg/hub.go::Hub",
				"sections":     "verify",
				"verify":       false,
				"audit_config": false,
				"format":       "json",
			}
			res, err := srv.handlePRReviewContext(slowCtx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, toolText(res))

			var got struct {
				Verdict  string          `json:"verdict"`
				Complete *bool           `json:"complete"`
				Gates    []reviewGate    `json:"gates"`
				Impact   *prReviewImpact `json:"impact"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
			requireCompleteFalse(t, got.Complete, "cut composite walk must report complete=false")
			require.NotNil(t, got.Impact)
			require.Equal(t, tc.wantRisk, got.Impact.Risk, "partial composite walk must keep observed %s risk", tc.wantRisk)
			require.Equal(t, tc.callers, got.Impact.TotalAffected)
			require.Equal(t, tc.wantGate, got.Verdict)
			require.Equal(t, int64(2), slow.calls.Load())

			gates := make(map[string]reviewGate, len(got.Gates))
			for _, gate := range got.Gates {
				gates[gate.Name] = gate
			}
			require.Equal(t, tc.wantGate, gates["impact"].Status)
			if tc.wantIncompleteNote {
				require.Contains(t, gates["impact"].Detail, "incomplete: lower bound")
			}

			slow.calls.Store(0)
			gcxReq := mcplib.CallToolRequest{}
			gcxReq.Params.Name = "pr_review_context"
			gcxReq.Params.Arguments = map[string]any{
				"ids":          "pkg/hub.go::Hub",
				"sections":     "verify",
				"verify":       false,
				"audit_config": false,
				"format":       "gcx",
			}
			gcxRes, err := srv.handlePRReviewContext(slowCtx, gcxReq)
			require.NoError(t, err)
			require.False(t, gcxRes.IsError, toolText(gcxRes))
			summary := decodePRReviewGCXSummary(t, toolText(gcxRes))
			require.Equal(t, tc.wantGate, summary["verdict"])
			require.Equal(t, "false", summary["complete"])
		})
	}
}

func TestDiffContextSortsUnknownBeforeLow(t *testing.T) {
	dir, files := multiFileDiffRepo(t, 3, false)

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.diffImpactBudget = 150 * time.Millisecond

	// f1 completes immediately with LOW; f2 stalls on call 2 until the budget
	// expires and retains the MEDIUM lower-bound floor; f3 is never walked and
	// becomes UNKNOWN. Sorting must place UNKNOWN before LOW.
	slow := &slowImpactReader{Reader: g, stallAt: 2}
	slowCtx := withRequestView(t.Context(), &requestView{
		kind:     requestViewKindWorktree,
		viewRoot: dir,
		reader:   slow,
	})

	req := mcplib.CallToolRequest{}
	req.Params.Name = "diff_context"
	req.Params.Arguments = map[string]any{
		"scope":    "compare",
		"base_ref": "base-ref",
		"format":   "json",
	}
	res, err := srv.handleDiffContext(slowCtx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(res))

	var got struct {
		Files    []diffFileGroup `json:"files"`
		Complete *bool           `json:"complete"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &got))
	requireCompleteFalse(t, got.Complete)
	require.Len(t, got.Files, 3)
	require.Equal(t, []string{files[1], files[2], files[0]}, []string{
		got.Files[0].FilePath,
		got.Files[1].FilePath,
		got.Files[2].FilePath,
	})
	require.Equal(t, []string{"MEDIUM", riskUnknown, "LOW"}, []string{
		got.Files[0].Risk,
		got.Files[1].Risk,
		got.Files[2].Risk,
	})
}
