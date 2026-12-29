//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func TestChangeFileDetectScopesBeforeFreshnessAndImpact(t *testing.T) {
	s, root := newRelationFixture(t)
	// Target has a caller. Other is unrelated, dirty and awaiting graph
	// publication. Neither its receipt nor Target's caller should leak into
	// the other file's answer.
	writeUnindexed(t, root, "target.go", "package p\n\nfunc Target() { println(1) }\n")
	other := writeUnindexed(t, root, "other.go", "package p\n\nfunc Other() { println(2) }\n")
	pendingFreshnessReceipt(s, "receipt-other", "", other, 1)
	detect := func(file, scope string) map[string]any {
		t.Helper()
		source := map[string]any{"scope": scope}
		if scope == "compare" {
			source["base_ref"] = "HEAD^"
		}
		res := changeFileCall(t, s, "detect", file, source)
		require.False(t, res.IsError, toolResultText(res))
		return unmarshalResult(t, res)
	}
	assertTarget := func(scope string) {
		t.Helper()
		p := detect("./target.go", scope)
		require.Equal(t, []any{"target.go"}, p["changed_files"])
		require.Equal(t, "target.go", p["file_changes"].([]any)[0].(map[string]any)["path"])
		require.Len(t, p["file_changes"], 1)
		require.Len(t, p["changed_symbols"], 1)
		require.Equal(t, targetID(t, s), p["changed_symbols"].([]any)[0].(map[string]any)["id"])
		require.NotContains(t, p, "graph_freshness")
		require.Contains(t, fmt.Sprint(p["by_depth"]), "Caller")
	}
	assertTarget("unstaged")
	assertTarget("all")
	unrelated := detect(other, "unstaged")
	require.Equal(t, []any{"other.go"}, unrelated["changed_files"])
	require.Equal(t, []any{"other.go"}, unrelated["pending_files"])
	require.Equal(t, float64(0), unrelated["total_affected"])
	clean := []string{"namer.go", "absent.go", "*.go", "tar[g]et.go"}
	const exclude = ":(exclude)other.go"
	if runtime.GOOS == "windows" {
		// filepath.IsLocal rejects colons before Git sees the pathspec.
		res := changeFileCall(t, s, "detect", exclude, map[string]any{"scope": "all"})
		require.True(t, res.IsError, toolResultText(res))
		var invalid StructuredError
		require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &invalid))
		require.Equal(t, ErrCodeInvalidArgument, invalid.ErrorCode)
	} else {
		clean = append(clean, exclude)
	}
	for _, file := range clean {
		p := detect(file, "all")
		require.Equal(t, file, p["target_file"])
		require.Empty(t, p["changed_files"])
		require.Empty(t, p["changed_symbols"])
		require.Contains(t, p["summary"], file)
	}
	checkoutMutationGit(t, root, "add", ".")
	assertTarget("staged")
	require.Empty(t, detect("target.go", "unstaged")["changed_files"])
	checkoutMutationGit(t, root, "commit", "-qm", "both files")
	assertTarget("compare")
	res := changeFileCall(t, s, "detect", "target.go", map[string]any{"scope": "compare", "base_ref": "no-such-ref"})
	require.True(t, res.IsError, "a failed diff cannot establish a clean file")
}

