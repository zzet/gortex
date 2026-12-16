package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
)

func (f *realCheckoutMutationFixture) editSymbol(t testing.TB, cwd, session string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_symbol"
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(t.Context(), session), cwd)
	res, err := f.srv.wrapToolHandler(f.srv.handleEditSymbol)(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

func refreshCheckoutAndWait(t testing.TB, f *realCheckoutMutationFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticket, err := f.srv.lifecycle.RequestCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	require.NoError(t, err)
	select {
	case out := <-ticket.Ticket.Done:
		require.NoError(t, out.Err)
	case <-ctx.Done():
		t.Fatal("checkout refresh did not complete in time")
	}
	require.Eventually(t, func() bool {
		route, found, routeErr := f.store.Catalog().GetCheckoutRoute(ctx, f.checkoutID)
		return routeErr == nil && found && graphview.RouteReady(route)
	}, 15*time.Second, 20*time.Millisecond, "checkout route did not become ready")
}

func requireNoNativeFallbackAndUnchanged(t testing.TB, f *realCheckoutMutationFixture, target string, wantBytes []byte) {
	t.Helper()
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, wantBytes, got, "refused edit_symbol must leave target file unchanged")
	_, refused := f.srv.lifecycle.CheckoutMutationRefusal(t.Context(), f.checkoutID, f.worktree)
	require.False(t, refused, "target ambiguity/drift must not arm checkout-wide native fallback")
}

func decodeStructuredError(t *testing.T, res *mcplib.CallToolResult) StructuredError {
	t.Helper()
	var se StructuredError
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &se), "expected structured error JSON, got: %s", viewResultText(t, res))
	return se
}

func TestSymbolEditAuthorityRequestEligibility(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f := newRealCheckoutMutationFixture(t)
	baseArgs := func() map[string]any {
		return map[string]any{
			"id":         "repo/edit.go::New",
			"old_source": "func New() {}",
			"new_source": "func Updated() {}",
		}
	}
	for _, tc := range []struct {
		name string
		want bool
		fn   func(req *mcplib.CallToolRequest, a map[string]any, freshness *requestFreshness, caps *capabilityRequest)
	}{
		{name: "legacy_edit_symbol", want: true, fn: func(*mcplib.CallToolRequest, map[string]any, *requestFreshness, *capabilityRequest) {}},
		{name: "facade_edit_symbol", want: true, fn: func(req *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			req.Params.Name = "edit"
			req.Params.Arguments = map[string]any{
				"operation":   "symbol",
				"target":      map[string]any{"symbol": "repo/edit.go::New"},
				"match":       "func New() {}",
				"replacement": "func Updated() {}",
			}
		}},
		{name: "dry_run", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["dry_run"] = true
		}},
		{name: "rust_double_colon_local", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "repo/lib.rs::mod::Config::port"
		}},
		{name: "bracketed_route_path", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "app/users/[id]/page.tsx::Page"
		}},
		{name: "extensionless_dockerfile", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "Dockerfile::build"
		}},
		{name: "repo_prefixed_dockerfile", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "repo/Dockerfile::build"
		}},
		{name: "bare_id_without_separator", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "New"
		}},
		{name: "external_namespace", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "ext::fmt::Println"
		}},
		{name: "builtin_namespace", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "builtin::go::append"
		}},
		{name: "config_contract", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "config::app"
		}},
		{name: "http_contract", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "http::GET:/v1"
		}},
		{name: "repo_prefixed_image_synthetic", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "repo/image::stage::Dockerfile::build"
		}},
		{name: "repo_prefixed_helm_synthetic", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["id"] = "repo/helm::template::foo"
		}},
		{name: "missing_old_source", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			delete(a, "old_source")
		}},
		{name: "missing_new_source", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			delete(a, "new_source")
		}},
		{name: "require_fresh", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, freshness *requestFreshness, _ *capabilityRequest) {
			freshness.requireFresh = true
		}},
		{name: "wait_deadline", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, freshness *requestFreshness, _ *capabilityRequest) {
			freshness.hasDeadline = true
		}},
		{name: "require_complete", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.requireComplete = true
		}},
		{name: "required_syntax_graph", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.required = []graphview.CapabilityID{graphview.CapSyntaxGraph}
		}},
		{name: "optional_syntax_graph", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.optional = []graphview.CapabilityID{graphview.CapSyntaxGraph}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "edit_symbol"
			a := baseArgs()
			req.Params.Arguments = a
			fresh := requestFreshness{}
			caps := capabilityRequest{}
			tc.fn(&req, a, &fresh, &caps)
			_, eligible := f.srv.byteEditRequest(&req, fresh, caps)
			require.Equal(t, tc.want, eligible)
		})
	}
}

func TestSymbolEditSiblingFileSucceedsWhilePriorEditRoutePending(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	gate.Open()
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
		l.SetBuildGate(gate)
	})

	// Add sibling file B on the worktree and publish it into the active route.
	otherPath := filepath.Join(f.worktree, "other.go")
	require.NoError(t, os.WriteFile(otherPath, []byte("package repo\n\nfunc Sibling() int { return 1 }\n"), 0o644))
	// Also write a conflicting primary-only file/version to prove primary is untouched.
	primaryOther := filepath.Join(f.primary, "other.go")
	require.NoError(t, os.WriteFile(primaryOther, []byte("package repo\n\nfunc Sibling() int { return 999 }\n"), 0o644))
	refreshCheckoutAndWait(t, f)

	// Confirm the bound session workspace differs from RepoPrefix ("checkout-mutations" != "repo").
	wsCtx := WithSessionCWD(WithSessionID(t.Context(), "ws-bound-sibling"), f.worktree)
	ws, _, bound := f.srv.sessionScope(wsCtx)
	require.True(t, bound)
	require.Equal(t, "checkout-mutations", ws)

	// Hold the interactive build lane so file A's edit leaves RoutePending + WithdrawnWorkingTree.
	releaseGate, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
	require.NoError(t, err)
	releaseGate = sync.OnceFunc(releaseGate)
	t.Cleanup(releaseGate)

	prior := f.edit(t, f.worktree, map[string]any{
		"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func PendingSiblingTest() {}", "format": "json",
	})
	require.False(t, prior.IsError, viewResultText(t, prior))

	route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.RoutePending, route.State)
	require.Zero(t, route.DirtyGenerationID)
	_, hasWithdrawn := f.srv.lifecycle.WithdrawnWorkingTree(f.checkoutID)
	require.True(t, hasWithdrawn)

	ordinaryAdmissions := 0
	prevAdmission := mutationBeforeAdmission
	mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
	t.Cleanup(func() { mutationBeforeAdmission = prevAdmission })

	// Edit untouched sibling file B via edit_symbol while route is pending.
	res := f.editSymbol(t, f.worktree, "ws-bound-sibling", map[string]any{
		"id":         "repo/other.go::Sibling",
		"old_source": "return 1",
		"new_source": "return 2",
		"format":     "json",
	})
	require.False(t, res.IsError, viewResultText(t, res))
	require.Zero(t, ordinaryAdmissions, "physical edit_symbol must not enter routed-view admission")

	payload := decodeFileOpsResult(t, res)
	require.Equal(t, "applied", payload["status"])
	fv, ok := payload["file_view"].(map[string]any)
	require.True(t, ok, "expected file_view in payload: %+v", payload)
	require.Equal(t, "baseline_graph_pending", fv["delta_reason"],
		"first edit on sourceScope==file view must not fall back to primary s.graph in fileViewBaseline")

	gotWT, err := os.ReadFile(otherPath)
	require.NoError(t, err)
	require.Contains(t, string(gotWT), "return 2")
	gotPrimary, err := os.ReadFile(primaryOther)
	require.NoError(t, err)
	require.Contains(t, string(gotPrimary), "return 999")

	// Also verify workspace-bound symbol_edit_pending receipt emission when WorkspaceID != RepoPrefix.
	addDup := f.edit(t, f.worktree, map[string]any{
		"path":       "repo/edit.go",
		"old_string": "func PendingSiblingTest() {}",
		"new_string": "func init() {}\nfunc init() {}",
		"format":     "json",
	})
	require.False(t, addDup.IsError, viewResultText(t, addDup))
	pendingRes := f.editSymbol(t, f.worktree, "ws-bound-sibling", map[string]any{
		"id":         "repo/edit.go::init",
		"old_source": "func init() {}",
		"new_source": "func init() { _ = 1 }",
		"format":     "json",
	})
	require.True(t, pendingRes.IsError)
	se := decodeStructuredError(t, pendingRes)
	require.Equal(t, ErrCodeSymbolEditPending, se.ErrorCode)
	require.True(t, se.Retriable)
	require.NotEmpty(t, se.Data["reindex_receipt"], "workspace-bound session (WorkspaceID != RepoPrefix) must receive reindex_receipt")

	releaseGate()
	f.awaitMutation(t, f.worktree, res)
}

