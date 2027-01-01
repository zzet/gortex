package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// Includes are per caller, not part of the shared detect flight. They never
// change its input, mutate its result, or require another Git or impact walk.
type detectInclude uint8

const (
	detectTests detectInclude = 1 << iota
	detectContract
)

func (s *Server) detectIncludes(ctx context.Context, req mcp.CallToolRequest) (detectInclude, *mcp.CallToolResult) {
	if _, present := req.GetArguments()["include"]; !present {
		return 0, nil
	}
	items, err := req.RequireStringSlice("include")
	if err != nil || len(items) == 0 || len(items) > 2 {
		return 0, invalidDetectArgument("include must be a non-empty array of tests and/or contract")
	}
	var checks detectInclude
	for _, item := range items {
		switch item {
		case "tests":
			checks |= detectTests
		case "contract":
			checks |= detectContract
		default:
			return 0, invalidDetectArgument("include accepts only tests and contract")
		}
	}
	if len(items) == 2 && items[0] == items[1] {
		return 0, invalidDetectArgument("include must not repeat a check")
	}
	if _, ok := req.GetArguments()["offset"]; ok {
		return 0, invalidDetectArgument("include returns a summary; use changeset_id and cursor for details instead of offset")
	}
	return checks, s.detectCheckPolicy(ctx, checks)
}

// Check the policy again on detail reads, even if it allowed the summary.
func (s *Server) detectCheckPolicy(ctx context.Context, checks detectInclude) *mcp.CallToolResult {
	// Facade policies list dispatcher names, not the legacy operations.
	policy := s.effectiveSessionPolicy(ctx)
	legacyHide := policy.hideMode() && policy.preset != FacadeSurfaceVersion
	for _, check := range []struct {
		bit  detectInclude
		tool string
	}{{detectTests, "get_test_targets"}, {detectContract, "change_contract"}} {
		if checks&check.bit != 0 && (s.changeToolBlocked(ctx, check.tool) || legacyHide && !policy.allows(check.tool)) {
			return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeToolBlockedByMode,
				Message: fmt.Sprintf("change.detect requested %q, which the tool policy blocks in this session", check.tool),
				Data:    map[string]any{"tool": "detect_changes", "blocked_tool": check.tool}})
		}
	}
	return nil
}

// Impact is shared with plain detections. Narrow its independent test
// inventory before building either the verification plan or saved details.
func (s *Server) scopedDetectTests(ctx context.Context, comp *detectComputation) *detectComputation {
	if comp.impact == nil || len(comp.impact.TestFiles) == 0 {
		return comp
	}
	repos, bound := s.sessionWorkspaceRepoSet(ctx)
	if !bound {
		return comp
	}
	local, impact := *comp, *comp.impact
	impact.TestFiles = slices.DeleteFunc(slices.Clone(impact.TestFiles), func(file string) bool {
		return !repos[graph.RepoPrefixOfID(file)]
	})
	impact.RefreshSummary()
	local.impact = &impact
	return &local
}

func (checks detectInclude) skip(result map[string]any, status string) {
	if checks&detectTests != 0 {
		result["tests"] = map[string]any{"status": status, "complete": false}
	}
	if checks&detectContract != 0 {
		result["contract"] = map[string]any{"status": status, "complete": false}
	}
}

