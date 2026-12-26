//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

// Phase budgets and the structured envelope of detect_changes (#1066 Part B,
// #1069), and the shared impact budget of diff_context and pr_review_context.
// No test here uses t.Parallel(): several swap the package-level seams, and
// the store-backed fixture changes directory.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

// stubDetectGitDiff serves a precomputed file-only diff, so a phase budget of
// a few hundred milliseconds is not raced by a git subprocess.
func stubDetectGitDiff(t *testing.T, diff *analysis.DiffResult) {
	t.Helper()
	prev := detectGitDiffFn
	detectGitDiffFn = func(context.Context, string, string, string, string) (*analysis.DiffResult, error) {
		copied := *diff
		return &copied, nil
	}
	t.Cleanup(func() { detectGitDiffFn = prev })
}

func stubDetectImpact(t *testing.T, fn func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult) {
	t.Helper()
	prev := detectImpactFn
	detectImpactFn = fn
	t.Cleanup(func() { detectImpactFn = prev })
}

// blockedImpact waits for its budget to run out and answers with the bounded
// result a cut walk produces.
func blockedImpact(entered chan<- struct{}) func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
	var once sync.Once
	return func(ctx context.Context, _ graph.Reader, _ []string, _ *analysis.CommunityResult, _ *analysis.ProcessResult) *analysis.ImpactResult {
		if entered != nil {
			once.Do(func() { close(entered) })
		}
		<-ctx.Done()
		return &analysis.ImpactResult{
			Risk: analysis.RiskLow, ByDepth: map[int][]analysis.ImpactEntry{},
			Truncated: true, LowerBound: true, ReachMode: analysis.ReachModeIndex,
		}
	}
}

// budgetDetectFixture is a store-backed server over a three-file compare
// range (Alpha, Beta, Gamma changed; Caller calls Alpha) with analysis
// persisted and the full views released, so detect reads memberships from the
// store. The git diff is computed once and served by the seam.
type budgetDetectFixture struct {
	server  *Server
	store   *store_sqlite.Store
	a, b, c string
}

func newBudgetDetectFixture(t *testing.T) *budgetDetectFixture {
	t.Helper()
	dir, a, b, c := siblingDiffGitRepo(t)
	t.Chdir(dir)
	store, err := store_sqlite.Open(t.TempDir() + "/budget.sqlite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch([]*graph.Node{
		{ID: "Alpha", Name: "Alpha", Kind: graph.KindFunction, FilePath: a, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Beta", Name: "Beta", Kind: graph.KindFunction, FilePath: b, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Gamma", Name: "Gamma", Kind: graph.KindFunction, FilePath: c, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "caller.go", StartLine: 1, EndLine: 3, Language: "go"},
	}, []*graph.Edge{{From: "Caller", To: "Alpha", Kind: graph.EdgeCalls, FilePath: "caller.go", Line: 2}})
	server, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	require.True(t, server.releaseTransientAnalysisIfIdle())
	server.session = newSessionState()
	server.engine = query.NewEngine(store)
	diff, err := analysis.MapGitDiffContext(context.Background(), nil, dir, "", "compare", "base-ref")
	require.NoError(t, err)
	stubDetectGitDiff(t, diff)
	return &budgetDetectFixture{server: server, store: store, a: a, b: b, c: c}
}

// use installs a store wrapper as the server's graph.
func (f *budgetDetectFixture) use(reader graph.Store) {
	f.server.graph = reader
	f.server.engine = query.NewEngine(reader)
}

func budgetDetectRequest(args map[string]any) mcpgo.CallToolRequest {
	merged := map[string]any{"scope": "compare", "base_ref": "base-ref", "format": "json"}
	for k, v := range args {
		merged[k] = v
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "detect_changes"
	req.Params.Arguments = merged
	return req
}

// softDeadlineContext gives a request whose soft deadline (its deadline minus
// the serialization reserve) is soft from now.
func softDeadlineContext(t *testing.T, soft time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), detectSerializeReserve+soft)
	t.Cleanup(cancel)
	return ctx
}

// blockingFileLookupStore holds a file's node lookup until the lowering budget
// runs out.
type blockingFileLookupStore struct {
	*store_sqlite.Store
	block string // graph key of the file whose lookup blocks
}

func (s *blockingFileLookupStore) GetFileNodesContext(ctx context.Context, path string) []*graph.Node {
	if path == s.block {
		<-ctx.Done()
		return nil
	}
	return s.Store.GetFileNodesContext(ctx, path)
}

