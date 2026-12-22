//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
)

// No test here uses t.Parallel(): they swap package-level seams and the
// fixture changes directory.

const (
	analysisAlpha = "internal/alpha/a.go::Alpha"
	analysisBeta  = "internal/alpha/b.go::Beta"
	analysisGamma = "internal/beta/c.go::Gamma"
)

// newChangeAnalysisServer serves a compare range that changes Alpha, Beta and
// Gamma in three files. Alpha calls Gamma across a guarded boundary, and is
// itself called by production code and by a test.
func newChangeAnalysisServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("GORTEX_RISK_GATE", "")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	dir, a, b, c := siblingDiffGitRepo(t)
	t.Chdir(dir)
	store, err := store_sqlite.Open(t.TempDir() + "/analysis.sqlite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	fn := func(id, name, file string, start, end int, signature string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, FilePath: file, StartLine: start, EndLine: end,
			Language: "go", Meta: map[string]any{"signature": signature}}
	}
	store.AddBatch([]*graph.Node{
		fn(analysisAlpha, "Alpha", a, 3, 7, "func Alpha() int"),
		fn(analysisBeta, "Beta", b, 3, 7, "func Beta() int"),
		fn(analysisGamma, "Gamma", c, 3, 7, "func Gamma() int"),
		fn("caller.go::Caller", "Caller", "caller.go", 1, 3, "func Caller()"),
		fn("caller_test.go::TestAlpha", "TestAlpha", "caller_test.go", 1, 3, "func TestAlpha(t *testing.T)"),
	}, []*graph.Edge{
		{From: "caller.go::Caller", To: analysisAlpha, Kind: graph.EdgeCalls, FilePath: "caller.go", Line: 2},
		{From: "caller_test.go::TestAlpha", To: analysisAlpha, Kind: graph.EdgeCalls, FilePath: "caller_test.go", Line: 2},
		{From: "caller_test.go::TestAlpha", To: analysisAlpha, Kind: graph.EdgeTests, FilePath: "caller_test.go", Line: 2},
		{From: analysisAlpha, To: analysisGamma, Kind: graph.EdgeCalls, FilePath: a, Line: 4},
	})
	server, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	require.True(t, server.releaseTransientAnalysisIfIdle())
	server.session = newSessionState()
	server.engine = query.NewEngine(store)
	server.memories = newMemoryManager("", "")
	// review_pack diffs the checkout the indexer names.
	server.indexer = indexer.New(store, testRegistry(), config.Default().Index, zap.NewNop())
	server.indexer.SetRootPath(dir)
	server.guardRules = []config.GuardRule{
		// Satisfied only by a rule that sees all three files at once.
		{Name: "alpha-beta", Kind: "co-change", Source: "internal/alpha", Target: "internal/beta", Severity: "error"},
		{Name: "docs", Kind: "co-change", Source: "internal/alpha", Target: "docs", Severity: "error", Message: "document alpha changes"},
		{Name: "no-beta", Kind: "boundary", Source: "internal/alpha", Target: "internal/beta", Severity: "warn"},
	}
	server.architecture = config.ArchitectureConfig{Layers: map[string]config.LayerRule{
		"alpha": {Paths: []string{"internal/alpha/**"}, Deny: []string{"beta"}},
		"beta":  {Paths: []string{"internal/beta/**"}},
	}}
	return server
}

type changeHandler func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error)

func callChangeHandler(t *testing.T, handler changeHandler, args map[string]any) string {
	t.Helper()
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = args
	res, err := handler(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(res))
	return toolText(res)
}