func TestChangeFileRustVerus(t *testing.T) {
	s, root := newRelationFixture(t)
	const checked = `verus! {
    pub open spec fn agrees(x: u64) -> bool {
        x =~= 1
    }
    spec fn check(x: u64) -> bool { agrees(x) }
}`
	const unsupported = "verus!(spec fn hidden() -> bool { true });"
	writeUnindexed(t, root, "lib.rs", checked)
	writeUnindexed(t, root, "other.rs", unsupported)
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-qm", "initial declarations")
	paths := []string{
		writeUnindexed(t, root, "lib.rs", strings.Replace(checked, "=~= 1", "=~= 2", 1)),
		writeUnindexed(t, root, "other.rs", strings.Replace(unsupported, "true", "false", 1)),
	}
	_, err := s.indexer.IncrementalReindexPaths(root, paths)
	require.NoError(t, err)
	call := func(op, file string) map[string]any {
		t.Helper()
		res := changeFileCall(t, s, op, file, nil)
		require.False(t, res.IsError, toolResultText(res))
		return unmarshalResult(t, res)
	}
	detected := call("detect", "lib.rs")
	require.Contains(t, detected["impact_seed_ids"], "lib.rs::agrees")
	require.Contains(t, fmt.Sprint(detected["by_depth"]), "lib.rs::check")
	require.NotContains(t, detected, "partial_files")

	res := callChangeTool(t, s.handleVerifyChange, "verify_change", map[string]any{
		"changes": `[{"symbol_id":"lib.rs::agrees","new_signature":"fn agrees(x: u64, limit: u64) -> bool"}]`,
	})
	var verified analysis.VerifyResult
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &verified))
	require.Len(t, verified.Violations, 1, "%+v", verified)
	require.Equal(t, "lib.rs::check", verified.Violations[0].SymbolID)

	for _, op := range []string{"impact", "detect"} {
		partial := call(op, "other.rs")
		require.Equal(t, false, partial["complete"], op)
		require.Equal(t, "UNKNOWN", partial["risk"], op)
		require.Contains(t, partial["partial_files"], "other.rs")
		require.Contains(t, partial["summary"], "Verus")
	}
}

func TestChangeFileDetectUntrackedBeyondCap(t *testing.T) {
	s, root := newRelationFixture(t)
	writeUnindexed(t, root, ".gitignore", "ignored.go\n")
	writeUnindexed(t, root, "ignored.go", "package p\n")
	require.NoError(t, os.Mkdir(filepath.Join(root, "new"), 0o755))
	for i := 0; i <= analysis.MaxUntrackedWorktreeFiles; i++ {
		writeUnindexed(t, root, fmt.Sprintf("new/%d.go", i), "package p\n")
	}
	const file = "new/widget[1].go"
	writeUnindexed(t, root, file, "package p\n\nfunc Added() {}\n")
	writeUnindexed(t, root, "target.go", "package p\n\nfunc Target() { println(1) }\n")
	for _, scope := range []string{"unstaged", "all", "staged"} {
		res := changeFileCall(t, s, "detect", file, map[string]any{"scope": scope})
		require.False(t, res.IsError, toolResultText(res))
		p := unmarshalResult(t, res)
		require.NotContains(t, p, "untracked_truncated")
		if scope == "staged" {
			require.Empty(t, p["changed_files"])
			continue
		}
		require.Equal(t, []any{file}, p["changed_files"])
		require.Equal(t, true, p["file_changes"].([]any)[0].(map[string]any)["untracked"])
		require.Len(t, p["changed_symbols"], 1)
		symbol := p["changed_symbols"].([]any)[0].(map[string]any)
		require.Equal(t, "Added", symbol["name"])
		require.Equal(t, true, symbol["untracked"])
		require.Equal(t, []any{}, p["impact_seed_ids"])
		require.Equal(t, float64(0), p["total_affected"])
	}
	p := unmarshalResult(t, changeFileCall(t, s, "detect", "ignored.go", nil))
	require.Empty(t, p["changed_files"])
}

func TestChangeFileDetectRenamesAndDeletions(t *testing.T) {
	s, root := newRelationFixture(t)
	checkoutMutationGit(t, root, "mv", "target.go", "renamed file.go")
	checkoutMutationGit(t, root, "mv", "caller.go", "elsewhere.go")
	checkoutMutationGit(t, root, "rm", "other.go")
	for _, file := range []string{"target.go", "renamed file.go"} {
		p := unmarshalResult(t, changeFileCall(t, s, "detect", file, map[string]any{"scope": "staged"}))
		require.Equal(t, []any{"renamed file.go", "target.go"}, p["changed_files"])
		require.Equal(t, []any{map[string]any{"path": "renamed file.go", "previous_path": "target.go", "change_kind": "renamed"}}, p["file_changes"])
		require.Len(t, p["changed_symbols"], 1)
		require.Equal(t, targetID(t, s), p["changed_symbols"].([]any)[0].(map[string]any)["id"])
	}
	p := unmarshalResult(t, changeFileCall(t, s, "detect", "other.go", map[string]any{"scope": "all"}))
	require.Equal(t, []any{map[string]any{"path": "other.go", "change_kind": "deleted"}}, p["file_changes"])
	require.Len(t, p["changed_symbols"], 1)
	require.Equal(t, "Other", p["changed_symbols"].([]any)[0].(map[string]any)["name"])
}