// slowMembershipStore holds the membership read until its context ends;
// finish selects whether it then returns the rows (the read completed as the
// deadline passed) or the context error (the read was cut).
type slowMembershipStore struct {
	*store_sqlite.Store
	finish bool
}

func (s *slowMembershipStore) AnalysisMembershipsContext(ctx context.Context, generationID int64, ids []string) ([]graph.AnalysisMembership, error) {
	rows, err := s.Store.AnalysisMembershipsContext(context.Background(), generationID, ids)
	<-ctx.Done()
	if s.finish {
		return rows, err
	}
	return nil, ctx.Err()
}

func symbolIDsOf(t *testing.T, payload map[string]any) []string {
	t.Helper()
	symbols, _ := payload["changed_symbols"].([]any)
	ids := make([]string, 0, len(symbols))
	for _, raw := range symbols {
		row, _ := raw.(map[string]any)
		id, _ := row["id"].(string)
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func TestDetectBudgetPhaseShares(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), detectSerializeReserve+time.Second)
	defer cancel()
	b := newDetectBudget(ctx)
	within := func(phaseCtx context.Context, want time.Duration) {
		t.Helper()
		deadline, ok := phaseCtx.Deadline()
		require.True(t, ok)
		require.InDelta(t, float64(want), float64(time.Until(deadline)), float64(80*time.Millisecond))
	}
	git, cancelGit := b.phaseContext(ctx, detectGitCap, detectGitShare)
	defer cancelGit()
	within(git, 400*time.Millisecond) // 40 % of the second left, below the 30 s cap
	impact, cancelImpact := b.phaseContext(ctx, 100*time.Millisecond, detectImpactShare)
	defer cancelImpact()
	within(impact, 100*time.Millisecond) // the fixed cap is smaller than the share
	rest, cancelRest := b.phaseContext(ctx, 0, detectMembershipShare)
	defer cancelRest()
	within(rest, time.Second)
	require.Equal(t, b.soft, b.bound(time.Now().Add(time.Hour)))

	// No request deadline: fixed caps only, and no cap means ctx alone.
	open := newDetectBudget(context.Background())
	capped, cancelCapped := open.phaseContext(context.Background(), detectImpactCap, detectImpactShare)
	defer cancelCapped()
	within(capped, detectImpactCap)
	unbounded, cancelUnbounded := open.phaseContext(context.Background(), 0, detectMembershipShare)
	defer cancelUnbounded()
	_, hasDeadline := unbounded.Deadline()
	require.False(t, hasDeadline)
	far := time.Now().Add(time.Hour)
	require.Equal(t, far, open.bound(far))

	open.hit(detectPhaseLower)
	open.hit(detectPhaseLower)
	open.hit(detectPhaseImpact)
	require.Equal(t, []string{detectPhaseImpact, detectPhaseLower}, open.budgetHits())
	timings := open.timingsMS()
	require.Len(t, timings, len(detectPhases))
	for _, phase := range detectPhases {
		require.Contains(t, timings, phase)
	}
}