func marshalString(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

// analysisWork counts the git discoveries and impact walks of a run.
type analysisWork struct{ diffs, walks int }

func countAnalysisWork(t *testing.T) *analysisWork {
	t.Helper()
	work := &analysisWork{}
	prevContract, prevDetect, prevWalk := contractGitDiffFn, detectGitDiffFn, detectImpactFn
	t.Cleanup(func() { contractGitDiffFn, detectGitDiffFn, detectImpactFn = prevContract, prevDetect, prevWalk })
	contractGitDiffFn = func(ctx context.Context, g graph.Reader, root, prefix, scope, base string) (*analysis.DiffResult, error) {
		work.diffs++
		return prevContract(ctx, g, root, prefix, scope, base)
	}
	detectGitDiffFn = func(ctx context.Context, root, prefix, scope, base string) (*analysis.DiffResult, error) {
		work.diffs++
		return prevDetect(ctx, root, prefix, scope, base)
	}
	detectImpactFn = func(ctx context.Context, g graph.Reader, ids []string, c *analysis.CommunityResult, p *analysis.ProcessResult) *analysis.ImpactResult {
		work.walks++
		return prevWalk(ctx, g, ids, c, p)
	}
	return work
}

// composedAnalysis is every answer about one change, from one lowering.
type composedAnalysis struct {
	impact   *analysis.ImpactResult
	guards   []analysis.GuardViolation
	envelope changeEnvelope
	tests    testTargetReport
	verify   *analysis.VerifyResult
}

var analysisSignatureChanges = []analysis.SignatureChange{
	{SymbolID: analysisAlpha, NewSignature: "func Alpha(n int) int"},
	{SymbolID: "internal/alpha/a.go::Missing", NewSignature: "func Missing()"},
}

func composeAnalysis(t *testing.T, s *Server, riskGate bool) composedAnalysis {
	t.Helper()
	ctx := t.Context()
	root, prefix, err := s.resolveDiffRoot(ctx, "")
	require.NoError(t, err)
	diff, err := contractGitDiffFn(ctx, s.readerFor(ctx), root, prefix, "compare", "base-ref")
	require.NoError(t, err)

	p := diffPrediction(prefix, diff)
	p.riskGate = riskGate
	var out composedAnalysis
	out.impact, _, err = s.analyzeDiffImpactBudget(ctx, nil, p)
	require.NoError(t, err)
	out.guards = s.guardFindings(ctx, p)
	s.predictDiff(ctx, p)
	out.envelope = s.assembleEnvelope(ctx, p, s.evaluateChange(ctx, p))
	out.tests = s.testTargetsFor(ctx, p.changedIDs, 3)
	out.verify = analysis.VerifyChanges(s.readerFor(ctx), s.engineFor(ctx), analysisSignatureChanges)
	return out
}

// requireSameImpact compares the fields detect_changes publishes. The response
// drops empty depth tiers, so those are dropped here too.
func requireSameImpact(t *testing.T, detectJSON string, want *analysis.ImpactResult) {
	t.Helper()
	var published analysis.ImpactResult
	require.NoError(t, json.Unmarshal([]byte(detectJSON), &published))
	composed := *want
	composed.ByDepth = maps.Clone(want.ByDepth)
	noRows := func(_ int, rows []analysis.ImpactEntry) bool { return len(rows) == 0 }
	maps.DeleteFunc(composed.ByDepth, noRows)
	maps.DeleteFunc(published.ByDepth, noRows)
	require.JSONEq(t, marshalString(t, published), marshalString(t, composed))
}

func TestComposedChangeAnalysisMatchesStandaloneHandlers(t *testing.T) {
	s := newChangeAnalysisServer(t)
	ids := strings.Join([]string{analysisAlpha, analysisBeta, analysisGamma}, ",")
	contract := func(gate bool) string {
		return callChangeHandler(t, s.handleChangeContract, map[string]any{
			"source": "diff", "scope": "compare", "base": "base-ref", "risk_gate": gate, "format": "json",
		})
	}

	got := composeAnalysis(t, s, false)

	requireSameImpact(t, callChangeHandler(t, s.handleDetectChanges, map[string]any{
		"scope": "compare", "base_ref": "base-ref", "format": "json",
	}), got.impact)
	require.Equal(t, 2, got.impact.TotalAffected)
	require.NotEmpty(t, got.impact.AffectedCommunities)
	require.NotEmpty(t, got.impact.AffectedProcesses)

	require.JSONEq(t, contract(false), marshalString(t, got.envelope))
	require.Equal(t, verdictRefuse, got.envelope.Verdict)

	require.JSONEq(t, callChangeHandler(t, s.handleCheckGuards, map[string]any{"ids": ids, "format": "json"}),
		marshalString(t, map[string]any{"violations": got.guards, "total": len(got.guards)}))
	rules := make([]string, 0, len(got.guards))
	for _, v := range got.guards {
		rules = append(rules, v.RuleName)
	}
	require.ElementsMatch(t, []string{"docs", "no-beta", "layer:alpha"}, rules,
		"alpha-beta is satisfied by the whole change")

	var tests map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(callChangeHandler(t, s.handleGetTestTargets, map[string]any{"ids": ids, "format": "json"})), &tests))
	require.JSONEq(t, string(tests["test_targets"]), marshalString(t, got.tests.targets))
	require.JSONEq(t, string(tests["run_commands"]), marshalString(t, got.tests.runCommands))
	require.JSONEq(t, string(tests["uncovered"]), marshalString(t, got.tests.uncovered))
	require.Equal(t, []testTarget{{File: "caller_test.go", Functions: []string{"TestAlpha"}}}, got.tests.targets)
	require.Equal(t, []string{analysisBeta}, got.tests.uncovered)
	require.Equal(t, 2, got.tests.covered)

	require.JSONEq(t, callChangeHandler(t, s.handleVerifyChange, map[string]any{
		"changes": marshalString(t, analysisSignatureChanges), "format": "json",
	}), marshalString(t, got.verify))
	require.False(t, got.verify.Clean)
	require.NotEmpty(t, got.verify.Violations)
	require.Equal(t, []string{"symbol not found: internal/alpha/a.go::Missing"}, got.verify.Errors)

	// The risk gate, before and after the impact review is acknowledged.
	gated := composeAnalysis(t, s, true).envelope
	require.JSONEq(t, contract(true), marshalString(t, gated))
	require.True(t, hasErrorRiskGate(gated))
	ackRiskSymbols(t, s, analysisAlpha, analysisGamma)
	acked := composeAnalysis(t, s, true).envelope
	require.JSONEq(t, contract(true), marshalString(t, acked))
	require.False(t, hasErrorRiskGate(acked))
}