func TestSymbolEditBackToBackUsesLivePendingProjection(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	gate.Open()
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
		l.SetBuildGate(gate)
	})

	// Prepare fixtures in worktree:
	// 1) CODEOWNERS + SPDX-annotated Go file (shared coverage artifacts).
	// 2) Singleton TypeScript KindImport file.
	// 3) Multi-init() Go file for post-publication Stage 1 priority over retained pending projection.
	require.NoError(t, os.MkdirAll(filepath.Join(f.worktree, ".github"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, ".github", "CODEOWNERS"), []byte("*.go @team-core\n"), 0o644))
	spdxPath := filepath.Join(f.worktree, "owned.go")
	require.NoError(t, os.WriteFile(spdxPath, []byte("// SPDX-License-Identifier: MIT\npackage repo\n\nfunc Owned() int { return 1 }\n"), 0o644))
	tsImportPath := filepath.Join(f.worktree, "imports.ts")
	require.NoError(t, os.WriteFile(tsImportPath, []byte("import { alpha } from './mod';\nexport const x = alpha;\n"), 0o644))
	multiInitPath := filepath.Join(f.worktree, "multi_init.go")
	require.NoError(t, os.WriteFile(multiInitPath, []byte("package repo\n\nfunc init() { _ = 1 }\n\nfunc init() { _ = 2 }\n"), 0o644))
	refreshCheckoutAndWait(t, f)

	releaseGate, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
	require.NoError(t, err)
	releaseGate = sync.OnceFunc(releaseGate)
	t.Cleanup(releaseGate)

	// 1. edit_symbol #1 renames New -> FirstStep while publication is held.
	edit1 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func FirstStep() {}", "format": "json",
	})
	require.False(t, edit1.IsError, viewResultText(t, edit1))

	// Simulate watcher self-notification marking the projection suspect.
	editAbs := filepath.Join(f.worktree, "edit.go")
	pendingFileProjections.markSuspect(editAbs)

	// Dry-run preview on repo/edit.go::FirstStep must serve directly from Stage 2 without re-parsing.
	parsesBefore := parser.ParseCount()
	preview := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/edit.go::FirstStep", "old_source": "func FirstStep() {}", "new_source": "func PreviewStep() {}", "dry_run": true, "format": "json",
	})
	require.False(t, preview.IsError, viewResultText(t, preview))
	require.EqualValues(t, 0, parser.ParseCount()-parsesBefore, "Stage 2 matching pending projection must not invoke Stage 3 parser extraction")

	// 2. edit_symbol #2 targets the newly created symbol FirstStep -> SecondStep.
	edit2 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/edit.go::FirstStep", "old_source": "func FirstStep() {}", "new_source": "func SecondStep() {}", "format": "json",
	})
	require.False(t, edit2.IsError, viewResultText(t, edit2))
	gotEdit, err := os.ReadFile(editAbs)
	require.NoError(t, err)
	require.Contains(t, string(gotEdit), "func SecondStep() {}")

	// 3. Edit unique function twice in file carrying shared CODEOWNERS + SPDX coverage nodes.
	spdx1 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/owned.go::Owned", "old_source": "return 1", "new_source": "return 2", "format": "json",
	})
	require.False(t, spdx1.IsError, viewResultText(t, spdx1))
	spdx2 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/owned.go::Owned", "old_source": "return 2", "new_source": "return 3", "format": "json",
	})
	require.False(t, spdx2.IsError, viewResultText(t, spdx2))
	gotSPDX, err := os.ReadFile(spdxPath)
	require.NoError(t, err)
	require.Contains(t, string(gotSPDX), "return 3")

	// 4. Unique pending TS KindImport editable both hash-matching and after external formatter drift.
	imp1 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/imports.ts::import::./mod", "old_source": "alpha", "new_source": "beta", "format": "json",
	})
	require.False(t, imp1.IsError, viewResultText(t, imp1))
	imp2 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/imports.ts::import::./mod", "old_source": "beta", "new_source": "gamma", "format": "json",
	})
	require.False(t, imp2.IsError, viewResultText(t, imp2))
	// External formatter adds a blank line and edits export below -> entry rawHash drifts while entryDeclLines == 1 keeps priorMulti == false.
	require.NoError(t, os.WriteFile(tsImportPath, []byte("\nimport { gamma } from './mod';\nexport const x = gamma;\n"), 0o644))
	imp3 := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/imports.ts::import::./mod", "old_source": "gamma", "new_source": "delta", "format": "json",
	})
	require.False(t, imp3.IsError, viewResultText(t, imp3))
	gotTS, err := os.ReadFile(tsImportPath)
	require.NoError(t, err)
	require.Contains(t, string(gotTS), "import { delta } from './mod';")

	// 5. Never-declared symbol fails non-retriably with "symbol not found".
	missing := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/edit.go::NeverDeclared", "old_source": "x", "new_source": "y", "format": "json",
	})
	require.True(t, missing.IsError)
	require.Contains(t, viewResultText(t, missing), "symbol not found")
	require.NotContains(t, viewResultText(t, missing), ErrCodeSymbolEditPending)

	// 6. Release publication on multi-init file while retaining its pendingFileProjections entry:
	// follow-up edit_symbol on init succeeds via Stage 1 (FileMetaRow priority over retained projection).
	initWrite := f.edit(t, f.worktree, map[string]any{
		"path": "repo/multi_init.go", "old_string": "_ = 1", "new_string": "_ = 10", "format": "json",
	})
	require.False(t, initWrite.IsError, viewResultText(t, initWrite))
	savedEntry := liveEntry(pendingFileProjections, multiInitPath)
	require.NotNil(t, savedEntry)
	releaseGate()
	f.awaitMutation(t, f.worktree, initWrite)
	// Ensure the retained projection entry is still present in pendingFileProjections.
	if liveEntry(pendingFileProjections, multiInitPath) == nil {
		require.NoError(t, pendingFileProjections.publish(savedEntry))
	}
	initRes := f.editSymbol(t, f.worktree, "b2b-session", map[string]any{
		"id": "repo/multi_init.go::init", "old_source": "_ = 10", "new_source": "_ = 11", "format": "json",
	})
	require.False(t, initRes.IsError, viewResultText(t, initRes))
	gotMulti, err := os.ReadFile(multiInitPath)
	require.NoError(t, err)
	require.Contains(t, string(gotMulti), "_ = 11")
	f.awaitMutation(t, f.worktree, initRes)
}