// Each phase that runs out of its budget comes back before the soft deadline
// (deadline − reserve) as a labelled partial, except git, whose failure stays
// a tool error: a failed `git diff` is not an empty diff.
func TestDetectPhaseBudgetTable(t *testing.T) {
	const slack = 300 * time.Millisecond
	for _, tc := range []struct {
		name  string
		soft  time.Duration
		setup func(t *testing.T) (*Server, mcpgo.CallToolRequest)
		check func(t *testing.T, result *mcpgo.CallToolResult)
	}{
		{
			name: "freshness",
			soft: 150 * time.Millisecond, // below the 250 ms relation wait
			setup: func(t *testing.T) (*Server, mcpgo.CallToolRequest) {
				s, root := newRelationFixture(t)
				pendingFreshnessReceipt(s, "receipt-caller", "",
					writeUnindexed(t, root, "caller.go", "package p\n\nfunc Caller() {\n\tTarget()\n\tTarget()\n}\n"), 1)
				diff, err := analysis.MapGitDiffContext(context.Background(), nil, root, "", "unstaged", "main")
				require.NoError(t, err)
				stubDetectGitDiff(t, diff)
				req := mcpgo.CallToolRequest{}
				req.Params.Name = "detect_changes"
				req.Params.Arguments = map[string]any{"format": "json"}
				return s, req
			},
			check: func(t *testing.T, result *mcpgo.CallToolResult) {
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, false, payload["complete"])
				require.Equal(t, "pending", payload["graph_freshness"])
				require.NotEqual(t, "NONE", payload["risk"])
			},
		},
		{
			name: "git",
			soft: 400 * time.Millisecond,
			setup: func(t *testing.T) (*Server, mcpgo.CallToolRequest) {
				f := newBudgetDetectFixture(t)
				detectGitDiffFn = func(ctx context.Context, _, _, _, _ string) (*analysis.DiffResult, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return f.server, budgetDetectRequest(nil)
			},
			check: func(t *testing.T, result *mcpgo.CallToolResult) {
				require.True(t, result.IsError, "a git diff cut by its budget answered: %s", toolText(result))
				require.Contains(t, toolText(result), "git diff did not finish within its time budget")
			},
		},
		{
			name: "lowering",
			soft: 400 * time.Millisecond,
			setup: func(t *testing.T) (*Server, mcpgo.CallToolRequest) {
				f := newBudgetDetectFixture(t)
				f.use(&blockingFileLookupStore{Store: f.store, block: f.b})
				return f.server, budgetDetectRequest(nil)
			},
			check: func(t *testing.T, result *mcpgo.CallToolResult) {
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, false, payload["complete"])
				require.Equal(t, true, payload["lowering_truncated"])
			},
		},
		{
			name: "impact",
			soft: 400 * time.Millisecond,
			setup: func(t *testing.T) (*Server, mcpgo.CallToolRequest) {
				f := newBudgetDetectFixture(t)
				stubDetectImpact(t, blockedImpact(nil))
				return f.server, budgetDetectRequest(nil)
			},
			check: func(t *testing.T, result *mcpgo.CallToolResult) {
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, false, payload["complete"])
				require.Equal(t, true, payload["truncated"])
				require.Equal(t, true, payload["lower_bound"])
			},
		},
		{
			name: "memberships",
			soft: 400 * time.Millisecond,
			setup: func(t *testing.T) (*Server, mcpgo.CallToolRequest) {
				f := newBudgetDetectFixture(t)
				f.use(&slowMembershipStore{Store: f.store})
				return f.server, budgetDetectRequest(nil)
			},
			check: func(t *testing.T, result *mcpgo.CallToolResult) {
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, false, payload["complete"])
				require.Equal(t, enrichmentUnavailable, payload["enrichment"])
				require.NotEmpty(t, payload["changed_symbols"], "the impact answer was dropped with the enrichment")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prevGit := detectGitDiffFn
			t.Cleanup(func() { detectGitDiffFn = prevGit })
			server, req := tc.setup(t)
			ctx := softDeadlineContext(t, tc.soft)
			started := time.Now()
			result, err := server.handleDetectChanges(ctx, req)
			elapsed := time.Since(started)
			require.NoError(t, err)
			require.Less(t, elapsed, tc.soft+slack, "the %s budget did not end the phase before the soft deadline", tc.name)
			tc.check(t, result)
		})
	}
}

// A lowering cut by its budget answers with the symbols joined so far, flags
// the prefix and lists the files it did not reach. An empty prefix is never
// "nothing changed": it carries risk UNKNOWN.
func TestDetectSlowLoweringReturnsPrefix(t *testing.T) {
	t.Run("prefix", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		f.use(&blockingFileLookupStore{Store: f.store, block: f.b})
		result, err := f.server.handleDetectChanges(softDeadlineContext(t, 400*time.Millisecond), budgetDetectRequest(nil))
		require.NoError(t, err)
		payload := lifecycleResultPayload(t, result)
		require.Equal(t, []string{"Alpha"}, symbolIDsOf(t, payload))
		require.Equal(t, true, payload["lowering_truncated"])
		require.Equal(t, []any{f.b, f.c}, payload["unjoined_files"])
		require.Equal(t, false, payload["complete"])
		require.Len(t, payload["changed_files"], 3, "git reported every file; only the join was cut")
		require.NotContains(t, toolText(result), context.DeadlineExceeded.Error())
	})
	t.Run("empty prefix", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		f.use(&blockingFileLookupStore{Store: f.store, block: f.a})
		result, err := f.server.handleDetectChanges(softDeadlineContext(t, 400*time.Millisecond), budgetDetectRequest(nil))
		require.NoError(t, err)
		payload := lifecycleResultPayload(t, result)
		require.Empty(t, payload["changed_symbols"])
		require.Equal(t, "UNKNOWN", payload["risk"])
		require.Equal(t, false, payload["complete"])
		require.Equal(t, []any{f.a, f.b, f.c}, payload["unjoined_files"])
	})
}