func TestChangeFileDetectWorktreeDeadline(t *testing.T) {
	stack := newViewStack(t)
	stack.srv.NoteSessionToolPolicy(viewTestSession, FacadeSurfaceVersion, "hide")
	root := stack.worktreeRoot
	stack.initWorktreeGit(t)
	writeUnindexed(t, root, "edit.go", primitiveWorktreeSource)
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-qm", "base")
	edit := writeUnindexed(t, root, "edit.go", "package repo\n\nfunc New() { println(1) }\n")
	writeUnindexed(t, root, "noise.go", "package repo\n\nfunc Noise() {}\n")
	callWithOutput := func(file string, budget time.Duration, output map[string]any) *mcp.CallToolResult {
		t.Helper()
		args := worktreeViewArgs()
		args["operation"] = "detect"
		args["target"] = map[string]any{"file": file}
		repo := "repo"
		if filepath.Dir(file) == "wt" {
			repo = "wt"
		}
		args["options"] = map[string]any{"repo": repo, "answer_deadline": time.Now().Add(budget).Format(time.RFC3339Nano)}
		args["output"] = output
		res, err := stack.callWithView(t, filepath.Dir(root), "change", args, func(ctx context.Context) (*mcp.CallToolResult, error) {
			return stack.srv.handleFacade(ctx, "change", makeReq("change", args))
		})
		require.NoError(t, err)
		return res
	}
	call := func(file string, budget time.Duration) *mcp.CallToolResult {
		t.Helper()
		return callWithOutput(file, budget, map[string]any{"format": "json"})
	}
	for _, path := range []string{"repo/edit.go", "edit.go", "wt/edit.go", edit} {
		res := call(path, 10*time.Second)
		require.False(t, res.IsError, toolResultText(res))
		p := decodeFileOpsResult(t, res)
		require.Equal(t, root, p["repo_root"])
		require.Equal(t, []any{"edit.go"}, p["changed_files"])
		require.Contains(t, fmt.Sprint(p["changed_symbols"]), "New")
	}
	require.True(t, call("other/other.go", time.Second).IsError)
	require.True(t, call(filepath.Join(stack.repoRoot, "edit.go"), time.Second).IsError)
	t.Run("caller-deadline-before-scoped-answer", func(t *testing.T) {
		args := worktreeViewArgs()
		args["operation"] = "detect"
		args["target"] = map[string]any{"file": "repo/edit.go"}
		args["options"] = map[string]any{"repo": "repo"}
		args["output"] = map[string]any{"format": "json"}
		res, err := stack.callWithView(t, stack.repoRoot, "change", args, func(ctx context.Context) (*mcp.CallToolResult, error) {
			control := checkoutControlFromContext(ctx)
			if control == nil || !control.CheckoutScoped {
				return nil, fmt.Errorf("detect request did not enter the checkout control path")
			}
			answer := time.Now().Add(10 * time.Second)
			req := makeReq("detect_changes", map[string]any{
				"repo": "repo", "path": "repo/edit.go", "answer_deadline": answer.Format(time.RFC3339Nano),
			})
			target, err := stack.srv.resolveDetectTarget(ctx, req)
			if err != nil {
				return nil, err
			}
			if target.file != "edit.go" || target.root != root {
				return nil, fmt.Errorf("detect target = %q in %q, want edit.go in %q", target.file, target.root, root)
			}
			ctx, cancel := context.WithDeadline(ctx, answer)
			cancel()
			_, answered := stack.srv.detectChangesByDeadline(ctx, req, target)
			if answered {
				return nil, fmt.Errorf("the answer timer must defer to the caller's deadline")
			}
			return stack.srv.handleDetectChanges(ctx, req)
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, toolResultText(res), context.Canceled.Error())
	})
	require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(t.Context(), viewTestWorktree))
	p := decodeFileOpsResult(t, call("wt/edit.go", 10*time.Second))
	require.Equal(t, []any{"edit.go"}, p["changed_files"])
	require.Equal(t, "pending", p["graph_status"])
	require.Empty(t, p["changed_symbols"])
	blockedGit(t)
	p = decodeFileOpsResult(t, call("repo/edit.go", 200*time.Millisecond))
	require.Equal(t, true, p["files_pending"])
	require.Equal(t, "edit.go", p["target_file"])
	require.Equal(t, root, p["repo_root"])
	require.Empty(t, p["changed_files"])
	t.Run("compact-scoped-fallback", func(t *testing.T) {
		res := callWithOutput("repo/edit.go", 200*time.Millisecond, map[string]any{"compact": true})
		require.False(t, res.IsError, toolResultText(res))
		text := toolResultText(res)
		require.Contains(t, text, "detect_v1\t")
		require.Contains(t, text, "repo\t\"repo\"\n")
		require.Contains(t, text, "target_file\t\"edit.go\"\n")
		require.Contains(t, text, "complete\tfalse\n")
		require.Contains(t, text, "graph_status\t\"pending\"\n")
	})
}

