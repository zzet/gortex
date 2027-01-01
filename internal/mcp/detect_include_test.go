//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func detectRequest(options map[string]any) map[string]any {
	return map[string]any{"operation": "detect", "options": options, "output": map[string]any{"format": "json"}}
}

// A real diff large enough to have needed three batches. One guard spans
// batches, the last file violates another, and a single test covers both ends.
func TestDetectIncludeWholeChange(t *testing.T) {
	f := newChangeFixture(t)
	write := func(delta int) {
		for i, path := range []string{"first.go", "last.go"} {
			var src strings.Builder
			src.WriteString("package p\n\n")
			for j := range 46 {
				fmt.Fprintf(&src, "func Seed%02d() int { return %d }\n", i*46+j, delta)
			}
			f.write(path, src.String())
		}
	}
	write(1)
	f.write("seed_test.go", "package p\n\nimport \"testing\"\n\nfunc TestBoth(t *testing.T) { Seed00(); Seed91() }\n")
	mustGit(t, f.dir, "add", ".")
	mustGit(t, f.dir, "commit", "-m", "before")
	write(2)
	f.index()
	f.s.guardRules = []config.GuardRule{
		{Name: "first-needs-last", Kind: "co-change", Source: "first.go", Target: "last.go", Severity: "error", Message: "missing last"},
		{Name: "last-needs-lone", Kind: "co-change", Source: "last.go", Target: "lone.go", Severity: "error", Message: "missing lone"},
	}
	c := newChangeClient(t, f.s, f.ctx)
	var diffs, walks atomic.Int32
	diff, walk := detectGitDiffFn, detectImpactFn
	t.Cleanup(func() { detectGitDiffFn, detectImpactFn = diff, walk })
	detectGitDiffFn = func(ctx context.Context, root, prefix, scope, base string) (*analysis.DiffResult, error) {
		diffs.Add(1)
		return diff(ctx, root, prefix, scope, base)
	}
	detectImpactFn = func(ctx context.Context, g graph.Reader, ids []string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) *analysis.ImpactResult {
		walks.Add(1)
		return walk(ctx, g, ids, communities, processes)
	}
	req := detectRequest(map[string]any{"include": []string{"tests", "contract"}})
	req["source"] = map[string]any{"scope": "all"}
	res := c.call("change", req)
	summary := lifecycleResultPayload(t, res)
	require.Less(t, len(toolResultText(res)), 4000)
	require.NotContains(t, summary, "impact_seed_ids")
	require.NotContains(t, summary, "changed_symbols")
	require.NotContains(t, summary, "by_depth")
	require.EqualValues(t, 92, summary["counts"].(map[string]any)["seed_symbols"])
	tests := summary["tests"].(map[string]any)
	require.EqualValues(t, 2, tests["covered"], "%v", summary)
	require.EqualValues(t, 90, tests["uncovered"])
	require.EqualValues(t, 1, tests["total_files"])
	require.Equal(t, "not_run", tests["execution"])
	contract := summary["contract"].(map[string]any)
	require.Equal(t, "refuse", contract["verdict"])
	require.Contains(t, contract["first_reason"].(map[string]any)["message"], "missing lone")
	require.NotEmpty(t, summary["changeset_id"])
	require.NotEmpty(t, summary["next_cursor"])

	// The disk diff vanishes before paging. The original evidence is still
	// available, byte-budgeted, and not recomputed against the new tree.
	write(1)
	read := func(budget int, warming bool) (map[string][]any, int) {
		t.Helper()
		all := map[string][]any{}
		cursor := summary["next_cursor"]
		for pages := 1; ; pages++ {
			require.Less(t, pages, 100)
			req := detectRequest(map[string]any{"changeset_id": summary["changeset_id"], "cursor": cursor})
			req["output"].(map[string]any)["max_bytes"] = budget
			res := c.call("change", req)
			page := lifecycleResultPayload(t, res)
			if warming {
				require.Contains(t, page, "warming")
			}
			require.Equal(t, summary["changeset_id"], page["changeset_id"])
			require.Equal(t, true, page["saved"])
			require.LessOrEqual(t, len(toolResultText(res)), budget)
			if pages == 1 {
				require.Contains(t, page["evidence"], "reasons")
				require.Contains(t, page["evidence"], "test_targets")
			}
			for k, v := range page["evidence"].(map[string]any) {
				all[k] = append(all[k], v.([]any)...)
			}
			if page["next_cursor"] == nil {
				return all, pages
			}
			require.NotEqual(t, cursor, page["next_cursor"])
			cursor = page["next_cursor"]
		}
	}
	whole, pages := read(40000, false)
	require.Equal(t, 1, pages)
	require.Len(t, whole["impact_seed_ids"], 92)
	require.Len(t, whole["uncovered"], 90)
	require.Len(t, whole["test_targets"], 1)
	require.Contains(t, fmt.Sprint(whole["test_targets"]), "TestBoth")
	require.NotContains(t, fmt.Sprint(whole["reasons"]), "missing last")
	require.Contains(t, fmt.Sprint(whole["reasons"]), "missing lone")
	paged, pages := read(1800, false)
	require.Greater(t, pages, 2)
	require.Equal(t, whole, paged)
	f.s.readinessBroadcaster.publish(map[string]any{"phase": "parallel_parse", "ready": false})
	warm, pages := read(1800, true)
	require.Greater(t, pages, 2)
	require.Equal(t, whole, warm)
	require.EqualValues(t, 1, diffs.Load())
	require.EqualValues(t, 1, walks.Load())
}