func TestSymbolEditSucceedsAcrossHeadBaseColdAndDryRun(t *testing.T) {
	t.Run("head_commit_base_advance_and_sibling_save", func(t *testing.T) {
		f, publisher, prefix := newBasePublishingMutationFixture(t)
		// Advance committed primary base ahead of the checkout route.
		out := publisher.PublishRepo(t.Context(), prefix)
		require.NoError(t, out.Err)
		require.Empty(t, out.Skipped)
		// Create unrelated HEAD commit and save an unrelated sibling file in worktree.
		require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "unrelated_head.go"), []byte("package repo\nfunc UnrelatedHead() {}\n"), 0o644))
		checkoutMutationGit(t, f.worktree, "add", "unrelated_head.go")
		checkoutMutationGit(t, f.worktree, "commit", "-m", "unrelated head move")
		require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "sibling_dirty.go"), []byte("package repo\nfunc SiblingDirty() {}\n"), 0o644))

		ordinaryAdmissions := 0
		prev := mutationBeforeAdmission
		mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
		t.Cleanup(func() { mutationBeforeAdmission = prev })

		res := f.editSymbol(t, f.worktree, "head-base-sibling", map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func AcrossAllMotion() {}", "format": "json",
		})
		require.False(t, res.IsError, viewResultText(t, res))
		require.Zero(t, ordinaryAdmissions)
		got, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		require.Contains(t, string(got), "func AcrossAllMotion() {}")
		f.awaitMutation(t, f.worktree, res)
	})

	t.Run("cold_unrouted_checkout_stage3", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		// Put route into cold RoutePending (CommitGenerationID == 0, DirtyGenerationID == 0, no WithdrawnWorkingTree).
		route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		route.State = store_sqlite.RoutePending
		route.CommitGenerationID = 0
		route.DirtyGenerationID = 0
		route.RouteEpoch++
		require.NoError(t, f.store.Catalog().UpsertCheckoutRoute(t.Context(), route))

		res := f.editSymbol(t, f.worktree, "cold-stage3", map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func ColdStage3() {}", "format": "json",
		})
		require.False(t, res.IsError, viewResultText(t, res))
		got, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		require.Contains(t, string(got), "func ColdStage3() {}")
		f.awaitMutation(t, f.worktree, res)
	})

	t.Run("path_shapes_and_symlink_root_alias_readback", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		// 1) Repo-relative ID.
		r1 := f.editSymbol(t, f.worktree, "path-shapes", map[string]any{
			"id": "edit.go::New", "old_source": "func New() {}", "new_source": "func RelStep() {}", "format": "json",
		})
		require.False(t, r1.IsError, viewResultText(t, r1))
		// 2) Platform-separator repo-prefixed ID (repo\edit.go::RelStep on Windows, repo/edit.go::RelStep on POSIX).
		r2 := f.editSymbol(t, f.worktree, "path-shapes", map[string]any{
			"id": filepath.Join("repo", "edit.go") + "::RelStep", "old_source": "func RelStep() {}", "new_source": "func SepStep() {}", "format": "json",
		})
		require.False(t, r2.IsError, viewResultText(t, r2))
		// 3) Symlinked worktree root-alias absolute path with exact publication receipt & #1670 read-back.
		aliasRoot := filepath.Join(filepath.Dir(f.worktree), "alias-wt")
		require.NoError(t, os.Symlink(f.worktree, aliasRoot))
		r3 := f.editSymbol(t, f.worktree, "path-shapes", map[string]any{
			"id": filepath.Join(aliasRoot, "edit.go") + "::SepStep", "old_source": "func SepStep() {}", "new_source": "func AliasStep() {}", "format": "json",
		})
		require.False(t, r3.IsError, viewResultText(t, r3))
		payload := decodeFileOpsResult(t, r3)
		require.Equal(t, "repo/edit.go::SepStep", payload["symbol"])
		require.NotEmpty(t, payload["reindex_receipt"], "symlinked root-alias edit must yield a usable publication receipt")
		f.awaitMutation(t, f.worktree, r3)

		// Exact #1670 read-back via get_symbol_source require_exact:true.
		readCtx := WithSessionCWD(WithSessionID(t.Context(), "alias-readback"), f.worktree)
		symReq := mcplib.CallToolRequest{}
		symReq.Params.Name = "get_symbol_source"
		symReq.Params.Arguments = map[string]any{
			"id": "repo/edit.go::AliasStep", "context_lines": 0, "require_exact": true, "format": "json",
		}
		symRes, err := f.srv.wrapToolHandler(f.srv.handleGetSymbolSource)(readCtx, symReq)
		require.NoError(t, err)
		require.False(t, symRes.IsError, viewResultText(t, symRes))
		fresh := resultFreshness(t, symRes)
		require.Equal(t, true, fresh["exact"])
		require.Equal(t, "worktree:"+f.checkoutID, fresh["actual_view"])
		symPayload := decodeFileOpsResult(t, symRes)
		require.Contains(t, symPayload["source"], "func AliasStep() {}")
	})

	t.Run("stage1_vue_todo_markdown_and_drifted_phase2", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		vuePath := filepath.Join(f.worktree, "Counter.vue")
		vueSrc := `<!-- component -->
<script setup lang="ts">
const count = 0
function increment() {
  return count + 1
}
</script>
<template>
  <button @click="increment">Go</button>
</template>
`
		todoPath := filepath.Join(f.worktree, "todo.go")
		todoSrc := "package repo\n\n// TODO: fix counter\nfunc TodoHost() {}\n"
		mdPath := filepath.Join(f.worktree, "readme.md")
		mdSrc := "## Usage\n\nFirst usage body.\n\n## Usage\n\nSecond usage body.\n\n## Phase 2\n\nPhase two body.\n"
		require.NoError(t, os.WriteFile(vuePath, []byte(vueSrc), 0o644))
		require.NoError(t, os.WriteFile(todoPath, []byte(todoSrc), 0o644))
		require.NoError(t, os.WriteFile(mdPath, []byte(mdSrc), 0o644))
		refreshCheckoutAndWait(t, f)

		// Stage 1 unchanged Vue #script:2::increment.
		vueRes := f.editSymbol(t, f.worktree, "stage1-targets", map[string]any{
			"id": "repo/Counter.vue#script:2::increment", "old_source": "return count + 1", "new_source": "return count + 2", "format": "json",
		})
		require.False(t, vueRes.IsError, viewResultText(t, vueRes))
		f.awaitMutation(t, f.worktree, vueRes)

		// Stage 1 unchanged Vue host component Counter without prefix collision with #script:2.
		vueHostRes := f.editSymbol(t, f.worktree, "stage1-targets", map[string]any{
			"id": "repo/Counter.vue::Counter", "old_source": ">Go<", "new_source": ">Run<", "format": "json",
		})
		require.False(t, vueHostRes.IsError, viewResultText(t, vueHostRes))
		f.awaitMutation(t, f.worktree, vueHostRes)

		// Stage 1 unchanged indexed KindTodo via file-owned EdgeAnnotated.
		todoRes := f.editSymbol(t, f.worktree, "stage1-targets", map[string]any{
			"id": "repo/todo.go::todo:3", "old_source": "fix counter", "new_source": "fixed counter", "format": "json",
		})
		require.False(t, todoRes.IsError, viewResultText(t, todoRes))
		f.awaitMutation(t, f.worktree, todoRes)

		// Stage 1 unchanged Markdown duplicate ## Usage (doc:readme-md-usage1).
		mdDupRes := f.editSymbol(t, f.worktree, "stage1-targets", map[string]any{
			"id": "repo/readme.md::doc:readme-md-usage1", "old_source": "Second usage body.", "new_source": "Second usage updated.", "format": "json",
		})
		require.False(t, mdDupRes.IsError, viewResultText(t, mdDupRes))
		f.awaitMutation(t, f.worktree, mdDupRes)

		// External drift above ## Phase 2: unique heading ending in digit stays editable via Stage 3!
		curMD, err := os.ReadFile(mdPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(mdPath, append([]byte("\n<!-- drifted -->\n"), curMD...), 0o644))
		mdPhase2 := f.editSymbol(t, f.worktree, "stage1-targets", map[string]any{
			"id": "repo/readme.md::doc:readme-md-phase-2", "old_source": "Phase two body.", "new_source": "Phase two updated.", "format": "json",
		})
		require.False(t, mdPhase2.IsError, viewResultText(t, mdPhase2))
		gotMD, err := os.ReadFile(mdPath)
		require.NoError(t, err)
		require.Contains(t, string(gotMD), "Phase two updated.")
		f.awaitMutation(t, f.worktree, mdPhase2)
	})

	t.Run("dry_run_nonblocking_across_blocked_parser", func(t *testing.T) {
		f, blocked := newBlockedLifecycleFixture(t)
		prior := f.edit(t, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json",
		})
		require.False(t, prior.IsError, viewResultText(t, prior))
		select {
		case <-blocked.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("prior publication never entered parser")
		}
		defer blocked.unblock()

		before, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		dryRes := f.editSymbol(t, f.worktree, "dry-run-blocked", map[string]any{
			"id": "repo/edit.go::LifecycleBlocked", "old_source": "LifecycleBlocked", "new_source": "DryRunPreview", "dry_run": true, "format": "json",
		})
		require.False(t, dryRes.IsError, viewResultText(t, dryRes))
		payload := decodeFileOpsResult(t, dryRes)
		require.Equal(t, "would_apply", payload["status"])
		require.Equal(t, true, payload["dry_run"])
		require.Contains(t, payload["diff"], "DryRunPreview")
		after, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		require.Equal(t, before, after)

		blocked.unblock()
		f.awaitMutation(t, f.worktree, prior)
	})
}