func TestChangeFileGuardsAndTestsUseFileDefinitions(t *testing.T) {
	s, _ := guardsOverlayFixture(t)
	s.guardRules = []config.GuardRule{{Name: "forbid database", Kind: "boundary", Source: "internal/api", Target: "internal/db"}}
	const testID = "internal/api/h_test.go::TestHandle"
	const uncovered = cgAPIFile + "::Parse[A,B]"
	s.graph.AddNode(&graph.Node{ID: testID, Kind: graph.KindFunction, Name: "TestHandle", FilePath: "internal/api/h_test.go"})
	s.graph.AddEdge(&graph.Edge{From: testID, To: cgAPIID, Kind: graph.EdgeTests})
	s.graph.AddNode(&graph.Node{ID: uncovered, Kind: graph.KindFunction, Name: "Parse", FilePath: cgAPIFile})
	s.graph.AddNode(&graph.Node{ID: cgAPIFile + "::local", Kind: graph.KindLocal, FilePath: cgAPIFile})
	s.graph.AddNode(&graph.Node{ID: "empty.go", Kind: graph.KindFile, FilePath: "empty.go"})

	call := func(op, file string) map[string]any {
		t.Helper()
		res := changeFileCall(t, s, op, file, nil)
		require.False(t, res.IsError, toolResultText(res))
		return unmarshalResult(t, res)
	}
	const db = "internal/db/q.go"
	require.Contains(t, fmt.Sprint(call("guards", cgAPIFile)["violations"]), "boundary")
	require.Empty(t, call("guards", db)["violations"])
	tests := call("tests", cgAPIFile)
	require.Contains(t, fmt.Sprint(tests["test_targets"]), "TestHandle")
	require.Equal(t, []any{uncovered}, tests["uncovered"])
	require.Equal(t, []any{cgDBID}, call("tests", db)["uncovered"])
	for _, op := range []string{"guards", "tests", "impact"} {
		for _, file := range []string{"empty.go", "missing.go"} {
			res := changeFileCall(t, s, op, file, nil)
			require.True(t, res.IsError)
			require.Contains(t, toolResultText(res), "file_not_indexed")
		}
	}
}