// Memberships that finish as the budget runs out are kept: the finished
// impact and enrichment come back instead of a context error.
func TestDetectDeadlineAfterEnrichmentReturnsResult(t *testing.T) {
	f := newBudgetDetectFixture(t)
	f.use(&slowMembershipStore{Store: f.store, finish: true})
	started := time.Now()
	result, err := f.server.handleDetectChanges(softDeadlineContext(t, 300*time.Millisecond), budgetDetectRequest(nil))
	require.NoError(t, err)
	require.Less(t, time.Since(started), detectSerializeReserve, "detect waited for the hard deadline")
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, enrichmentComplete, payload["enrichment"])
	require.NotEmpty(t, payload["affected_communities"])
	require.NotEmpty(t, payload["changed_symbols"])
}

// A caller's cancel is not a budget: the handler returns the context error
// within 100 ms of it.
func TestDetectParentCancelExitsFast(t *testing.T) {
	f := newBudgetDetectFixture(t)
	entered := make(chan struct{})
	stubDetectImpact(t, blockedImpact(entered))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type answer struct {
		result *mcpgo.CallToolResult
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		result, err := f.server.handleDetectChanges(ctx, budgetDetectRequest(nil))
		done <- answer{result, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("detect never reached the impact walk")
	}
	cancelled := time.Now()
	cancel()
	select {
	case got := <-done:
		require.Less(t, time.Since(cancelled), 100*time.Millisecond)
		require.NoError(t, got.err)
		require.True(t, got.result.IsError, "a cancelled call answered: %s", toolText(got.result))
		require.Contains(t, toolText(got.result), context.Canceled.Error())
	case <-time.After(5 * time.Second):
		t.Fatal("detect did not return after its caller cancelled")
	}
}

func TestDetectLoweringComposesUntrackedTruncation(t *testing.T) {
	f := newBudgetDetectFixture(t)
	const added, blocked = "untracked-a.go", "untracked-b.go"
	f.store.AddBatch([]*graph.Node{
		{ID: "New", Name: "New", Kind: graph.KindFunction, FilePath: added, StartLine: 1, EndLine: 2},
	}, nil)
	f.use(&blockingFileLookupStore{Store: f.store, block: blocked})
	stubDetectGitDiff(t, &analysis.DiffResult{
		Hunks:        []analysis.DiffHunk{{FilePath: f.a, StartLine: 3, EndLine: 7}},
		ChangedFiles: []string{f.a, added, blocked},
		FileChanges: []analysis.FileChange{
			{Path: f.a, Kind: analysis.FileModified},
			{Path: added, Kind: analysis.FileAdded, Untracked: true},
			{Path: blocked, Kind: analysis.FileAdded, Untracked: true},
		},
		UntrackedTruncated: true,
		UntrackedAtLeast:   3,
	})
	req := budgetDetectRequest(map[string]any{
		"scope":           "unstaged",
		"base_ref":        "",
		"answer_deadline": time.Now().Add(2 * time.Second).Format(time.RFC3339Nano),
	})
	result, err := f.server.handleDetectChanges(t.Context(), req)
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", toolText(result))
	payload := lifecycleResultPayload(t, result)
	require.NotContains(t, payload, "files_pending")
	require.Equal(t, []string{"Alpha", "New"}, symbolIDsOf(t, payload))
	require.Equal(t, []any{"Alpha"}, payload["impact_seed_ids"])
	require.Equal(t, []any{f.a, added, blocked}, payload["changed_files"])
	require.Equal(t, true, payload["untracked_truncated"])
	require.Equal(t, float64(3), payload["untracked_at_least"])
	require.Equal(t, true, payload["lowering_truncated"])
	require.Equal(t, []any{blocked}, payload["unjoined_files"])
	require.Equal(t, false, payload["complete"])
	require.Equal(t, float64(1), payload["counts"].(map[string]any)["seed_symbols"])
}

func TestDetectAnswerDeadlineSharesPhaseBudget(t *testing.T) {
	f := newBudgetDetectFixture(t)
	stubDetectImpact(t, blockedImpact(nil))
	answer := time.Now().Add(2 * time.Second)
	req := budgetDetectRequest(map[string]any{"answer_deadline": answer.Format(time.RFC3339Nano)})
	result, err := f.server.handleDetectChanges(t.Context(), req)
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", toolText(result))
	payload := lifecycleResultPayload(t, result)
	require.NotContains(t, payload, "files_pending")
	require.NotEmpty(t, payload["changed_files"])
	require.Contains(t, payload, "timings_ms")
	require.Equal(t, false, payload["complete"])
	require.Equal(t, true, payload["truncated"])
}

func TestDetectCallerDeadlinePrecedesAnswerDeadline(t *testing.T) {
	f := newBudgetDetectFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	answer, ok := ctx.Deadline()
	require.True(t, ok)
	answer = answer.Add(time.Minute)
	original := detectGitDiffFn
	detectGitDiffFn = func(ctx context.Context, repoRoot, repoPrefix, scope, baseRef string) (*analysis.DiffResult, error) {
		if ctx.Value(detectByDeadlineRunKey{}) != nil {
			return nil, fmt.Errorf("a later answer deadline wrapped the caller's request")
		}
		return original(ctx, repoRoot, repoPrefix, scope, baseRef)
	}
	req := budgetDetectRequest(map[string]any{"answer_deadline": answer.Format(time.RFC3339Nano)})
	result, err := f.server.handleDetectChanges(ctx, req)
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", toolText(result))
}

// A git failure is a tool error and never reads as "no changes".
func TestDetectGitFailureStaysToolError(t *testing.T) {
	f := newBudgetDetectFixture(t)
	detectGitDiffFn = func(ctx context.Context, repoRoot, repoPrefix, scope, baseRef string) (*analysis.DiffResult, error) {
		return analysis.MapGitDiffContext(ctx, nil, repoRoot, repoPrefix, scope, baseRef)
	}
	for _, answer := range []string{"", time.Now().Add(5 * time.Second).Format(time.RFC3339Nano)} {
		req := budgetDetectRequest(map[string]any{"base_ref": "no-such-ref", "answer_deadline": answer})
		result, err := f.server.handleDetectChanges(t.Context(), req)
		require.NoError(t, err)
		require.True(t, result.IsError, "a failed git diff answered: %s", toolText(result))
		require.NotContains(t, toolText(result), "no changes detected")
	}
}

func TestDetectLogSamplesCompletedRender(t *testing.T) {
	budget := newDetectBudget(context.Background())
	public := budget.timingsMS()
	publicSerialize := public[detectPhaseSerialize]
	beforeLog := budget.timings[detectPhaseSerialize]
	result := map[string]any{"timings_ms": public}

	// Model work completed between the public response sample and the
	// post-render log sample without waiting on the wall clock.
	minimum := publicSerialize + 100
	budget.lastEnd = time.Now().Add(-time.Duration(minimum) * time.Millisecond)
	disabled, discarded := observer.New(zap.InfoLevel)
	server := &Server{logger: zap.New(disabled)}
	server.logDetect("repo", "compare", result, budget)
	require.Empty(t, discarded.All())
	require.Equal(t, beforeLog, budget.timings[detectPhaseSerialize])

	debug, logs := observer.New(zap.DebugLevel)
	server.logger = zap.New(debug)
	server.logDetect("repo", "compare", result, budget)
	entries := logs.FilterMessage("detect_changes answered").All()
	require.Len(t, entries, 1)
	logged, ok := entries[0].ContextMap()["timings_ms"].(map[string]int64)
	require.True(t, ok)
	require.GreaterOrEqual(t, logged[detectPhaseSerialize], minimum)
	require.Equal(t, publicSerialize, public[detectPhaseSerialize])
	for _, phase := range detectPhases {
		if phase != detectPhaseSerialize {
			require.Equal(t, public[phase], logged[phase])
		}
	}
}

// Envelope keys specific to each response shape.
var (
	detectEnvelopeFullLegacy = []string{
		"changed_symbols", "changed_files", "file_changes", "risk", "summary", "by_depth",
		"affected_processes", "affected_communities", "test_files", "total_affected",
		"scope", "repo", "repo_root", "barrier_wait_ms", "by_depth_counts",
		"by_depth_returned", "by_depth_truncated", "by_depth_offset",
	}
	detectEnvelopeFullAdded     = []string{"complete", "truncated", "lower_bound", "inferred_count", "reach_mode", "enrichment", "counts", "timings_ms"}
	detectEnvelopeOptionalAdded = []string{"boundaries", "lowering_truncated", "unjoined_files"}
	detectEnvelopeZeroLegacy    = []string{"changed_symbols", "changed_files", "file_changes", "risk", "summary", "note", "scope", "repo", "repo_root", "barrier_wait_ms"}
	detectEnvelopeZeroAdded     = []string{"complete", "counts", "timings_ms"}
	detectEnvelopeFileLegacy    = []string{"changed_symbols", "changed_files", "file_changes", "risk", "complete", "graph_status", "summary", "detail", "scope", "repo", "repo_root"}
	detectEnvelopeFileAdded     = []string{"counts", "timings_ms"}
)

func requireEnvelope(t *testing.T, payload map[string]any, legacy, added, optional []string) {
	t.Helper()
	allowed := map[string]bool{"impact_seed_ids": true}
	for _, keys := range [][]string{legacy, added, optional} {
		for _, key := range keys {
			allowed[key] = true
		}
	}
	for key := range payload {
		require.True(t, allowed[key], "unexpected detect key %q in %v", key, payload)
	}
	for _, key := range added {
		require.Contains(t, payload, key)
	}
	timings, _ := payload["timings_ms"].(map[string]any)
	for _, phase := range detectPhases {
		require.Contains(t, timings, phase)
	}
	counts, _ := payload["counts"].(map[string]any)
	for _, key := range []string{"repos", "hunks", "files", "seed_symbols", "affected"} {
		require.Contains(t, counts, key)
	}
	seeds, ok := payload["impact_seed_ids"].([]any)
	require.True(t, ok, "impact_seed_ids must be an array, even when empty")
	require.EqualValues(t, len(seeds), counts["seed_symbols"])
}

func TestDetectEnvelopeGoldenShapes(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		payload := lifecycleResultPayload(t, callChangeTool(t, f.server.handleDetectChanges, "detect_changes",
			budgetDetectRequest(nil).Params.Arguments.(map[string]any)))
		requireEnvelope(t, payload, detectEnvelopeFullLegacy, detectEnvelopeFullAdded, detectEnvelopeOptionalAdded)
		require.Equal(t, enrichmentComplete, payload["enrichment"])
		require.Contains(t, []any{analysis.ReachModeIndex, analysis.ReachModeLiveWalk}, payload["reach_mode"])
		require.Equal(t, float64(3), payload["counts"].(map[string]any)["seed_symbols"])
		require.Equal(t, float64(3), payload["counts"].(map[string]any)["files"])
		require.Equal(t, !payload["lower_bound"].(bool), payload["complete"])
	})
	t.Run("impact-before-reach", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		stubDetectImpact(t, func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
			return &analysis.ImpactResult{Risk: analysis.RiskLow, Truncated: true, LowerBound: true}
		})
		payload := lifecycleResultPayload(t, callChangeTool(t, f.server.handleDetectChanges, "detect_changes",
			budgetDetectRequest(nil).Params.Arguments.(map[string]any)))
		require.NotContains(t, payload, "reach_mode")
		require.Equal(t, true, payload["truncated"])
		require.Equal(t, true, payload["lower_bound"])
		require.Equal(t, false, payload["complete"])
	})
	t.Run("zero-symbol", func(t *testing.T) {
		s, root := newRelationFixture(t)
		writeUnindexed(t, root, "notes.txt", "notes\n")
		checkoutMutationGit(t, root, "add", "notes.txt")
		checkoutMutationGit(t, root, "commit", "-q", "-m", "notes")
		writeUnindexed(t, root, "notes.txt", "notes, edited\n")
		payload := lifecycleResultPayload(t, callChangeTool(t, s.handleDetectChanges, "detect_changes",
			map[string]any{"format": "json"}))
		requireEnvelope(t, payload, detectEnvelopeZeroLegacy, detectEnvelopeZeroAdded, nil)
		require.Equal(t, "NONE", payload["risk"])
		require.Equal(t, true, payload["complete"])
	})
	t.Run("file-only", func(t *testing.T) {
		stack := newViewStack(t)
		root := stack.worktreeRoot
		require.NoError(t, os.MkdirAll(root, 0o755))
		checkoutMutationGit(t, root, "init")
		checkoutMutationGit(t, root, "config", "user.name", "Gortex Test")
		checkoutMutationGit(t, root, "config", "user.email", "test@gortex.invalid")
		path := filepath.Join(root, "edit.go")
		require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc Before() {}\n"), 0o644))
		checkoutMutationGit(t, root, "add", ".")
		checkoutMutationGit(t, root, "commit", "-m", "baseline")
		require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc After() {}\n"), 0o644))
		ctx := WithSessionCWD(WithSessionID(context.Background(), "detect-envelope"), stack.repoRoot)
		ctx = withCheckoutControl(ctx, &checkoutControlScope{
			Checkout:       store_sqlite.Checkout{CheckoutID: viewTestWorktree, RootPath: root},
			RepoPrefix:     "repo",
			CheckoutScoped: true,
		})
		ctx = withRequestView(ctx, &requestView{reader: &pendingDetectReader{}})
		req := mcpgo.CallToolRequest{}
		req.Params.Name = "detect_changes"
		req.Params.Arguments = map[string]any{"scope": "unstaged", "format": "json"}
		result, err := stack.srv.handleDetectChanges(ctx, req)
		require.NoError(t, err)
		payload := lifecycleResultPayload(t, result)
		requireEnvelope(t, payload, detectEnvelopeFileLegacy, detectEnvelopeFileAdded, nil)
		require.Equal(t, false, payload["complete"])
	})
}