func TestSymbolEditFailsClosedOnPositionalDriftAndAmbiguity(t *testing.T) {
	t.Run("a_positional_drift_matrix", func(t *testing.T) {
		gate := indexer.NewViewBuildGate()
		gate.Open()
		f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
			l.SetBuildGate(gate)
		})

		type driftCase struct {
			name      string
			file      string
			initial   string
			drifted   string
			symbolID  string
			oldSource string
			pending   bool
		}
		cases := []driftCase{
			{
				name:      "go_init_L_suffix",
				file:      "pos_init.go",
				initial:   "package repo\nfunc init() { _ = 1 }\nfunc init() { _ = 2 }\n",
				drifted:   "package repo\n\nfunc init() { _ = 1 }\nfunc init() { _ = 2 }\n",
				symbolID:  "repo/pos_init.go::init_L3",
				oldSource: "_ = 2",
			},
			{
				name:      "go_closure_ordinal",
				file:      "pos_closure.go",
				initial:   "package repo\nfunc Run() {\n\t_ = func() int { return 1 }\n\t_ = func() int { return 2 }\n}\n",
				drifted:   "package repo\n\nfunc Run() {\n\t_ = func() int { return 1 }\n\t_ = func() int { return 2 }\n}\n",
				symbolID:  "repo/pos_closure.go::Run#closure@+3#1",
				oldSource: "return 2",
			},
			{
				name:      "projected_todo_pending",
				file:      "pos_todo.go",
				initial:   "package repo\n// TODO: first\nfunc Keep() {}\n",
				drifted:   "package repo\n// TODO: second\nfunc Keep() {}\n",
				symbolID:  "repo/pos_todo.go::todo:2",
				oldSource: "second",
				pending:   true,
			},
			{
				name:      "rust_embedded_owner_L_suffix",
				file:      "pos_rust_mod.rs",
				initial:   "mod a {\n    pub struct Config { pub a: u8 }\n}\nmod b {\n    pub struct Config { pub b: u8 }\n}\n",
				drifted:   "\nmod a {\n    pub struct Config { pub a: u8 }\n}\nmod b {\n    pub struct Config { pub b: u8 }\n}\n",
				symbolID:  "repo/pos_rust_mod.rs::Config_L5.b",
				oldSource: "pub b: u8",
			},
			{
				name:      "rust_multiline_tuple_field",
				file:      "pos_tuple.rs",
				initial:   "struct Wrapper(\n    u32,\n    u8,\n);\n",
				drifted:   "\nstruct Wrapper(\n    u32,\n    u8,\n);\n",
				symbolID:  "repo/pos_tuple.rs::Wrapper.0",
				oldSource: "u32",
			},
			{
				name:      "php_anonymous_class",
				file:      "pos_anon.php",
				initial:   "<?php\n$a = new class {\n    public function run() { return 1; }\n};\n",
				drifted:   "<?php\n\n$a = new class {\n    public function run() { return 1; }\n};\n",
				symbolID:  "repo/pos_anon.php::class@anonymous:2.run",
				oldSource: "return 1;",
			},
			{
				name:      "markdown_codeblock_swap",
				file:      "pos_code.md",
				initial:   "# Doc\n\n```go\nfunc A() {}\n```\n\n```go\nfunc B() {}\n```\n",
				drifted:   "# Doc\n\n```go\nfunc B() {}\n```\n\n```go\nfunc A() {}\n```\n",
				symbolID:  "repo/pos_code.md::codeblock:go:2",
				oldSource: "func B() {}",
			},
			{
				name:      "markdown_dup_heading_2_to_1",
				file:      "pos_md_dup.md",
				initial:   "## Usage\n\nOne.\n\n## Usage\n\nTwo.\n",
				drifted:   "## Usage\n\nTwo.\n",
				symbolID:  "repo/pos_md_dup.md::doc:pos-md-dup-md-usage",
				oldSource: "Two.",
			},
			{
				name:      "markdown_dup_heading_suffixed_2_to_1",
				file:      "pos_md_dup2.md",
				initial:   "## Usage\n\nOne.\n\n## Usage\n\nTwo.\n",
				drifted:   "## Usage\n\nTwo.\n",
				symbolID:  "repo/pos_md_dup2.md::doc:pos-md-dup2-md-usage1",
				oldSource: "Two.",
			},
			{
				name:      "quarto_dup_heading_reorder",
				file:      "pos_doc.qmd",
				initial:   "## Usage\n\nAlpha.\n\n## Usage\n\nBeta.\n",
				drifted:   "## Usage\n\nBeta.\n\n## Usage\n\nAlpha.\n",
				symbolID:  "repo/pos_doc.qmd::doc:pos-doc-qmd-usage1",
				oldSource: "Alpha.",
			},
			{
				name:      "dockerfile_run_line",
				file:      "Dockerfile",
				initial:   "FROM alpine\nRUN echo one\n",
				drifted:   "FROM alpine\n# shifted\nRUN echo one\n",
				symbolID:  "repo/Dockerfile::run-line-2",
				oldSource: "echo one",
			},
		}

		for _, tc := range cases {
			require.NoError(t, os.WriteFile(filepath.Join(f.worktree, tc.file), []byte(tc.initial), 0o644))
		}
		refreshCheckoutAndWait(t, f)

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				target := filepath.Join(f.worktree, tc.file)
				var release func()
				if tc.pending {
					var err error
					release, err = gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
					require.NoError(t, err)
					release = sync.OnceFunc(release)
					defer release()
					w := f.edit(t, f.worktree, map[string]any{
						"path": "repo/" + tc.file, "old_string": "first", "new_string": "second", "format": "json",
					})
					require.False(t, w.IsError, viewResultText(t, w))
				} else {
					require.NoError(t, os.WriteFile(target, []byte(tc.drifted), 0o644))
				}
				beforeBytes, err := os.ReadFile(target)
				require.NoError(t, err)
				res := f.editSymbol(t, f.worktree, "pos-"+tc.name, map[string]any{
					"id": tc.symbolID, "old_source": tc.oldSource, "new_source": tc.oldSource + " // mutated", "format": "json",
				})
				require.True(t, res.IsError, "expected fail-closed refusal for %s", tc.name)
				text := viewResultText(t, res)
				if tc.pending {
					require.Contains(t, text, ErrCodeSymbolEditPending)
				} else {
					require.Contains(t, text, errSymbolAmbiguous.Error())
				}
				requireNoNativeFallbackAndUnchanged(t, f, target, beforeBytes)
			})
		}
	})

	t.Run("b_duplicate_id_collapse_and_2_to_1_deletion", func(t *testing.T) {
		gate := indexer.NewViewBuildGate()
		gate.Open()
		f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
			l.SetBuildGate(gate)
		})

		rustPath := filepath.Join(f.worktree, "mixed.rs")
		rustDual := "pub struct Config {\n    pub port: u16,\n}\nimpl Config {\n    pub fn port(&self) -> u16 { self.port }\n}\n"
		rustSingle := "pub struct Config {\n    pub port: u16,\n}\n"

		goConstPath := filepath.Join(f.worktree, "dup_const.go")
		goConstDual := "package repo\nfunc A() int {\n\tconst src = 1\n\treturn src\n}\nfunc B() int {\n\tconst src = 2\n\treturn src\n}\n"
		goConstSingle := "package repo\nfunc A() int {\n\tconst src = 1\n\treturn src\n}\n"

		tsMergedPath := filepath.Join(f.worktree, "merged.ts")
		tsMergedDual := "const envPort = process.env.PORT;\ninterface Options { a: number; }\ninterface Options { b: string; }\nexport { envPort };\n"
		tsMergedSingle := "const envPort = process.env.PORT;\ninterface Options { a: number; }\nexport { envPort };\n"

		tsDupImpPath := filepath.Join(f.worktree, "dup_imp.ts")
		tsDupImpInit := "import { a } from './dep';\nexport function keep() { return a; }\n"

		razorPath := filepath.Join(f.worktree, "Dual.razor")
		razorDual := "@code {\n    private int Count = 0;\n}\n@code {\n    private int Count = 1;\n}\n"
		razorSingle := "@code {\n    private int Count = 0;\n}\n"

		dockerPath := filepath.Join(f.worktree, "Dockerfile")
		dockerDual := "FROM alpine AS one\nARG VERSION=1\nFROM alpine AS two\nARG VERSION=1\n"

		require.NoError(t, os.WriteFile(rustPath, []byte(rustDual), 0o644))
		require.NoError(t, os.WriteFile(goConstPath, []byte(goConstDual), 0o644))
		require.NoError(t, os.WriteFile(tsMergedPath, []byte(tsMergedDual), 0o644))
		require.NoError(t, os.WriteFile(tsDupImpPath, []byte(tsDupImpInit), 0o644))
		require.NoError(t, os.WriteFile(razorPath, []byte(razorDual), 0o644))
		require.NoError(t, os.WriteFile(dockerPath, []byte(dockerDual), 0o644))
		refreshCheckoutAndWait(t, f)

		// 1. Rust mixed field/method Config.port: Stage 1 unchanged ambiguity + drifted 2 -> 1 method deletion refusal.
		r1 := f.editSymbol(t, f.worktree, "dup-rust", map[string]any{
			"id": "repo/mixed.rs::Config.port", "old_source": "self.port", "new_source": "8080", "format": "json",
		})
		require.True(t, r1.IsError)
		require.Contains(t, viewResultText(t, r1), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, rustPath, []byte(rustDual))

		require.NoError(t, os.WriteFile(rustPath, []byte(rustSingle), 0o644))
		r2 := f.editSymbol(t, f.worktree, "dup-rust", map[string]any{
			"id": "repo/mixed.rs::Config.port", "old_source": "u16", "new_source": "u32", "format": "json",
		})
		require.True(t, r2.IsError)
		require.Contains(t, viewResultText(t, r2), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, rustPath, []byte(rustSingle))

		// 2. Go duplicate local const src: drifted 2 -> 1 deletion refusal.
		require.NoError(t, os.WriteFile(goConstPath, []byte(goConstSingle), 0o644))
		gRes := f.editSymbol(t, f.worktree, "dup-go", map[string]any{
			"id": "repo/dup_const.go::src", "old_source": "const src = 1", "new_source": "const src = 9", "format": "json",
		})
		require.True(t, gRes.IsError)
		require.Contains(t, viewResultText(t, gRes), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, goConstPath, []byte(goConstSingle))

		// 3. TS merged interface Options alongside process.env.PORT: published Stage 1, pending projection, AND 2 -> 1 deletion.
		ts1 := f.editSymbol(t, f.worktree, "dup-ts", map[string]any{
			"id": "repo/merged.ts::Options", "old_source": "b: string;", "new_source": "b: number;", "format": "json",
		})
		require.True(t, ts1.IsError)
		require.Contains(t, viewResultText(t, ts1), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, tsMergedPath, []byte(tsMergedDual))

		// 4. Real two-@code-block .razor file: Stage 1 -> Stage 3 unchanged ambiguity AND drifted 2 -> 1 deletion.
		rz1 := f.editSymbol(t, f.worktree, "dup-razor", map[string]any{
			"id": "repo/Dual.razor#code::__RazorCode.Count", "old_source": "Count = 0;", "new_source": "Count = 9;", "format": "json",
		})
		require.True(t, rz1.IsError)
		require.Contains(t, viewResultText(t, rz1), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, razorPath, []byte(razorDual))

		require.NoError(t, os.WriteFile(razorPath, []byte(razorSingle), 0o644))
		rz2 := f.editSymbol(t, f.worktree, "dup-razor", map[string]any{
			"id": "repo/Dual.razor#code::__RazorCode.Count", "old_source": "Count = 0;", "new_source": "Count = 9;", "format": "json",
		})
		require.True(t, rz2.IsError)
		require.Contains(t, viewResultText(t, rz2), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, razorPath, []byte(razorSingle))

		// 5. Multi-stage Dockerfile with repeated ARG VERSION.
		dkRes := f.editSymbol(t, f.worktree, "dup-docker", map[string]any{
			"id": "repo/Dockerfile::ARG.VERSION", "old_source": "VERSION=1", "new_source": "VERSION=2", "format": "json",
		})
		require.True(t, dkRes.IsError)
		require.Contains(t, viewResultText(t, dkRes), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, dockerPath, []byte(dockerDual))

		// 6. Pending projection tests: TS merged interface + TS duplicate KindImport (unchanged, drifted 2 -> 1, while keep() stays editable).
		releaseGate, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
		require.NoError(t, err)
		releaseGate = sync.OnceFunc(releaseGate)
		defer releaseGate()

		// Pending write of TS merged interface Options.
		tsPendingWrite := f.edit(t, f.worktree, map[string]any{
			"path": "repo/merged.ts", "old_string": "b: string;", "new_string": "b: boolean;", "format": "json",
		})
		require.False(t, tsPendingWrite.IsError, viewResultText(t, tsPendingWrite))
		ts2 := f.editSymbol(t, f.worktree, "dup-ts-pending", map[string]any{
			"id": "repo/merged.ts::Options", "old_source": "b: boolean;", "new_source": "b: number;", "format": "json",
		})
		require.True(t, ts2.IsError)
		require.Contains(t, viewResultText(t, ts2), ErrCodeSymbolEditPending)
		// External 2 -> 1 deletion of merged interface Options after pending projection.
		require.NoError(t, os.WriteFile(tsMergedPath, []byte(tsMergedSingle), 0o644))
		ts3 := f.editSymbol(t, f.worktree, "dup-ts-pending", map[string]any{
			"id": "repo/merged.ts::Options", "old_source": "a: number;", "new_source": "a: string;", "format": "json",
		})
		require.True(t, ts3.IsError)
		require.Contains(t, viewResultText(t, ts3), ErrCodeSymbolEditPending)
		requireNoNativeFallbackAndUnchanged(t, f, tsMergedPath, []byte(tsMergedSingle))

		// Pending write introducing duplicate TS KindImport.
		dupImpWrite := f.edit(t, f.worktree, map[string]any{
			"path":       "repo/dup_imp.ts",
			"old_string": "import { a } from './dep';",
			"new_string": "import { a } from './dep';\nimport { b } from './dep';",
			"format":     "json",
		})
		require.False(t, dupImpWrite.IsError, viewResultText(t, dupImpWrite))
		impDupRes := f.editSymbol(t, f.worktree, "dup-imp-pending", map[string]any{
			"id": "repo/dup_imp.ts::import::./dep", "old_source": "b", "new_source": "c", "format": "json",
		})
		require.True(t, impDupRes.IsError)
		require.Contains(t, viewResultText(t, impDupRes), ErrCodeSymbolEditPending)

		// Ordinary function keep() on the SAME file stays editable!
		keepRes := f.editSymbol(t, f.worktree, "dup-imp-pending", map[string]any{
			"id": "repo/dup_imp.ts::keep", "old_source": "return a;", "new_source": "return a + 1;", "format": "json",
		})
		require.False(t, keepRes.IsError, viewResultText(t, keepRes))

		// External organize-imports collapses 2 imports -> 1: priorMulti from pending projection MUST still refuse!
		collapsedImp := "import { a } from './dep';\nexport function keep() { return a + 1; }\n"
		require.NoError(t, os.WriteFile(tsDupImpPath, []byte(collapsedImp), 0o644))
		impDriftRes := f.editSymbol(t, f.worktree, "dup-imp-pending", map[string]any{
			"id": "repo/dup_imp.ts::import::./dep", "old_source": "a", "new_source": "z", "format": "json",
		})
		require.True(t, impDriftRes.IsError)
		require.Contains(t, viewResultText(t, impDriftRes), ErrCodeSymbolEditPending)
		requireNoNativeFallbackAndUnchanged(t, f, tsDupImpPath, []byte(collapsedImp))
	})

	t.Run("c_non_physical_nodes_refused_real_declarations_editable", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)

		javaPath := filepath.Join(f.worktree, "User.java")
		javaSrc := "package demo;\nimport lombok.Data;\n@Data\npublic class User {\n    private String name;\n}\n"
		ktPath := filepath.Join(f.worktree, "Model.kt")
		ktSrc := "data class P(val a: Int)\ndata class R(val a: Int) {\n    fun copy(): R = this\n}\n"
		rtkPath := filepath.Join(f.worktree, "api.ts")
		rtkSrc := "import { createApi } from '@reduxjs/toolkit/query/react';\nexport const api = createApi({\n  endpoints: (builder) => ({\n    getUser: builder.query({ query: () => 'u' }),\n  }),\n});\n"
		rtkOverridePath := filepath.Join(f.worktree, "api_hand.ts")
		rtkOverrideSrc := "import { createApi } from '@reduxjs/toolkit/query/react';\nexport function useGetUserQuery() { return null; }\nexport const api = createApi({\n  endpoints: (builder) => ({\n    getUser: builder.query({ query: () => 'u' }),\n  }),\n});\n"
		nbPath := filepath.Join(f.worktree, "analysis.ipynb")
		nbSrc := `{"nbformat":4,"metadata":{"kernelspec":{"name":"python3","language":"python"}},"cells":[{"cell_type":"markdown","source":["# Title"]},{"cell_type":"code","source":["x = 1\n"]}]}`

		require.NoError(t, os.WriteFile(javaPath, []byte(javaSrc), 0o644))
		require.NoError(t, os.WriteFile(ktPath, []byte(ktSrc), 0o644))
		require.NoError(t, os.WriteFile(rtkPath, []byte(rtkSrc), 0o644))
		require.NoError(t, os.WriteFile(rtkOverridePath, []byte(rtkOverrideSrc), 0o644))
		require.NoError(t, os.WriteFile(nbPath, []byte(nbSrc), 0o644))
		refreshCheckoutAndWait(t, f)

		// Synthesized/virtual targets MUST be refused.
		for _, tc := range []struct {
			name, id, path, oldSrc string
			wantBytes              []byte
		}{
			{"lombok_getter", "repo/User.java::User.getName", javaPath, "User", []byte(javaSrc)},
			{"kotlin_synthetic_copy", "repo/Model.kt::P.copy", ktPath, "P", []byte(ktSrc)},
			{"rtk_generated_hook", "repo/api.ts::useGetUserQuery", rtkPath, "getUser", []byte(rtkSrc)},
			{"jupyter_cell_1", "repo/analysis.ipynb::cell_1", nbPath, "x = 1", []byte(nbSrc)},
		} {
			res := f.editSymbol(t, f.worktree, "nonphys-"+tc.name, map[string]any{
				"id": tc.id, "old_source": tc.oldSrc, "new_source": "MUTATED", "format": "json",
			})
			require.True(t, res.IsError, "non-physical node %s must be refused", tc.name)
			requireNoNativeFallbackAndUnchanged(t, f, tc.path, tc.wantBytes)
		}

		// Real annotated host class & handwritten overrides MUST stay editable!
		javaOK := f.editSymbol(t, f.worktree, "phys-ok", map[string]any{
			"id": "repo/User.java::User", "old_source": "private String name;", "new_source": "private String fullName;", "format": "json",
		})
		require.False(t, javaOK.IsError, viewResultText(t, javaOK))

		ktOverrideOK := f.editSymbol(t, f.worktree, "phys-ok", map[string]any{
			"id": "repo/Model.kt::R.copy", "old_source": "fun copy(): R = this", "new_source": "fun copy(): R = R(a)", "format": "json",
		})
		require.False(t, ktOverrideOK.IsError, viewResultText(t, ktOverrideOK))

		rtkOverrideOK := f.editSymbol(t, f.worktree, "phys-ok", map[string]any{
			"id": "repo/api_hand.ts::useGetUserQuery", "old_source": "return null;", "new_source": "return {};", "format": "json",
		})
		require.False(t, rtkOverrideOK.IsError, viewResultText(t, rtkOverrideOK))
		f.awaitMutation(t, f.worktree, rtkOverrideOK)
	})

	t.Run("d_pending_multi_declaration_and_swap", func(t *testing.T) {
		gate := indexer.NewViewBuildGate()
		gate.Open()
		f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
			l.SetBuildGate(gate)
		})
		swapPath := filepath.Join(f.worktree, "swap_init.go")
		swapInit := "package repo\nfunc init() { _ = 1 }\nfunc init() { _ = 2 }\n"
		require.NoError(t, os.WriteFile(swapPath, []byte(swapInit), 0o644))
		refreshCheckoutAndWait(t, f)

		releaseGate, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
		require.NoError(t, err)
		releaseGate = sync.OnceFunc(releaseGate)
		defer releaseGate()

		// 1) Chained pending writes adding two init()s while mat has none.
		w1 := f.edit(t, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func New() {}\nfunc init() { _ = 1 }", "format": "json",
		})
		require.False(t, w1.IsError, viewResultText(t, w1))
		w2 := f.edit(t, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": "func init() { _ = 1 }", "new_string": "func init() { _ = 1 }\nfunc init() { _ = 2 }", "format": "json",
		})
		require.False(t, w2.IsError, viewResultText(t, w2))
		editPath := filepath.Join(f.worktree, "edit.go")
		beforeTwo, err := os.ReadFile(editPath)
		require.NoError(t, err)
		resChain := f.editSymbol(t, f.worktree, "pending-multi", map[string]any{
			"id": "repo/edit.go::init", "old_source": "_ = 1", "new_source": "_ = 99", "format": "json",
		})
		require.True(t, resChain.IsError)
		seChain := decodeStructuredError(t, resChain)
		require.Equal(t, ErrCodeSymbolEditPending, seChain.ErrorCode)
		require.NotEmpty(t, seChain.Data["reindex_receipt"])
		requireNoNativeFallbackAndUnchanged(t, f, editPath, beforeTwo)

		// 2) Pending 2-init() write followed by external deletion down to 1 init() still fails closed!
		singleAfter := "package repo\n\nfunc New() {}\nfunc init() { _ = 1 }\n"
		require.NoError(t, os.WriteFile(editPath, []byte(singleAfter), 0o644))
		resDrop := f.editSymbol(t, f.worktree, "pending-multi", map[string]any{
			"id": "repo/edit.go::init", "old_source": "_ = 1", "new_source": "_ = 99", "format": "json",
		})
		require.True(t, resDrop.IsError)
		seDrop := decodeStructuredError(t, resDrop)
		require.Equal(t, ErrCodeSymbolEditPending, seDrop.ErrorCode)
		require.NotEmpty(t, seDrop.Data["reindex_receipt"])
		requireNoNativeFallbackAndUnchanged(t, f, editPath, []byte(singleAfter))

		// 3) Equal-span swap of two init()s.
		swapped := "package repo\nfunc init() { _ = 2 }\nfunc init() { _ = 1 }\n"
		require.NoError(t, os.WriteFile(swapPath, []byte(swapped), 0o644))
		resSwap := f.editSymbol(t, f.worktree, "pending-multi", map[string]any{
			"id": "repo/swap_init.go::init", "old_source": "_ = 2", "new_source": "_ = 99", "format": "json",
		})
		require.True(t, resSwap.IsError)
		require.Contains(t, viewResultText(t, resSwap), errSymbolAmbiguous.Error())
		requireNoNativeFallbackAndUnchanged(t, f, swapPath, []byte(swapped))
	})

	t.Run("e_vue_removed_script_masked_by_dirty_layer", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		vuePath := filepath.Join(f.worktree, "Masked.vue")
		vueBefore := "<!-- sfc -->\n<script setup lang=\"ts\">\nfunction oldFn() {\n  return 0\n}\n</script>\n"
		require.NoError(t, os.WriteFile(vuePath, []byte(vueBefore), 0o644))
		checkoutMutationGit(t, f.worktree, "add", "Masked.vue")
		checkoutMutationGit(t, f.worktree, "commit", "-m", "commit Masked.vue with oldFn")
		refreshCheckoutAndWait(t, f)

		// Precondition: oldFn resolves cleanly at #script:2 before the dirty layer renames it.
		pre := f.editSymbol(t, f.worktree, "vue-masked", map[string]any{
			"id": "repo/Masked.vue#script:2::oldFn", "old_source": "return 0", "new_source": "return 1", "dry_run": true, "format": "json",
		})
		require.False(t, pre.IsError, viewResultText(t, pre))

		// Dirty layer renames oldFn -> renamedFn while keeping "return 0" on the exact same line!
		vueAfter := "<!-- sfc -->\n<script setup lang=\"ts\">\nfunction renamedFn() {\n  return 0\n}\n</script>\n"
		require.NoError(t, os.WriteFile(vuePath, []byte(vueAfter), 0o644))
		refreshCheckoutAndWait(t, f)

		res := f.editSymbol(t, f.worktree, "vue-masked", map[string]any{
			"id": "repo/Masked.vue#script:2::oldFn", "old_source": "return 0", "new_source": "return 42", "format": "json",
		})
		require.True(t, res.IsError, "removed Vue #script symbol must be masked by dirty layer GetFileNodes")
		require.Contains(t, viewResultText(t, res), "symbol not found")
		requireNoNativeFallbackAndUnchanged(t, f, vuePath, []byte(vueAfter))
	})

	t.Run("f_removed_mismatch_utf16_symlink_escape_and_primary_only", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)

		// 1. Primary-only symbol (Old exists in primary edit.go, NOT in worktree edit.go): zero s.graph leakage!
		wtEditPath := filepath.Join(f.worktree, "edit.go")
		wtBefore, err := os.ReadFile(wtEditPath)
		require.NoError(t, err)
		primOnly := f.editSymbol(t, f.worktree, "neg-checks", map[string]any{
			"id": "repo/edit.go::Old", "old_source": "func Old() {}", "new_source": "func Leaked() {}", "format": "json",
		})
		require.True(t, primOnly.IsError)
		require.Contains(t, viewResultText(t, primOnly), "symbol not found")
		requireNoNativeFallbackAndUnchanged(t, f, wtEditPath, wtBefore)

		// 2. External edit deletes target symbol -> errSymbolRemoved.
		deletedSrc := "package repo\n\nfunc Other() {}\n"
		require.NoError(t, os.WriteFile(wtEditPath, []byte(deletedSrc), 0o644))
		removedRes := f.editSymbol(t, f.worktree, "neg-checks", map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func Nope() {}", "format": "json",
		})
		require.True(t, removedRes.IsError)
		require.Contains(t, viewResultText(t, removedRes), errSymbolRemoved.Error())
		requireNoNativeFallbackAndUnchanged(t, f, wtEditPath, []byte(deletedSrc))

		// 3. External edit modifies body -> old_source mismatch.
		bodyChanged := "package repo\n\nfunc New() { _ = 1 }\n"
		require.NoError(t, os.WriteFile(wtEditPath, []byte(bodyChanged), 0o644))
		mismatchRes := f.editSymbol(t, f.worktree, "neg-checks", map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func Nope() {}", "format": "json",
		})
		require.True(t, mismatchRes.IsError)
		require.Contains(t, viewResultText(t, mismatchRes), "old_source not found")
		requireNoNativeFallbackAndUnchanged(t, f, wtEditPath, []byte(bodyChanged))

		// 4. UTF-16 target refused.
		utf16Path := filepath.Join(f.worktree, "utf16_sym.go")
		utf16Bytes := utf16LEWithBOM(t, "package repo\nfunc Legacy() {}\n")
		require.NoError(t, os.WriteFile(utf16Path, utf16Bytes, 0o644))
		utf16Res := f.editSymbol(t, f.worktree, "neg-checks", map[string]any{
			"id": "repo/utf16_sym.go::Legacy", "old_source": "Legacy", "new_source": "Modern", "format": "json",
		})
		require.True(t, utf16Res.IsError)
		require.Contains(t, viewResultText(t, utf16Res), "UTF-16")
		requireNoNativeFallbackAndUnchanged(t, f, utf16Path, utf16Bytes)

		// 5. Symlink escape outside worktree root refused.
		escapeLink := filepath.Join(f.worktree, "escape_sym.go")
		require.NoError(t, os.Symlink(filepath.Join(f.primary, "edit.go"), escapeLink))
		escapeRes := f.editSymbol(t, f.worktree, "neg-checks", map[string]any{
			"id": "repo/escape_sym.go::Old", "old_source": "Old", "new_source": "Bad", "format": "json",
		})
		require.True(t, escapeRes.IsError)
		primBytes, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
		require.NoError(t, err)
		require.Contains(t, string(primBytes), "func Old() {}")
	})
}