// includeDetectChecks runs against the unsliced, tracked structural seeds.
// A partial detection can still suggest useful tests and surface violations,
// but it must not give an all-clear for a set it did not fully observe.
func (s *Server) includeDetectChecks(ctx context.Context, budget *detectBudget, snapshot detectSnapshot, comp *detectComputation, result map[string]any) (map[string]any, error) {
	checks := snapshot.Checks
	detail := make(map[string]any)
	ids := comp.impactIDs
	if len(ids) == 0 {
		if result["complete"] == true {
			checks.skip(result, "no_seeds")
		} else {
			checks.skip(result, "unavailable")
		}
	} else if err := s.runDetectChecks(ctx, budget, checks, comp, result, detail); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := contractCoreReadError(ctx); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		detail["impact_seed_ids"] = ids
	}
	if len(comp.diff.ChangedSymbols) > 0 {
		detail["changed_symbols"] = comp.diff.ChangedSymbols
	}
	delete(result, "impact_seed_ids")
	delete(result, "changed_symbols")
	delete(result, "by_depth")
	if comp.impact != nil && len(comp.impact.Boundaries) > 0 {
		result["boundary_count"] = len(comp.impact.Boundaries)
		detail["boundaries"] = comp.impact.Boundaries
		delete(result, "boundaries")
	}
	for _, key := range []string{"affected_communities", "affected_processes", "test_files"} {
		if values, _ := result[key].([]string); len(values) > 0 {
			detail[key] = values
		}
		delete(result, key)
	}
	const shownFiles = 8
	if files, _ := result["changed_files"].([]string); len(files) > shownFiles {
		detail["changed_files"], result["changed_files"] = files, files[:shownFiles]
		result["more_files"] = len(files) - shownFiles
	}
	if files, _ := result["file_changes"].([]analysis.FileChange); len(files) > shownFiles {
		detail["file_changes"], result["file_changes"] = files, files[:shownFiles]
	}
	// Never publish a mixed-generation report or a cursor for it.
	if !snapshot.current(ctx, s) {
		result["complete"] = false
		result["detail"] = "The graph changed during analysis. Repeat change.detect to check the new snapshot."
		checks.skip(result, "snapshot_changed")
		return nil, nil
	}
	return detail, nil
}

// Hydrate the exact seeds once on the selected reader. A missing seed is
// neither a symbol with no tests nor permission to evaluate a smaller set.
func (s *Server) runDetectChecks(ctx context.Context, budget *detectBudget, checks detectInclude, comp *detectComputation, result, detail map[string]any) error {
	ctx, cancel := budget.phaseContext(ctx, 0, 1)
	defer cancel()
	ctx = withContractCoreReadErrors(ctx)
	ids := comp.impactIDs
	started := time.Now()
	nodes, err := graph.GetNodesByIDsContext(ctx, s.readerFor(ctx), ids)
	budget.record("seeds", started)
	if err != nil && !errors.Is(err, ctx.Err()) {
		return err
	}
	if ctx.Err() != nil {
		budget.hit("seeds")
		result["complete"] = false
		checks.skip(result, "budget_exhausted")
		return nil
	}
	ordered := make([]*graph.Node, 0, len(ids))
	for _, id := range ids {
		if nodes[id] == nil {
			result["complete"] = false
			checks.skip(result, "missing_seeds")
			return nil
		}
		ordered = append(ordered, nodes[id])
	}
	complete := result["complete"] == true
	var links *rustTestLinks
	if checks&detectTests != 0 {
		started = time.Now()
		testCtx, stop := budget.phaseContext(ctx, changeTestCap, changeTestShare)
		testCtx = withContractCoreReadErrors(testCtx)
		tests := s.testTargetsWithLookup(testCtx, ids, changeTestDepth, func(id string) *graph.Node { return nodes[id] })
		if err := detectCheckReadError(testCtx); err != nil {
			stop()
			return err
		}
		if testCtx.Err() != nil {
			budget.hit("tests")
			result["complete"] = false
			detectTests.skip(result, "budget_exhausted")
		} else {
			links = tests.rustLinks
			if len(tests.truncated) != 0 {
				result["complete"] = false
			}
			result["tests"] = detectTestSummary(tests, complete, detail)
		}
		stop()
		budget.record("tests", started)
	}
	if checks&detectContract != 0 {
		started = time.Now()
		p := symbolPrediction(ids, ordered)
		p.riskGate = configuredRiskGate()
		p.impact, p.rustLinks = comp.impact, links
		var env changeEnvelope
		if ctx.Err() == nil {
			env = s.assembleEnvelope(ctx, p, s.evaluateChange(ctx, p))
		}
		if ctx.Err() != nil {
			budget.hit("contract")
			result["complete"] = false
			detectContract.skip(result, "budget_exhausted")
		} else {
			whole := complete && p.whole()
			if !whole {
				result["complete"] = false
			}
			result["contract"] = detectContractSummary(env, whole, detail)
		}
		budget.record("contract", started)
	}
	return detectCheckReadError(ctx)
}