func TestChangeFileCargoLockImpact(t *testing.T) {
	s, root := newRelationFixture(t)
	const lock = "app/Cargo.lock"
	const manifest = "app/Cargo.toml"
	require.NoError(t, os.Mkdir(filepath.Join(root, "app"), 0o755))
	writeUnindexed(t, root, lock, "version = 4\n")
	refusal := func(state string) map[string]any {
		t.Helper()
		res := changeFileCall(t, s, "impact", lock, nil)
		require.True(t, res.IsError)
		var err StructuredError
		require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &err))
		require.Equal(t, ErrCodeFileNotIndexed, err.ErrorCode)
		require.Equal(t, state, err.Data["file_state"])
		return err.Data
	}
	require.NotContains(t, refusal("not_indexed"), "suggestion")
	s.graph.AddNode(&graph.Node{ID: manifest + "::[package]", Kind: graph.KindType, FilePath: manifest, Language: "toml"})
	require.Contains(t, refusal("not_indexed")["suggestion"], manifest)
	s.graph.AddNode(&graph.Node{ID: lock, Kind: graph.KindFile, FilePath: lock})
	suggestion := refusal("no_symbols")["suggestion"]
	require.Contains(t, suggestion, manifest)
	other := changeFileCall(t, s, "tests", lock, nil)
	require.True(t, other.IsError)
	var err StructuredError
	require.NoError(t, json.Unmarshal([]byte(toolResultText(other)), &err))
	require.Equal(t, suggestion, err.Data["suggestion"])
	require.NotContains(t, suggestion, "change.impact")
	res := changeFileCall(t, s, "impact", manifest, nil)
	require.False(t, res.IsError, toolResultText(res))
}