func TestSymbolEditGitCheckoutSameTargetRefusesPreCommitAndPostPrepare(t *testing.T) {
	for _, stage := range []string{"pre_commit", "post_prepare"} {
		for _, withBaseSHA := range []bool{false, true} {
			shaLabel := "without_base_sha"
			if withBaseSHA {
				shaLabel = "with_base_sha"
			}
			t.Run(stage+"/"+shaLabel, func(t *testing.T) {
				f := newRealCheckoutMutationFixture(t)

				checkoutMutationGit(t, f.worktree, "checkout", "-b", "start-target")
				checkoutMutationGit(t, f.worktree, "add", "edit.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "commit initial edit.go")

				checkedOutEdit := "package repo\n\nfunc CheckedOutTarget() {}\n"
				checkoutMutationGit(t, f.worktree, "checkout", "-b", "other-target")
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "edit.go"), []byte(checkedOutEdit), 0o644))
				checkoutMutationGit(t, f.worktree, "add", "edit.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "alternate target bytes")
				checkoutMutationGit(t, f.worktree, "checkout", "start-target")
				require.Eventually(t, func() bool {
					route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					return err == nil && found && route.State == store_sqlite.RouteActive
				}, 15*time.Second, 25*time.Millisecond)

				beforeRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)

				target := filepath.Join(f.worktree, "edit.go")
				startBytes, err := os.ReadFile(target)
				require.NoError(t, err)

				hookFired := false
				runCheckout := func(*mutationCommitRecord) {
					hookFired = true
					checkoutMutationGit(t, f.worktree, "checkout", "other-target")
				}
				if stage == "pre_commit" {
					f.srv.mutationPreCommitHook = runCheckout
				} else {
					f.srv.mutationPostPrepareHook = runCheckout
				}

				args := map[string]any{
					"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func LostUpdate() {}", "format": "json",
				}
				if withBaseSHA {
					args["base_sha"] = gitBlobSHA(startBytes)
				}
				r := f.editSymbol(t, f.worktree, "git-race-symbol", args)

				require.True(t, hookFired, "expected %s hook to run", stage)
				require.True(t, r.IsError, viewResultText(t, r))
				text := viewResultText(t, r)
				require.Contains(t, text, "disk_status=not_applied")
				if withBaseSHA {
					require.Contains(t, text, "base_sha mismatch")
				} else {
					require.Contains(t, text, errTargetFileChanged)
					require.NotContains(t, text, "base_sha mismatch")
				}
				requireNoNativeFallbackAndUnchanged(t, f, target, []byte(checkedOutEdit))

				if stage == "pre_commit" {
					afterRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, beforeRoute, afterRoute, "pre-commit target drift must not withdraw active dirty route")
				} else {
					require.Eventually(t, func() bool {
						route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
						return err == nil && found && route.State == store_sqlite.RouteActive
					}, 15*time.Second, 25*time.Millisecond, "withdrawn route did not recover after post-Prepare refusal")
				}
			})
		}
	}
}