func TestDetectIncludeCursorScope(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	c := newChangeClient(t, f.s, f.ctx)
	req := detectRequest(map[string]any{"include": []string{"tests"}})
	req["target"] = map[string]any{"file": "target.go"}
	first := lifecycleResultPayload(t, c.call("change", req))
	require.NotContains(t, first, "contract")
	require.NotEmpty(t, first["changeset_id"])
	page := detectRequest(map[string]any{"changeset_id": first["changeset_id"], "cursor": first["next_cursor"]})
	other := newChangeClient(t, f.s, WithSessionID(context.Background(), "different"))
	c.refused(other.call("change", page), "stale_cursor")
	second := lifecycleResultPayload(t, c.call("change", req))
	c.refused(c.call("change", detectRequest(map[string]any{"changeset_id": second["changeset_id"], "cursor": first["next_cursor"]})), "stale_cursor")
	f.s.toolPolicyOperatorDeny = map[string]bool{"get_test_targets": true}
	c.refused(c.call("change", req), "tool_blocked_by_mode")
	c.refused(c.call("change", page), "tool_blocked_by_mode")
	onlyContract := lifecycleResultPayload(t, c.call("change", detectRequest(map[string]any{"include": []string{"contract"}})))
	require.NotContains(t, onlyContract, "tests")
	require.NotEmpty(t, onlyContract["contract"])
	f.s.toolPolicyOperatorDeny = map[string]bool{"change_contract": true}
	c.refused(c.call("change", detectRequest(map[string]any{"include": []string{"tests", "contract"}})), "tool_blocked_by_mode")
	lifecycleResultPayload(t, c.call("change", page))
	f.write("target.go", changeTargetSrc)
	f.publish("target.go")
	c.refused(c.call("change", page), "stale_cursor")
	f.s.ReleaseSession("owner")
	require.Empty(t, f.s.detectPages.list("owner"))
}