// Wherever impact ran, complete equals impactComplete(impact), and a phase
// that hit its budget never leaves complete:true. Impact answers are drawn at
// random (fixed seed), with and without a short request deadline.
func TestDetectCompleteMatchesImpactComplete(t *testing.T) {
	f := newBudgetDetectFixture(t)
	rng := rand.New(rand.NewSource(1066))
	var last *analysis.ImpactResult
	stubDetectImpact(t, func(ctx context.Context, _ graph.Reader, _ []string, _ *analysis.CommunityResult, _ *analysis.ProcessResult) *analysis.ImpactResult {
		truncated := rng.Intn(4) == 0
		if rng.Intn(8) == 0 {
			// A slow walk: run into the impact budget when there is one.
			select {
			case <-ctx.Done():
				truncated = true
			case <-time.After(5 * time.Millisecond):
			}
		}
		last = &analysis.ImpactResult{
			Risk: analysis.RiskLow, ByDepth: map[int][]analysis.ImpactEntry{},
			Truncated: truncated, LowerBound: truncated || rng.Intn(4) == 0, ReachMode: analysis.ReachModeIndex,
		}
		return last
	})
	violations := 0
	for run := range 500 {
		ctx := context.Background()
		if run%5 == 0 {
			// Soft deadline already close: every phase's share is tiny.
			ctx = softDeadlineContext(t, 20*time.Millisecond)
		}
		result, err := f.server.handleDetectChanges(ctx, budgetDetectRequest(nil))
		require.NoError(t, err)
		if result.IsError {
			continue // a cut git diff or lowering before impact ran; nothing to compare
		}
		payload := lifecycleResultPayload(t, result)
		complete, _ := payload["complete"].(bool)
		lowering, _ := payload["lowering_truncated"].(bool)
		enrichment, _ := payload["enrichment"].(string)
		if _, impactRan := payload["reach_mode"]; !impactRan {
			if complete && lowering {
				violations++
			}
			continue
		}
		want := impactComplete(last) && !lowering && enrichment != enrichmentUnavailable
		if complete && !want {
			violations++
		}
		if !complete && want && run%5 != 0 {
			violations++ // without a deadline nothing else may clear it
		}
	}
	require.Zero(t, violations)
}

// The 3 s impact cap still applies without a request deadline, and an impact
// walk it cuts makes the answer incomplete and truncated.
func TestDetectImpactBudgetExpiryIncomplete(t *testing.T) {
	f := newBudgetDetectFixture(t)
	stubDetectImpact(t, func(ctx context.Context, reader graph.Reader, ids []string, c *analysis.CommunityResult, p *analysis.ProcessResult) *analysis.ImpactResult {
		<-ctx.Done() // a reader slower than the cap
		return analysis.AnalyzeImpactContext(ctx, reader, ids, c, p)
	})
	started := time.Now()
	payload := lifecycleResultPayload(t, callChangeTool(t, f.server.handleDetectChanges, "detect_changes",
		budgetDetectRequest(nil).Params.Arguments.(map[string]any)))
	require.GreaterOrEqual(t, time.Since(started), detectImpactCap)
	require.Equal(t, false, payload["complete"])
	require.Equal(t, true, payload["truncated"])
}