func TestSymbolEditHeadMoveUnrelatedFileExactGraphReadBack(t *testing.T) {
	for _, timing := range []string{"before_admission", "during_prepare"} {
		for _, facade := range []bool{false, true} {
			mode := "legacy"
			if facade {
				mode = "facade"
			}
			t.Run(timing+"/"+mode, func(t *testing.T) {
				if facade {
					t.Setenv("GORTEX_TOOLS", "facade-v1")
				}
				f := newRealCheckoutMutationFixture(t)
				baseHead := checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD")

				checkoutMutationGit(t, f.worktree, "checkout", "-b", "unrelated-head")
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "unrelated.go"), []byte("package repo\n\nfunc UnrelatedHeadMove() {}\n"), 0o644))
				checkoutMutationGit(t, f.worktree, "add", "unrelated.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "unrelated file commit")
				checkoutMutationGit(t, f.worktree, "checkout", "--detach", baseHead)
				require.Eventually(t, func() bool {
					route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					return err == nil && found && route.State == store_sqlite.RouteActive
				}, 15*time.Second, 25*time.Millisecond)

				ordinaryAdmissions := 0
				prev := mutationBeforeAdmission
				mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
				t.Cleanup(func() { mutationBeforeAdmission = prev })

				moved := false
				moveHead := func() {
					moved = true
					checkoutMutationGit(t, f.worktree, "checkout", "unrelated-head")
				}
				if timing == "before_admission" {
					moveHead()
				} else {
					f.srv.mutationPostPrepareHook = func(*mutationCommitRecord) { moveHead() }
				}

				const wantDecl = "func AfterHeadMoveSymbolReadBack() {}"
				var r *mcplib.CallToolResult
				if facade {
					tool := f.srv.mcpServer.GetTool("edit")
					require.NotNil(t, tool)
					req := mcplib.CallToolRequest{}
					req.Params.Name = "edit"
					req.Params.Arguments = map[string]any{
						"operation":   "symbol",
						"target":      map[string]any{"symbol": "repo/edit.go::New"},
						"match":       "func New() {}",
						"replacement": wantDecl,
						"format":      "json",
					}
					ctx := WithSessionCWD(WithSessionID(t.Context(), "head-move-facade-symbol"), f.worktree)
					var callErr error
					r, callErr = tool.Handler(ctx, req)
					require.NoError(t, callErr)
				} else {
					r = f.editSymbol(t, f.worktree, "head-move-legacy-symbol", map[string]any{
						"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": wantDecl, "format": "json",
					})
				}

				require.True(t, moved, "HEAD move did not run")
				require.False(t, r.IsError, viewResultText(t, r))
				require.Zero(t, ordinaryAdmissions, "physical edit_symbol must not enter materialized admission")

				f.awaitMutation(t, f.worktree, r)

				diskBytes, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
				require.NoError(t, err)
				require.Contains(t, string(diskBytes), wantDecl)

				readCtx := WithSessionCWD(WithSessionID(t.Context(), "head-move-symbol-exact-readback"), f.worktree)
				var symRes *mcplib.CallToolResult
				if facade {
					readTool := f.srv.mcpServer.GetTool("read")
					require.NotNil(t, readTool)
					readReq := mcplib.CallToolRequest{}
					readReq.Params.Name = "read"
					readReq.Params.Arguments = map[string]any{
						"operation":     "source",
						"target":        map[string]any{"symbol": "repo/edit.go::AfterHeadMoveSymbolReadBack"},
						"context_lines": 0,
						"require_exact": true,
						"format":        "json",
					}
					symRes, err = readTool.Handler(readCtx, readReq)
				} else {
					symReq := mcplib.CallToolRequest{}
					symReq.Params.Name = "get_symbol_source"
					symReq.Params.Arguments = map[string]any{
						"id":            "repo/edit.go::AfterHeadMoveSymbolReadBack",
						"context_lines": 0,
						"require_exact": true,
						"format":        "json",
					}
					symRes, err = f.srv.wrapToolHandler(f.srv.handleGetSymbolSource)(readCtx, symReq)
				}
				require.NoError(t, err)
				require.False(t, symRes.IsError, viewResultText(t, symRes))

				fresh := resultFreshness(t, symRes)
				require.Equal(t, true, fresh["exact"])
				require.Equal(t, "worktree:"+f.checkoutID, fresh["actual_view"])

				payload := decodeFileOpsResult(t, symRes)
				require.Equal(t, "repo/edit.go::AfterHeadMoveSymbolReadBack", payload["id"])
				require.Equal(t, "AfterHeadMoveSymbolReadBack", payload["name"])
				require.Contains(t, payload["source"], wantDecl)
			})
		}
	}
}