func TestComposedChangeAnalysisSharesDiscoveryAndWalk(t *testing.T) {
	s := newChangeAnalysisServer(t)
	work := countAnalysisWork(t)

	callChangeHandler(t, s.handleDetectChanges, map[string]any{"scope": "compare", "base_ref": "base-ref", "format": "json"})
	callChangeHandler(t, s.handleChangeContract, map[string]any{"source": "diff", "scope": "compare", "base": "base-ref", "format": "json"})
	require.Equal(t, analysisWork{diffs: 2, walks: 2}, *work, "standalone calls each do their own work")

	*work = analysisWork{}
	composeAnalysis(t, s, false)
	require.Equal(t, analysisWork{diffs: 1, walks: 1}, *work)
}

// outEdgeCounter counts the edge reads the boundary and layer rules make.
type outEdgeCounter struct {
	*store_sqlite.Store
	reads int
}

func (c *outEdgeCounter) GetOutEdges(id string) []*graph.Edge {
	c.reads++
	return c.Store.GetOutEdges(id)
}

func TestGuardFindingsAreEvaluatedOncePerPrediction(t *testing.T) {
	s := newChangeAnalysisServer(t)
	counter := &outEdgeCounter{Store: s.graph.(*store_sqlite.Store)}
	s.graph = counter
	ctx := t.Context()
	all := []string{analysisAlpha, analysisBeta, analysisGamma}

	p := &prediction{changedIDs: all}
	first := s.guardFindings(ctx, p)
	require.NotEmpty(t, first)
	once := counter.reads
	require.Positive(t, once)
	require.Equal(t, first, s.evaluateChange(ctx, p))
	require.Equal(t, first, s.guardFindings(ctx, p))
	require.Equal(t, once, counter.reads, "one evaluation serves every consumer")
	s.evaluateChange(ctx, &prediction{changedIDs: all})
	require.Equal(t, 2*once, counter.reads, "a separate prediction evaluates its own")

	// A clean result is an answer too: it is kept, and stays nil.
	clean := &prediction{changedIDs: []string{analysisGamma}}
	require.Nil(t, s.guardFindings(ctx, clean))
	once = counter.reads
	require.Nil(t, s.guardFindings(ctx, clean))
	require.Equal(t, once, counter.reads)

	// An evaluation cut by its caller is not.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cut := &prediction{changedIDs: all}
	s.guardFindings(cancelled, cut)
	require.False(t, cut.guarded)
}

func TestImpactWalkIsKeptOnlyWhenItFinished(t *testing.T) {
	calls := 0
	finished := func() *analysis.ImpactResult {
		return &analysis.ImpactResult{Risk: analysis.RiskMedium, TotalAffected: 1, TestFiles: []string{"a_test.go"},
			ByDepth: map[int][]analysis.ImpactEntry{1: {{ID: "Caller"}}}}
	}
	truncated := &analysis.ImpactResult{Risk: analysis.RiskMedium, Truncated: true, LowerBound: true}

	t.Run("budget", func(t *testing.T) {
		calls = 0
		stubDetectImpact(t, func(ctx context.Context, _ graph.Reader, _ []string, _ *analysis.CommunityResult, _ *analysis.ProcessResult) *analysis.ImpactResult {
			calls++
			if ctx.Err() != nil {
				return truncated
			}
			return finished()
		})
		p := &prediction{impactIDs: []string{"Alpha"}}
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		require.True(t, p.impactWalk(expired, nil).Truncated)
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.Equal(t, 2, calls)
	})

	t.Run("publication", func(t *testing.T) {
		calls = 0
		stubDetectImpact(t, func(ctx context.Context, _ graph.Reader, _ []string, _ *analysis.CommunityResult, _ *analysis.ProcessResult) *analysis.ImpactResult {
			calls++
			if calls == 1 {
				impactCoordinationWaitsFromContext(ctx).observe(reach.CoordinationWait{Phase: "gate_wait", Attempted: true})
				return truncated
			}
			return finished()
		})
		p := &prediction{impactIDs: []string{"Alpha"}}
		ctx, waits := withImpactCoordinationWaits(t.Context())
		require.True(t, p.impactWalk(ctx, nil).Truncated)
		require.True(t, waits.cutShort(), "the caller that asked for the waits still sees them")
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.Equal(t, 2, calls)
	})

	t.Run("copies", func(t *testing.T) {
		stubDetectImpact(t, func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
			walk := finished()
			walk.TestFiles = append(make([]string, 0, 4), walk.TestFiles...)
			return walk
		})
		p := &prediction{impactIDs: []string{"Alpha"}}
		first, second := p.impactWalk(t.Context(), nil), p.impactWalk(t.Context(), nil)
		first.Risk = analysis.RiskHigh
		first.AffectedCommunities = append(first.AffectedCommunities, "community-0")
		first.TestFiles = append(first.TestFiles, "first_test.go")
		second.TestFiles = append(second.TestFiles, "second_test.go")
		require.Equal(t, []string{"a_test.go", "first_test.go"}, first.TestFiles)
		require.Equal(t, finished(), p.impactWalk(t.Context(), nil))
	})
}