// An indexed Cargo.lock carries one file-owned entry per resolved
// package, and the manifest's dependency node references the exact
// entry its lock proves — so impact on the lockfile reaches the
// dependent manifest instead of refusing.
func TestChangeFileCargoLockIndexedImpact(t *testing.T) {
	s, _ := newRelationFixture(t)
	const lock = "app/Cargo.lock"
	const manifest = "app/Cargo.toml"
	const entry = "app/Cargo.lock::package:serde@1.0.219"
	const dep = "app/Cargo.toml::serde"
	s.graph.AddNode(&graph.Node{ID: lock, Kind: graph.KindFile, FilePath: lock})
	s.graph.AddNode(&graph.Node{ID: manifest, Kind: graph.KindFile, FilePath: manifest})
	s.graph.AddNode(&graph.Node{ID: entry, Kind: graph.KindType, Name: "serde@1.0.219", FilePath: lock, Language: "toml",
		Meta: map[string]any{"ecosystem": "cargo", "path": "serde", "version": "1.0.219"}})
	s.graph.AddNode(&graph.Node{ID: dep, Kind: graph.KindVariable, Name: "serde", FilePath: manifest, Language: "toml"})
	s.graph.AddEdge(&graph.Edge{From: lock, To: entry, Kind: graph.EdgeDefines, FilePath: lock})
	s.graph.AddEdge(&graph.Edge{From: manifest, To: dep, Kind: graph.EdgeDefines, FilePath: manifest})
	s.graph.AddEdge(&graph.Edge{From: dep, To: entry, Kind: graph.EdgeReferences, FilePath: manifest})

	res := changeFileCall(t, s, "impact", lock, nil)
	require.False(t, res.IsError, toolResultText(res))
	require.Contains(t, toolResultText(res), manifest, "impact on the lock entry must reach the dependent manifest")

	// Transitive reach: dep -> serde -> serde_core. Impact seeded
	// at the deepest entry must still reach the manifest two hops
	// out, which only holds when both reference producers carry
	// verified confidence (name-only edges are depth-filtered).
	const core = "app/Cargo.lock::package:serde_core@1.0.219"
	s.graph.AddNode(&graph.Node{ID: core, Kind: graph.KindType, Name: "serde_core@1.0.219", FilePath: lock, Language: "toml"})
	s.graph.AddEdge(&graph.Edge{From: lock, To: core, Kind: graph.EdgeDefines, FilePath: lock})
	s.graph.AddEdge(&graph.Edge{From: entry, To: core, Kind: graph.EdgeReferences, FilePath: lock,
		Origin: graph.OriginASTResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"})
	// The manifest producer's edge carries the same proven stamp.
	for _, e := range s.graph.GetOutEdges(dep) {
		if e != nil && e.Kind == graph.EdgeReferences {
			e.Confidence = 1
			e.ConfidenceLabel = "EXTRACTED"
			e.Origin = graph.OriginASTResolved
		}
	}
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact",
		"target":    map[string]any{"symbols": []any{core}},
		"output":    map[string]any{"format": "json"},
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	require.Contains(t, toolResultText(res), manifest, "depth-2 impact from serde_core must reach the dependent manifest")
}

func TestChangeFileSelectorsFailClosed(t *testing.T) {
	s, root := newRelationFixture(t)
	writeUnindexed(t, root, "target.go", "package p\n\nfunc Target() { println(1) }\n")
	for _, op := range []string{"detect", "guards", "tests", "impact"} {
		for _, file := range []any{nil, "", "  ", 3, []any{"target.go"}, ".", "../target.go", "sub/../target.go", "..\\target.go", "a\x00b", filepath.Join(t.TempDir(), "other.go")} {
			res := changeFileCall(t, s, op, file, nil)
			require.True(t, res.IsError, "%s accepted invalid file %q: %s", op, file, toolResultText(res))
			require.Contains(t, toolResultText(res), "invalid_argument")
		}
		for _, other := range []map[string]any{{"symbols": []any{targetID(t, s)}}, {"ids": "other.go::Other"}, {"path": "other.go"}, {"file": "other.go"}} {
			res := changeFileCall(t, s, op, "target.go", other)
			require.True(t, res.IsError, "%s ignored conflicting %v", op, other)
			require.Contains(t, toolResultText(res), "invalid_argument")
		}
	}
	for _, args := range []map[string]any{
		{"target": nil},
		{"target": map[string]any{"file": nil, "repo": "repo"}},
		{"source": map[string]any{"file": "other.go"}},
		{"options": map[string]any{"ids": targetID(t, s)}},
	} {
		args["operation"] = "detect"
		res, err := s.handleFacade(t.Context(), "change", makeReq("change", args))
		require.NoError(t, err)
		require.True(t, res.IsError, "must not run a whole diff for %v", args)
	}
}

func TestChangeFileCapabilitiesAndRefusalsAgree(t *testing.T) {
	s, _ := setupTestServer(t)
	var advertised []string
	for _, spec := range s.capabilityOperations("change") {
		capability := s.facadeCapability(spec, "schema")
		if capability["available"] != true || spec.Hidden {
			continue
		}
		schema := facadeSchemaMapForTest(t, capability["input_schema"])
		properties := schema["properties"].(map[string]any)
		target, _ := properties["target"].(map[string]any)
		selectors, _ := target["properties"].(map[string]any)
		if selectors["file"] != nil {
			advertised = append(advertised, spec.Operation)
		}
		switch spec.Operation {
		case "detect", "guards", "tests", "impact":
			require.NoError(t, validateFacadeSchema(schema, map[string]any{
				"operation": spec.Operation, "target": map[string]any{"file": "a.go"},
			}, "$"))
			if spec.Operation == "detect" {
				require.NoError(t, validateFacadeSchema(schema, map[string]any{"operation": "detect"}, "$"))
				require.NotContains(t, selectors, "symbol")
			} else {
				require.Contains(t, selectors, "symbols")
				require.Error(t, validateFacadeSchema(schema, map[string]any{"operation": spec.Operation}, "$"))
			}
		}
	}
	for _, op := range []string{"contract", "edit_plan", "pattern", "verify"} {
		res := changeFileCall(t, s, op, "a.go", nil)
		require.True(t, res.IsError)
		var invalid StructuredError
		require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &invalid))
		require.Equal(t, "unsupported_target", invalid.Data["reason"])
		require.Equal(t, "target.file", invalid.Data["field"])
		require.NotContains(t, advertised, op)
		require.ElementsMatch(t, advertised, invalid.Data["accepted_by"])
	}
}