func TestSymbolEditRetiredRouteAndOverlayRemainRefused(t *testing.T) {
	t.Run("retired_route", func(t *testing.T) {
		stack := newViewStack(t)
		lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
			MultiIndexer: stack.srv.multiIndexer, ConfigManager: stack.srv.configManager,
			Graph: stack.store, Logger: zap.NewNop(), ViewLeases: stack.leases,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = lifecycle.Close() })
		stack.srv.lifecycle = lifecycle
		retireRoute(t, stack)

		ctx := routeRefusalContext(t, stack.worktreeRoot, "edit_symbol")
		req := mcplib.CallToolRequest{}
		req.Params.Name = "edit_symbol"
		req.Params.Arguments = map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func Bad() {}", "format": "json",
		}
		res, err := stack.srv.wrapToolHandler(stack.srv.handleEditSymbol)(ctx, req)
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, viewResultText(t, res), graphview.CodeViewBuilding)
	})

	t.Run("editor_overlay_and_immutable_git_ref", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		editPath := filepath.Join(f.worktree, "edit.go")
		original, err := os.ReadFile(editPath)
		require.NoError(t, err)

		// Editor buffer overlay refuses with CodeViewReadOnly.
		const overlaySession = "symbol-overlay-blocks-physical"
		mgr := daemon.NewOverlayManager(time.Minute)
		require.NoError(t, mgr.RegisterWithID(overlaySession, "checkout-mutations"))
		require.NoError(t, mgr.Push(overlaySession, daemon.OverlayFile{
			Path:    editPath,
			Content: "package repo\nfunc UnsavedBuffer() {}\n",
		}, nil))
		prevOverlays := f.srv.overlays
		f.srv.SetOverlayManager(mgr)
		defer f.srv.SetOverlayManager(prevOverlays)

		ovRes := f.editSymbol(t, f.worktree, overlaySession, map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func Bad() {}", "format": "json",
		})
		require.True(t, ovRes.IsError)
		require.Contains(t, viewResultText(t, ovRes), graphview.CodeViewReadOnly)

		// Immutable git_ref view refuses with CodeViewReadOnly.
		refRes := f.editSymbol(t, f.worktree, "symbol-immutable-ref", map[string]any{
			"id":         "repo/edit.go::New",
			"old_source": "func New() {}",
			"new_source": "func Bad() {}",
			"view":       map[string]any{"kind": "git_ref", "graph_id": indexer.GraphIDFor("repo"), "value": "refs/heads/main"},
			"format":     "json",
		})
		require.True(t, refRes.IsError)
		require.Contains(t, viewResultText(t, refRes), graphview.CodeViewReadOnly)

		after, err := os.ReadFile(editPath)
		require.NoError(t, err)
		require.Equal(t, original, after)
	})

	t.Run("replaced_checkout_root_refused_on_dry_run", func(t *testing.T) {
		f := newRealCheckoutMutationFixture(t)
		// Replace persisted RootPathIdentity in catalog path evidence to prove dry_run checks GetCheckoutPathEvidence.
		ev, found, err := f.store.Catalog().GetCheckoutPathEvidence(t.Context(), f.checkoutID)
		require.NoError(t, err)
		if !found {
			ev = store_sqlite.CheckoutPathEvidence{CheckoutID: f.checkoutID}
		}
		ev.RootPathIdentity = "replaced-root-identity-mismatch"
		require.NoError(t, f.store.Catalog().UpsertCheckoutPathEvidence(t.Context(), ev))

		dryRes := f.editSymbol(t, f.worktree, "replaced-root-dry-run", map[string]any{
			"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func Bad() {}", "dry_run": true, "format": "json",
		})
		require.True(t, dryRes.IsError)
		text := viewResultText(t, dryRes)
		require.Contains(t, text, graphview.CodeViewReadOnly)
		require.Contains(t, text, "checkout root was replaced")
	})
}