func TestDetectIncludeOptions(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	schema := lifecycleResultPayload(t, c.call("capabilities", map[string]any{"domain": "change", "operation": "detect", "detail": "schema"}))
	props := schema["input_schema"].(map[string]any)["properties"].(map[string]any)
	opts := props["options"].(map[string]any)["properties"].(map[string]any)
	require.Contains(t, opts, "changeset_id")
	require.Contains(t, opts, "cursor")
	require.Contains(t, opts, "include")
	items := opts["include"].(map[string]any)["items"].(map[string]any)
	require.ElementsMatch(t, []any{"tests", "contract"}, items["enum"])
	require.Contains(t, schema["summary"], "include")
	for _, v := range []any{"tests", []string{}, []string{"tests", "tests"}, []string{"guards"}, []any{"tests", 2}} {
		c.refused(c.call("change", detectRequest(map[string]any{"include": v})), "invalid_argument")
	}
	for _, v := range []map[string]any{{"cursor": "bad"}, {"changeset_id": "unknown"}, {"include": []string{"tests"}, "changeset_id": "a", "cursor": "b"}} {
		c.refused(c.call("change", detectRequest(v)), "invalid_argument")
	}
	f.write("notes.unindexed", "docs only\n")
	plain := lifecycleResultPayload(t, c.call("change", detectRequest(nil)))
	require.Contains(t, plain, "impact_seed_ids")
	require.NotContains(t, plain, "changeset_id")
	require.NotContains(t, plain, "tests")
	out := lifecycleResultPayload(t, c.call("change", detectRequest(map[string]any{"include": []string{"tests", "contract"}})))
	require.Equal(t, []any{"notes.unindexed"}, out["changed_files"])
	require.NotContains(t, out, "next_cursor")
	for _, k := range []string{"tests", "contract"} {
		require.Equal(t, "no_seeds", out[k].(map[string]any)["status"])
		require.NotContains(t, out[k], "verdict")
	}
}

func TestDetectIncludePartialAndBudget(t *testing.T) {
	f := newChangeFixture(t)
	target := detectTarget{root: f.dir, include: detectTests | detectContract}
	snap := f.s.detectSnapshot(f.ctx, target)
	comp := &detectComputation{diff: &analysis.DiffResult{}, impactIDs: []string{"target.go::Target"}, impact: &analysis.ImpactResult{Risk: analysis.RiskLow}}
	comp.impact.Boundaries = make([]graph.EpistemicBoundary, 11)
	result := map[string]any{"complete": false, "boundaries": comp.impact.Boundaries}
	detail, err := f.s.includeDetectChecks(f.ctx, newDetectBudget(f.ctx), snap, comp, result)
	require.NoError(t, err)
	require.Equal(t, false, result["tests"].(map[string]any)["complete"])
	require.Equal(t, 11, result["boundary_count"])
	require.Len(t, detail["boundaries"], 11)
	require.NotContains(t, result, "boundaries")
	require.Equal(t, verdictWarn, result["contract"].(map[string]any)["verdict"])
	require.Equal(t, false, result["contract"].(map[string]any)["complete"])
	budget := newDetectBudget(f.ctx)
	budget.soft = time.Now().Add(-time.Second)
	result = map[string]any{"complete": true}
	_, err = f.s.includeDetectChecks(f.ctx, budget, snap, comp, result)
	require.NoError(t, err)
	require.Equal(t, false, result["complete"])
	for _, k := range []string{"tests", "contract"} {
		require.Equal(t, "budget_exhausted", result[k].(map[string]any)["status"])
	}
}

func TestDetectIncludeSnapshotChangesDuringRead(t *testing.T) {
	f := newChangeFixtureOn(t, true)
	target := detectTarget{root: f.dir, include: detectTests | detectContract}
	snap := f.s.detectSnapshot(f.ctx, target)
	comp := &detectComputation{diff: &analysis.DiffResult{}, impactIDs: []string{"target.go::Target"}, impact: &analysis.ImpactResult{Risk: analysis.RiskLow}}
	f.write("user.go", "package p\n\nfunc User() int { return 7 }\n")
	f.publish("user.go")
	result := map[string]any{"complete": true}
	detail, err := f.s.includeDetectChecks(f.ctx, newDetectBudget(f.ctx), snap, comp, result)
	require.NoError(t, err)
	require.Empty(t, detail)
	require.Equal(t, false, result["complete"])
	require.NotContains(t, result, "changeset_id")
	require.NotContains(t, result, "next_cursor")
	for _, key := range []string{"tests", "contract"} {
		require.Equal(t, "snapshot_changed", result[key].(map[string]any)["status"])
	}
}