// Keep checked adjacency failures local to each check. Only its own soft
// deadline is answered as partial; the outer request still owns cancellation.
func detectCheckReadError(ctx context.Context) error {
	err := contractCoreReadError(ctx)
	if ctx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func detectTestSummary(t testTargetReport, complete bool, detail map[string]any) map[string]any {
	summary := map[string]any{"complete": complete, "execution": "not_run", "total_files": len(t.targets),
		"covered": t.covered, "uncovered": len(t.uncovered), "inferred_candidates": len(t.candidates),
		"run_command_count": len(t.runCommands), "inferred_command_count": len(t.inferredCommands)}
	detail["test_targets"], detail["uncovered"], detail["run_commands"] = t.targets, t.uncovered, t.runCommands
	detail["inferred_candidates"], detail["inferred_run_commands"] = t.candidates, t.inferredCommands
	if len(t.truncated) != 0 {
		// A link seen before the cutoff still counts. Without one we don't
		// know whether a test exists outside the visited prefix.
		var uncovered, unresolved []string
		for _, id := range t.uncovered {
			if t.truncated[id] {
				unresolved = append(unresolved, id)
			} else {
				uncovered = append(uncovered, id)
			}
		}
		summary["complete"], summary["truncated"] = false, true
		summary["uncovered"], summary["unresolved"] = len(uncovered), len(unresolved)
		detail["uncovered"], detail["unresolved"] = uncovered, unresolved
	}
	if len(t.targets) > 0 {
		files := make([]string, 0, 3)
		for _, target := range t.targets[:min(3, len(t.targets))] {
			files = append(files, cutText(target.File, 160))
		}
		summary["first_files"] = files
	}
	// Never present a shortened shell command as runnable.
	if len(t.runCommands) > 0 && len(t.runCommands[0]) <= 384 {
		summary["first_run_command"] = t.runCommands[0]
	}
	return summary
}

func detectContractSummary(env changeEnvelope, complete bool, detail map[string]any) map[string]any {
	if !complete && env.Verdict == verdictAllow {
		env.Verdict = verdictWarn
		env.Reasons = append(env.Reasons, changeReason{Family: "detection", Severity: "warn", Confidence: 1,
			Message: "Partial change detection; verify the full seed set before relying on this verdict."})
	}
	summary := map[string]any{"complete": complete, "verdict": env.Verdict, "classification": env.Classification,
		"risk": env.Risk, "reason_count": len(env.Reasons)}
	if len(env.Reasons) > 0 {
		reasons := changeSortedReasons(env.Reasons)
		detail["reasons"] = reasons
		first := reasons[0]
		first.Message, first.Symbol = cutText(first.Message, 320), cutText(first.Symbol, 160)
		summary["first_reason"] = first
	}
	if cmd := env.VerificationCommand; cmd != "" {
		detail["verification_command"] = []string{cmd}
		if len(cmd) <= 384 {
			summary["verification_command"] = cmd
		}
	}
	if env.StopCondition != "" {
		detail["stop_condition"] = []string{env.StopCondition}
	}
	if env.EditStrategy != nil {
		detail["edit_strategy"] = []*editStrategy{env.EditStrategy}
	}
	detail["contract_inferred_candidates"] = env.InferredCandidates
	detail["contract_inferred_run_commands"] = env.InferredRunCommands
	return summary
}