func TestSymbolEditPreverifiedCacheInvalidation(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	gate.Open()
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
		l.SetBuildGate(gate)
	})
	editPath := filepath.Join(f.worktree, "edit.go")
	original, err := os.ReadFile(editPath)
	require.NoError(t, err)

	ctx := WithSessionCWD(WithSessionID(t.Context(), "preverify-cache"), f.worktree)
	selector := graphview.Selector{Kind: graphview.SelectorAuto}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_symbol"
	req.Params.Arguments = map[string]any{
		"id":         "repo/edit.go::New",
		"old_source": "func New() {}",
		"new_source": "func NewStage1() {}",
		"format":     "json",
	}
	control, err := f.srv.resolveCheckoutControlScope(ctx, selector, &req)
	require.NoError(t, err)
	require.NotNil(t, control)

	// 1. Unit matches checks: exact target + bytes hit; byte drift or mismatched canonicalID miss.
	pre := f.srv.preverifyPhysicalEditSymbol(ctx, selector, control, "repo/edit.go::New")
	require.NotNil(t, pre)
	require.NotNil(t, pre.verified.node)
	require.Equal(t, "repo/edit.go::New", pre.target.canonicalID)
	require.True(t, pre.matches(pre.target, original))

	drifted := append(append([]byte(nil), original...), []byte("\n// drift\n")...)
	require.False(t, pre.matches(pre.target, drifted))

	otherTarget := pre.target
	otherTarget.canonicalID = "repo/edit.go::Other"
	require.False(t, pre.matches(otherTarget, original))

	// 2. End-to-end cache-hit proof across Stage 1, Stage 2, and Stage 3.
	var cacheHits atomic.Int32
	f.srv.physicalSymbolCacheHit = func() { cacheHits.Add(1) }
	t.Cleanup(func() {
		f.srv.physicalSymbolCacheHit = nil
		f.srv.physicalSymbolAfterPreverify = nil
	})

	releaseGate, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
	require.NoError(t, err)
	releaseGate = sync.OnceFunc(releaseGate)
	t.Cleanup(releaseGate)

	// Stage 1 hit: unchanged indexed FileMetaRow.
	cacheHits.Store(0)
	stage1Res := f.editSymbol(t, f.worktree, "preverify-cache", map[string]any{
		"id":         "repo/edit.go::New",
		"old_source": "func New() {}",
		"new_source": "func NewStage1() {}",
		"format":     "json",
	})
	require.False(t, stage1Res.IsError, viewResultText(t, stage1Res))
	require.Equal(t, int32(1), cacheHits.Load(), "Stage 1 pre-verified span must hit under path lock")
	got1, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.Contains(t, string(got1), "func NewStage1() {}")
	require.NotNil(t, liveEntry(pendingFileProjections, editPath))

	// Stage 2 hit: live pending projection while withdrawn Stage 1 route is checked.
	cacheHits.Store(0)
	stage2Res := f.editSymbol(t, f.worktree, "preverify-cache", map[string]any{
		"id":         "repo/edit.go::NewStage1",
		"old_source": "func NewStage1() {}",
		"new_source": "func NewStage2() {}",
		"format":     "json",
	})
	require.False(t, stage2Res.IsError, viewResultText(t, stage2Res))
	require.Equal(t, int32(1), cacheHits.Load(), "Stage 2 pre-verified pending projection span must hit under path lock")
	got2, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.Contains(t, string(got2), "func NewStage2() {}")

	// Stage 3 hit: settle publication, then drift bytes on disk away from both FileMetaRow and pending projections.
	releaseGate()
	f.awaitMutation(t, f.worktree, stage2Res)
	cur2, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(editPath, append([]byte("// external stage3 drift 1\n// external stage3 drift 2\n"), cur2...), 0o644))

	cacheHits.Store(0)
	stage3Res := f.editSymbol(t, f.worktree, "preverify-cache", map[string]any{
		"id":         "repo/edit.go::NewStage2",
		"old_source": "func NewStage2() {}",
		"new_source": "func NewStage3() {}",
		"format":     "json",
	})
	require.False(t, stage3Res.IsError, viewResultText(t, stage3Res))
	require.Equal(t, int32(1), cacheHits.Load(), "Stage 3 pre-verified extracted span must hit under path lock")
	got3, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.Contains(t, string(got3), "func NewStage3() {}")
	f.awaitMutation(t, f.worktree, stage3Res)

	// 3. End-to-end concurrent file drift between preverifyPhysicalEditSymbol and BeginCheckoutPhysicalMutation.
	var driftFired atomic.Bool
	f.srv.physicalSymbolAfterPreverify = func() {
		if driftFired.CompareAndSwap(false, true) {
			cur, readErr := os.ReadFile(editPath)
			require.NoError(t, readErr)
			require.NoError(t, os.WriteFile(editPath, append([]byte("// concurrent header 1\n// concurrent header 2\n"), cur...), 0o644))
		}
	}
	cacheHits.Store(0)
	shiftRes := f.editSymbol(t, f.worktree, "preverify-cache", map[string]any{
		"id":         "repo/edit.go::NewStage3",
		"old_source": "func NewStage3() {}",
		"new_source": "func NewShifted() {}",
		"format":     "json",
	})
	f.srv.physicalSymbolAfterPreverify = nil
	require.True(t, driftFired.Load())
	require.False(t, shiftRes.IsError, viewResultText(t, shiftRes))
	require.Zero(t, cacheHits.Load(), "stale pre-verified span must be rejected after concurrent byte drift")
	gotShift, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.Contains(t, string(gotShift), "// concurrent header 1\n// concurrent header 2\n")
	require.Contains(t, string(gotShift), "func NewShifted() {}")
	require.NotContains(t, string(gotShift), "func NewStage3() {}")
	f.awaitMutation(t, f.worktree, shiftRes)

	// 4. End-to-end checkout root replacement between preverifyPhysicalEditSymbol and BeginCheckoutPhysicalMutation.
	beforeReplace, err := os.ReadFile(editPath)
	require.NoError(t, err)
	var replaceFired atomic.Bool
	f.srv.physicalSymbolAfterPreverify = func() {
		if replaceFired.CompareAndSwap(false, true) {
			ev, found, evErr := f.store.Catalog().GetCheckoutPathEvidence(t.Context(), f.checkoutID)
			require.NoError(t, evErr)
			if !found {
				ev = store_sqlite.CheckoutPathEvidence{CheckoutID: f.checkoutID}
			}
			ev.RootPathIdentity = "replaced-between-preverify-and-begin"
			require.NoError(t, f.store.Catalog().UpsertCheckoutPathEvidence(t.Context(), ev))
		}
	}
	cacheHits.Store(0)
	replaceRes := f.editSymbol(t, f.worktree, "preverify-cache", map[string]any{
		"id":         "repo/edit.go::NewShifted",
		"old_source": "func NewShifted() {}",
		"new_source": "func MustNotLand() {}",
		"format":     "json",
	})
	f.srv.physicalSymbolAfterPreverify = nil
	require.True(t, replaceFired.Load())
	require.True(t, replaceRes.IsError)
	require.Contains(t, viewResultText(t, replaceRes), graphview.CodeViewReadOnly)
	require.Zero(t, cacheHits.Load())
	afterReplace, err := os.ReadFile(editPath)
	require.NoError(t, err)
	require.Equal(t, beforeReplace, afterReplace)
}