func TestDetectIncludeSummaryWithoutStorage(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	f.s.detectPages.ceiling = 1
	c := newChangeClient(t, f.s, f.ctx)
	result := lifecycleResultPayload(t, c.call("change", detectRequest(map[string]any{"include": []string{"tests", "contract"}})))
	require.Equal(t, "snapshot_store_unavailable", result["detail_unavailable"])
	require.NotContains(t, result, "next_cursor")
	require.NotEmpty(t, result["contract"].(map[string]any)["verdict"])
	require.EqualValues(t, 1, result["tests"].(map[string]any)["uncovered"])
}

func TestDetectIncludeMixedCommands(t *testing.T) {
	f := newChangeFixture(t)
	// The Rust commands are a shared prefix of the test-target commands.
	// The contract appends its own Go verification, not the targeted test.
	commands := []string{"cargo test", "go test -run TestTarget ."}
	p := &prediction{
		source: "symbols", touchedFiles: []string{"lib.rs", "target.go"},
		nodes:     []*graph.Node{{Language: "rust"}, {Language: "go"}},
		impact:    &analysis.ImpactResult{TestFiles: []string{"target_test.go"}},
		rustLinks: &rustTestLinks{commands: commands[:1]},
	}
	env := f.s.assembleEnvelope(f.ctx, p, nil)
	require.Contains(t, env.VerificationCommand, "cargo test && go ")
	require.Contains(t, env.VerificationCommand, "test -race")
	require.Equal(t, "go test -run TestTarget .", commands[1])
}

func TestDetectIncludeHonorsConfiguredRiskGate(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE", "1")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	c := newChangeClient(t, f.s, f.ctx)
	const id = "target.go::Target"
	standalone := lifecycleResultPayload(t, c.call("change", map[string]any{"operation": "contract", "target": map[string]any{"symbols": []string{id}}, "output": map[string]any{"format": "json"}}))
	require.Equal(t, "refuse", standalone["verdict"], "%v", standalone)
	require.Contains(t, fmt.Sprint(standalone["reasons"]), "risk_gate")
	detected := lifecycleResultPayload(t, c.call("change", detectRequest(map[string]any{"include": []string{"contract"}})))
	contract := detected["contract"].(map[string]any)
	require.Equal(t, standalone["verdict"], contract["verdict"])
	require.Equal(t, "risk_gate", contract["first_reason"].(map[string]any)["family"])
	require.False(t, f.s.hasFreshAck(id))
}

func TestDetectIncludeLegacyPolicy(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	call := func(options map[string]any) *mcp.CallToolResult {
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "detect_changes", options
		res, err := f.s.handleDetectChanges(f.ctx, req)
		require.NoError(t, err)
		return res
	}
	policy := func(mode string) {
		f.s.toolPolicy = newToolPolicy(ToolPolicyConfig{Allow: []string{"detect_changes"}, Mode: mode}, f.s.logger)
	}
	policy(toolPolicyModeDefer)
	out := lifecycleResultPayload(t, call(map[string]any{"include": []string{"tests", "contract"}}))
	page := map[string]any{"changeset_id": out["changeset_id"], "cursor": out["next_cursor"]}
	require.Contains(t, lifecycleResultPayload(t, call(page)), "evidence")
	policy(toolPolicyModeHide)
	for _, options := range []map[string]any{{"include": []string{"tests"}}, {"include": []string{"contract"}}, page} {
		res := call(options)
		require.True(t, res.IsError, toolResultText(res))
		require.Contains(t, toolResultText(res), "tool_blocked_by_mode")
	}
}

