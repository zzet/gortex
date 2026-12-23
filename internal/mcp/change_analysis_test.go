//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// No test here uses t.Parallel(): they swap package-level seams and the
// fixture (change_golden_test.go) changes directory.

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

func TestImpactWalkIsKeptOnlyWhenComplete(t *testing.T) {
	complete := func() *analysis.ImpactResult {
		return &analysis.ImpactResult{Risk: analysis.RiskMedium, TotalAffected: 1, TestFiles: []string{"a_test.go"},
			ByDepth: map[int][]analysis.ImpactEntry{1: {{ID: "Caller"}}}}
	}
	stub := func(t *testing.T, walks ...*analysis.ImpactResult) *int {
		calls := 0
		stubDetectImpact(t, func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
			calls++
			return walks[min(calls, len(walks))-1]
		})
		return &calls
	}

	t.Run("truncated under a live context", func(t *testing.T) {
		// The per-lookup timeout and a topology change that crosses a lookup
		// twice both end this way: the caller's context is fine.
		calls := stub(t, &analysis.ImpactResult{Risk: analysis.RiskMedium, Truncated: true, LowerBound: true}, complete())
		p := &prediction{impactIDs: []string{"Alpha"}}
		require.True(t, p.impactWalk(t.Context(), nil).Truncated)
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.False(t, p.impactWalk(t.Context(), nil).Truncated)
		require.Equal(t, 2, *calls)
	})

	t.Run("expired context", func(t *testing.T) {
		calls := stub(t, complete())
		p := &prediction{impactIDs: []string{"Alpha"}}
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		p.impactWalk(expired, nil)
		p.impactWalk(t.Context(), nil)
		p.impactWalk(t.Context(), nil)
		require.Equal(t, 2, *calls)
	})

	t.Run("copies", func(t *testing.T) {
		// A walk that carries labels, with room to append, is the worst case:
		// labelImpact refills those slices from their start.
		walk := complete()
		walk.AffectedCommunities = append(make([]string, 0, 4), "walk")
		walk.AffectedProcesses = append(make([]string, 0, 4), "walk")
		walk.TestFiles = append(make([]string, 0, 4), walk.TestFiles...)
		stub(t, walk)
		p := &prediction{impactIDs: []string{"Alpha"}}
		label := func(name string) *analysis.ImpactResult {
			own := p.impactWalk(t.Context(), nil)
			own.Risk = analysis.RiskHigh
			own.AffectedCommunities = append(own.AffectedCommunities[:0], name)
			own.AffectedProcesses = append(own.AffectedProcesses[:0], name)
			own.TestFiles = append(own.TestFiles, name)
			return own
		}
		first, second := label("first"), label("second")
		for name, own := range map[string]*analysis.ImpactResult{"first": first, "second": second} {
			require.Equal(t, []string{name}, own.AffectedCommunities)
			require.Equal(t, []string{name}, own.AffectedProcesses)
			require.Equal(t, []string{"a_test.go", name}, own.TestFiles)
		}
		require.Equal(t, []string{"walk"}, walk.AffectedCommunities)
		require.Equal(t, complete(), p.impactWalk(t.Context(), nil))
	})
}