func TestDetectIncludeScopedEvidence(t *testing.T) {
	s, g := setupContractMultiRepoServer(t, "provider", "client")
	t.Cleanup(s.DrainBackground)
	dir := s.repoRootFor("provider")
	mustGit(t, dir, "init", "-b", "main")
	mustGit(t, dir, "add", "main.go")
	mustGit(t, dir, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Existing() { println(1) }\n"), 0644))
	const id = "provider/main.go::Existing"
	const other = "client/private_test.go::TestPrivate"
	g.AddBatch([]*graph.Node{
		{ID: id, Name: "Existing", FilePath: "provider/main.go", RepoPrefix: "provider", WorkspaceID: "shared", Kind: graph.KindFunction, Language: "go", StartLine: 3, EndLine: 3},
		{ID: other, Name: "TestPrivate", FilePath: "client/private_test.go", RepoPrefix: "client", WorkspaceID: "shared", Kind: graph.KindFunction, Language: "go", Meta: map[string]any{"is_test": true}},
	}, []*graph.Edge{
		{From: other, To: id, Kind: graph.EdgeCalls, Confidence: 1, CrossRepo: true, Origin: graph.OriginASTResolved},
		{From: other, To: id, Kind: graph.EdgeTests, Confidence: 1, CrossRepo: true, Origin: graph.OriginASTResolved},
	})
	s.multiIndexer.CompleteStartupRelations()
	check := func(ctx context.Context, want int) {
		t.Helper()
		call := func(args map[string]any) map[string]any {
			t.Helper()
			res, err := s.handleDetectChanges(ctx, makeReq("detect_changes", args))
			require.NoError(t, err)
			return lifecycleResultPayload(t, res)
		}
		summary := call(map[string]any{"repo": "provider", "include": []string{"tests", "contract"}})
		tests := summary["tests"].(map[string]any)
		require.EqualValues(t, want, tests["covered"], "%v", summary)
		require.EqualValues(t, want, tests["total_files"])
		page := call(map[string]any{"changeset_id": summary["changeset_id"], "cursor": summary["next_cursor"]})
		if want == 0 {
			require.EqualValues(t, 0, tests["run_command_count"])
			require.NotContains(t, fmt.Sprint(summary, page), "private_test.go")
			require.NotContains(t, fmt.Sprint(summary, page), "TestPrivate")
		} else {
			require.Contains(t, fmt.Sprint(summary), "client/private_test.go")
			require.Contains(t, fmt.Sprint(page), "TestPrivate")
		}
	}
	check(outlineBoundContext(s, "restricted", "shared", map[string]bool{"provider": true}), 0)
	check(WithSessionID(t.Context(), "all"), 1)
}

func TestDetectIncludeCallerLimit(t *testing.T) {
	for _, lang := range []string{"go", "rust"} {
		t.Run(lang, func(t *testing.T) {
			f := newChangeFixture(t)
			// No tier exceeds impact's 50 rows, but the caller walk has a
			// cumulative 100-node limit. A missing link is not conclusive.
			node := func(name string) string {
				n := &graph.Node{ID: name + "." + lang + "::" + name, Name: name, FilePath: name + "." + lang, Language: lang, Kind: graph.KindFunction}
				f.s.graph.AddNode(n)
				return n.ID
			}
			seed := node("Seed")
			parent := seed
			for level, count := range []int{49, 49, 10} {
				var child string
				for i := range count {
					child = node(fmt.Sprintf("Helper%d_%d", level, i))
					f.s.graph.AddEdge(&graph.Edge{From: child, To: parent, Kind: graph.EdgeCalls, Confidence: 1, Origin: graph.OriginASTResolved})
				}
				parent = child
			}
			comp := &detectComputation{impactIDs: []string{seed, node("NoCallers")}}
			result, detail := map[string]any{"complete": true}, map[string]any{}
			require.NoError(t, f.s.runDetectChecks(f.ctx, newDetectBudget(f.ctx), detectTests, comp, result, detail))
			tests := result["tests"].(map[string]any)
			require.Equal(t, false, result["complete"], "%v", tests)
			require.Equal(t, false, tests["complete"])
			require.Equal(t, true, tests["truncated"])
			require.Equal(t, 1, tests["unresolved"])
			require.Equal(t, []string{seed}, detail["unresolved"])
			require.Equal(t, []string{comp.impactIDs[1]}, detail["uncovered"])
			if lang == "rust" {
				// Even a contract-only call uses the bounded Rust walk to
				// select its verification command.
				comp.impact = &analysis.ImpactResult{Risk: analysis.RiskLow}
				result = map[string]any{"complete": true}
				require.NoError(t, f.s.runDetectChecks(f.ctx, newDetectBudget(f.ctx), detectContract, comp, result, detail))
				contract := result["contract"].(map[string]any)
				require.Equal(t, false, result["complete"])
				require.Equal(t, false, contract["complete"])
				require.NotEqual(t, verdictAllow, contract["verdict"])
			}
		})
	}
}

type detectCheckStore struct {
	graph.Store
	first   bool
	failure error
}

func (s *detectCheckStore) GetNodeIDsByKindsContext(ctx context.Context, ids []string, kinds []graph.NodeKind) (map[string]struct{}, error) {
	if !s.first {
		s.first = true
		if s.failure != nil {
			return nil, s.failure
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return graph.GetNodeIDsByKindsContext(ctx, s.Store, ids, kinds)
}

func TestDetectIncludePhaseReadErrors(t *testing.T) {
	f := newChangeFixture(t)
	installContractCoreKindTestRuntime(t, f.s)
	store := &detectCheckStore{Store: f.s.graph}
	f.s.graph = store
	ctx := withContractCoreReadErrors(f.ctx)
	comp := &detectComputation{impactIDs: []string{"target.go::Target"}, impact: &analysis.ImpactResult{Risk: analysis.RiskLow}}
	budget := newDetectBudget(ctx)
	budget.soft = time.Now().Add(800 * time.Millisecond)
	result := map[string]any{"complete": true}
	require.NoError(t, f.s.runDetectChecks(ctx, budget, detectTests|detectContract, comp, result, map[string]any{}))
	require.True(t, store.first)
	require.NoError(t, contractCoreReadError(ctx))
	require.Equal(t, "budget_exhausted", result["tests"].(map[string]any)["status"])
	require.NotEmpty(t, result["contract"].(map[string]any)["verdict"])
	store.first, store.failure = false, errors.New("failed endpoint read")
	require.ErrorIs(t, f.s.runDetectChecks(ctx, newDetectBudget(ctx), detectTests, comp, result, map[string]any{}), store.failure)
}

type cancelDetectMarshal struct{ cancel context.CancelFunc }

func (row cancelDetectMarshal) MarshalJSON() ([]byte, error) {
	row.cancel()
	return []byte(`"row"`), nil
}

func TestDetectIncludeUndeliveredSummaryKeepsPages(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	c := newChangeClient(t, f.s, f.ctx)
	var pages []map[string]any
	for range changeRecordsPerSession {
		out := lifecycleResultPayload(t, c.call("change", detectRequest(map[string]any{"include": []string{"tests"}})))
		pages = append(pages, detectRequest(map[string]any{"changeset_id": out["changeset_id"], "cursor": out["next_cursor"]}))
	}
	req := detectRequest(map[string]any{"include": []string{"tests"}})
	req["output"].(map[string]any)["max_bytes"] = 600
	failed := c.call("change", req)
	require.True(t, failed.IsError, toolResultText(failed))
	require.Contains(t, toolResultText(failed), "output budget")

	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	_, err := f.s.detectSummaryWithDetails(ctx, makeReq("detect_changes", nil), detectSnapshot{}, map[string]any{},
		map[string]any{"changed_symbols": []cancelDetectMarshal{{cancel}}})
	require.ErrorIs(t, err, context.Canceled)
	for _, page := range pages {
		require.Contains(t, lifecycleResultPayload(t, c.call("change", page)), "evidence")
	}
}

func TestDetectIncludeWarmingSummaryBudget(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a+1 }\n")
	f.publish("target.go")
	c := newChangeClient(t, f.s, f.ctx)
	req := detectRequest(map[string]any{"include": []string{"tests"}})
	cold := c.call("change", req)
	require.False(t, cold.IsError, toolResultText(cold))
	budget := len(toolResultText(cold)) + 160
	req["output"].(map[string]any)["max_bytes"] = budget
	f.s.readinessBroadcaster.publish(map[string]any{"phase": "parallel_parse", "ready": false})
	warm := c.call("change", req)
	require.True(t, warm.IsError, toolResultText(warm))
	require.Contains(t, toolResultText(warm), "output budget")
	require.Len(t, f.s.detectPages.list("owner"), 1)
	req["output"].(map[string]any)["max_bytes"] = budget + 800
	warm = c.call("change", req)
	require.Contains(t, lifecycleResultPayload(t, warm), "warming")
	require.LessOrEqual(t, len(toolResultText(warm)), budget+800)
}
