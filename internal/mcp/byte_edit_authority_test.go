package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

func byteEditFixtureHeadProof(t *testing.T, f *realCheckoutMutationFixture, forceUnavailable bool) bool {
	t.Helper()
	if forceUnavailable {
		// Git keeps its configured files ref store; only the optional stat proof
		// declines this unsupported layout.
		require.NoError(t, os.Mkdir(filepath.Join(f.primary, ".git", "reftable"), 0o755))
	}
	sampler, err := gitstate.NewDirtySampler(f.worktree, "", "")
	require.NoError(t, err)
	usable := sampler.CaptureHeadEvidence().Usable()
	if forceUnavailable {
		require.False(t, usable)
	}
	return usable
}

func byteEditFixtureViewMatches(ctx context.Context, f *realCheckoutMutationFixture) bool {
	view := requestViewFromContext(ctx)
	if view == nil || checkoutMutationFromContext(ctx) == nil || !pathkey.EqualPaths(view.viewRoot, f.worktree) {
		return false
	}
	return view.sourceScope == "file" && view.materialized == nil && view.sourceGraphPending
}

func TestPlainByteEditUsesSourceAuthorityAcrossPendingPublication(t *testing.T) {
	for _, forceUnavailable := range []bool{false, true} {
		name := "actual HEAD capability"
		if forceUnavailable {
			name = "unavailable HEAD evidence"
		}
		t.Run(name, func(t *testing.T) { testPlainByteEditAcrossPendingPublication(t, forceUnavailable) })
	}
}

func testPlainByteEditAcrossPendingPublication(t *testing.T, forceUnavailable bool) {
	f, blocked := newBlockedLifecycleFixture(t)
	byteEditFixtureHeadProof(t, f, forceUnavailable)
	old := f.edit(t, f.worktree, map[string]any{"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json"})
	require.False(t, old.IsError, viewResultText(t, old))
	select {
	case <-blocked.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("old publication never entered parser")
	}
	target := filepath.Join(f.worktree, "byte.go")
	before := []byte("package repo\nfunc ByteBefore() {}\n")
	require.NoError(t, os.WriteFile(target, before, 0o600))
	ordinaryAdmissions := 0
	previous := mutationBeforeAdmission
	mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
	t.Cleanup(func() { mutationBeforeAdmission = previous })

	// Plain edit_file WITHOUT base_sha or expected_occurrences uses physical authority.
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = map[string]any{"path": "repo/byte.go", "old_string": "ByteBefore", "new_string": "ByteAfter", "format": "json"}
	entered := make(chan struct{})
	result := make(chan *mcplib.CallToolResult, 1)
	ctx := WithSessionCWD(WithSessionID(t.Context(), "plain-byte-handoff"), f.worktree)
	go func() {
		r, err := f.srv.wrapToolHandler(func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			if !byteEditFixtureViewMatches(ctx, f) {
				return mcplib.NewToolResultError("wrong physical mutation authority"), nil
			}
			close(entered)
			return f.srv.handleEditFile(ctx, req)
		})(ctx, req)
		if err != nil {
			result <- mcplib.NewToolResultError(err.Error())
			return
		}
		result <- r
	}()
	select {
	case <-entered:
		t.Fatal("edit entered before old parser drained")
	case <-result:
		t.Fatal("edit returned before old parser drained")
	default:
	}
	disk, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, before, disk)
	blocked.unblock()
	var r *mcplib.CallToolResult
	select {
	case r = <-result:
	case <-time.After(20 * time.Second):
		t.Fatal("byte edit did not finish after drain")
	}
	require.False(t, r.IsError, viewResultText(t, r))
	select {
	case <-entered:
	default:
		t.Fatal("handler never received physical authority")
	}
	require.Zero(t, ordinaryAdmissions, "physical edit must not enter materialized routed-view admission")
	payload := decodeFileOpsResult(t, r)
	require.Equal(t, "applied", payload["status"])
	fresh := resultFreshness(t, r)
	require.Equal(t, "file", fresh["freshness_scope"])
	require.Equal(t, "pending", fresh["graph_freshness"])
	require.Equal(t, f.checkoutID, fresh["checkout_id"])
	_, refused := f.srv.lifecycle.CheckoutMutationRefusal(t.Context(), f.checkoutID, f.worktree)
	require.False(t, refused)
	disk, err = os.ReadFile(target)
	require.NoError(t, err)
	require.Contains(t, string(disk), "ByteAfter")
	prior, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(prior), "LifecycleBlocked")
	f.awaitMutation(t, f.worktree, r)
}

func TestByteEditAuthorityKeepsTargetGuardsAndExcludedShapes(t *testing.T) {
	for _, forceUnavailable := range []bool{false, true} {
		name := "actual HEAD capability"
		if forceUnavailable {
			name = "unavailable HEAD evidence"
		}
		t.Run(name, func(t *testing.T) { testByteEditTargetGuardsAndExcludedShapes(t, forceUnavailable) })
	}
}

func testByteEditTargetGuardsAndExcludedShapes(t *testing.T, forceUnavailable bool) {
	f := newRealCheckoutMutationFixture(t)
	byteEditFixtureHeadProof(t, f, forceUnavailable)
	original, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	args := func() map[string]any {
		return map[string]any{"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func EditedByte() {}", "base_sha": gitBlobSHA(original), "expected_occurrences": 1, "format": "json"}
	}
	for _, kind := range []string{"sha", "occurrence", "missing_old", "ambiguous_old", "parse", "foreign", "utf16", "immutable_ref", "editor_overlay"} {
		t.Run(kind, func(t *testing.T) {
			a := args()
			var r *mcplib.CallToolResult
			switch kind {
			case "sha":
				a["base_sha"] = "0000000000000000000000000000000000000000"
				r = f.edit(t, f.worktree, a)
			case "occurrence":
				a["expected_occurrences"] = 2
				r = f.edit(t, f.worktree, a)
			case "missing_old":
				delete(a, "base_sha")
				delete(a, "expected_occurrences")
				a["old_string"] = "func DoesNotExist() {}"
				r = f.edit(t, f.worktree, a)
			case "ambiguous_old":
				dupPath := filepath.Join(f.worktree, "dup.go")
				dupBytes := []byte("package repo\nfunc A() { _ = 1 }\nfunc B() { _ = 1 }\n")
				require.NoError(t, os.WriteFile(dupPath, dupBytes, 0o644))
				a = map[string]any{"path": "repo/dup.go", "old_string": "_ = 1", "new_string": "_ = 2", "format": "json"}
				r = f.edit(t, f.worktree, a)
				afterDup, readErr := os.ReadFile(dupPath)
				require.NoError(t, readErr)
				require.Equal(t, dupBytes, afterDup)
			case "parse":
				a["new_string"] = "func Broken("
				r = f.edit(t, f.worktree, a)
			case "foreign":
				a["path"] = filepath.Join(f.primary, "edit.go")
				r = f.edit(t, f.worktree, a)
			case "utf16":
				utf16Path := filepath.Join(f.worktree, "utf16.go")
				utf16Bytes := utf16LEWithBOM(t, "package repo\nfunc Legacy() {}\n")
				require.NoError(t, os.WriteFile(utf16Path, utf16Bytes, 0o644))
				r = f.edit(t, f.worktree, map[string]any{"path": "repo/utf16.go", "old_string": "Legacy", "new_string": "Modern", "format": "json"})
				require.Contains(t, viewResultText(t, r), "UTF-16")
				afterUTF16, readErr := os.ReadFile(utf16Path)
				require.NoError(t, readErr)
				require.Equal(t, utf16Bytes, afterUTF16)
			case "immutable_ref":
				a["view"] = map[string]any{"kind": "git_ref", "graph_id": indexer.GraphIDFor("repo"), "value": "refs/heads/main"}
				r = f.edit(t, f.worktree, a)
				require.Contains(t, viewResultText(t, r), graphview.CodeViewReadOnly)
			case "editor_overlay":
				const overlaySession = "overlay-blocks-physical"
				mgr := daemon.NewOverlayManager(time.Minute)
				require.NoError(t, mgr.RegisterWithID(overlaySession, "checkout-mutations"))
				require.NoError(t, mgr.Push(overlaySession, daemon.OverlayFile{
					Path:    filepath.Join(f.worktree, "edit.go"),
					Content: "package repo\nfunc UnsavedBuffer() {}\n",
				}, nil))
				prevOverlays := f.srv.overlays
				f.srv.SetOverlayManager(mgr)
				defer f.srv.SetOverlayManager(prevOverlays)
				ctx := WithSessionCWD(WithSessionID(t.Context(), overlaySession), f.worktree)
				req := mcplib.CallToolRequest{}
				req.Params.Name = "edit_file"
				req.Params.Arguments = a
				var callErr error
				r, callErr = f.srv.wrapToolHandler(f.srv.handleEditFile)(ctx, req)
				require.NoError(t, callErr)
				require.Contains(t, viewResultText(t, r), graphview.CodeViewReadOnly)
			}
			require.True(t, r.IsError, viewResultText(t, r))
			disk, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
			require.NoError(t, err)
			require.Equal(t, original, disk)
		})
	}
	for _, tc := range []struct {
		name string
		want bool
		fn   func(req *mcplib.CallToolRequest, a map[string]any, freshness *requestFreshness, caps *capabilityRequest)
	}{
		{name: "no_sha", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			delete(a, "base_sha")
			delete(a, "expected_occurrences")
		}},
		{name: "dry_run", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["dry_run"] = true
		}},
		{name: "bracketed_dynamic_route", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["path"] = "app/users/[id]/page.tsx"
		}},
		{name: "braced_route", want: true, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["path"] = "app/users/{id}/page.tsx"
		}},
		{name: "symbol_missing_id", want: false, fn: func(req *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			req.Params.Name = "edit_symbol"
		}},
		{name: "batch", want: false, fn: func(req *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			req.Params.Name = "batch_edit"
		}},
		{name: "fresh", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, freshness *requestFreshness, _ *capabilityRequest) {
			freshness.requireFresh = true
		}},
		{name: "deadline", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, freshness *requestFreshness, _ *capabilityRequest) {
			freshness.hasDeadline = true
		}},
		{name: "graph", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.required = []graphview.CapabilityID{graphview.CapSyntaxGraph}
		}},
		{name: "optional_graph", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.optional = []graphview.CapabilityID{graphview.CapSyntaxGraph}
		}},
		{name: "complete", want: false, fn: func(_ *mcplib.CallToolRequest, _ map[string]any, _ *requestFreshness, caps *capabilityRequest) {
			caps.requireComplete = true
		}},
		{name: "glob", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			a["path"] = "repo/*.go"
		}},
		{name: "missing_old_string", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			delete(a, "old_string")
		}},
		{name: "missing_new_string", want: false, fn: func(_ *mcplib.CallToolRequest, a map[string]any, _ *requestFreshness, _ *capabilityRequest) {
			delete(a, "new_string")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "edit_file"
			a := args()
			req.Params.Arguments = a
			freshness := requestFreshness{}
			caps := capabilityRequest{}
			tc.fn(&req, a, &freshness, &caps)
			_, eligible := f.srv.byteEditRequest(&req, freshness, caps)
			require.Equal(t, tc.want, eligible)
		})
	}
}

func TestByteEditFacadeUsesNormalizedGuardAndSelectedDisk(t *testing.T) {
	for _, forceUnavailable := range []bool{false, true} {
		name := "actual HEAD capability"
		if forceUnavailable {
			name = "unavailable HEAD evidence"
		}
		t.Run(name, func(t *testing.T) { testByteEditFacadeUsesNormalizedGuardAndSelectedDisk(t, forceUnavailable) })
	}
}

func testByteEditFacadeUsesNormalizedGuardAndSelectedDisk(t *testing.T, forceUnavailable bool) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f := newRealCheckoutMutationFixture(t)
	byteEditFixtureHeadProof(t, f, forceUnavailable)
	before, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	primary, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	priorHook := mutationBeforeAdmission
	defer func() { mutationBeforeAdmission = priorHook }()
	materialized := false
	mutationBeforeAdmission = func(context.Context) { materialized = true }
	r := f.facade(t, f.primary, "edit", map[string]any{"operation": "file", "target": map[string]any{"file": "repo/edit.go"}, "match": "func New() {}", "replacement": "func ByteFacade() {}", "guard": map[string]any{"base_sha": gitBlobSHA(before), "expected_occurrences": 1}, "view": map[string]any{"kind": "worktree", "path": f.worktree}, "format": "json"})
	require.False(t, r.IsError, viewResultText(t, r))
	fresh := resultFreshness(t, r)
	require.False(t, materialized, "physical file edit must not re-enter materialized admission")
	require.Equal(t, "file", fresh["freshness_scope"])
	require.Equal(t, "pending", fresh["graph_freshness"])
	require.Equal(t, f.checkoutID, fresh["checkout_id"])
	disk, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(disk), "ByteFacade")
	disk, err = os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, primary, disk)
	f.awaitMutation(t, f.primary, r)
}

func TestRejectedByteEditResumesEarlierPendingPublication(t *testing.T) {
	for _, forceUnavailable := range []bool{false, true} {
		name := "actual HEAD capability"
		if forceUnavailable {
			name = "unavailable HEAD evidence"
		}
		t.Run(name, func(t *testing.T) { testRejectedByteEditResumesEarlierPendingPublication(t, forceUnavailable) })
	}
}

func testRejectedByteEditResumesEarlierPendingPublication(t *testing.T, forceUnavailable bool) {
	f, blocked := newBlockedLifecycleFixture(t)
	byteEditFixtureHeadProof(t, f, forceUnavailable)
	prior := f.edit(t, f.worktree, map[string]any{"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json"})
	require.False(t, prior.IsError, viewResultText(t, prior))
	select {
	case <-blocked.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("earlier publication never reached barrier")
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = map[string]any{"path": "repo/edit.go", "old_string": "LifecycleBlocked", "new_string": "MustNotWrite", "base_sha": "0000000000000000000000000000000000000000", "expected_occurrences": 1, "format": "json"}
	ctx := WithSessionCWD(WithSessionID(t.Context(), "rejected-byte-handoff"), f.worktree)
	result := make(chan *mcplib.CallToolResult, 1)
	go func() {
		r, err := f.srv.wrapToolHandler(func(ctx context.Context, r mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			if !byteEditFixtureViewMatches(ctx, f) {
				return mcplib.NewToolResultError("wrong rejected-edit authority"), nil
			}
			return f.srv.handleEditFile(ctx, r)
		})(ctx, req)
		if err != nil {
			result <- mcplib.NewToolResultError(err.Error())
			return
		}
		result <- r
	}()
	blocked.unblock()
	var r *mcplib.CallToolResult
	select {
	case r = <-result:
	case <-time.After(20 * time.Second):
		t.Fatal("rejected byte request did not close")
	}
	require.True(t, r.IsError)
	require.Contains(t, viewResultText(t, r), "base_sha mismatch")
	disk, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(disk), "LifecycleBlocked")
	require.NotContains(t, string(disk), "MustNotWrite")
	f.awaitMutation(t, f.worktree, prior)
}

func TestGuardedReadyByteEditAfterUnrelatedSaveUsesCheckedAuthority(t *testing.T) {
	for _, kind := range []string{"unrelated_save_unavailable_head", "external_git_commit", "route_epoch_zero"} {
		t.Run(kind, func(t *testing.T) {
			f := newRealCheckoutMutationFixture(t)
			target := filepath.Join(f.worktree, "edit.go")
			primaryBefore, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
			require.NoError(t, err)
			unrelated := []byte("package repo\nfunc ConcurrentBeforeAdmission() {}\n")
			switch kind {
			case "unrelated_save_unavailable_head":
				byteEditFixtureHeadProof(t, f, true)
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "concurrent.go"), unrelated, 0o600))
			case "external_git_commit":
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "committed.go"), unrelated, 0o600))
				checkoutMutationGit(t, f.worktree, "add", "committed.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "external HEAD move before plain edit")
			case "route_epoch_zero":
				route, found, readErr := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, readErr)
				require.True(t, found)
				route.RouteEpoch = 0
				require.NoError(t, f.store.Catalog().UpsertCheckoutRoute(t.Context(), route))
			}

			// Plain edit_file without base_sha or expected_occurrences.
			req := mcplib.CallToolRequest{}
			req.Params.Name = "edit_file"
			req.Params.Arguments = map[string]any{"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func AfterPhysicalMotion() {}", "format": "json"}
			_, eligible := f.srv.byteEditRequest(&req, requestFreshness{}, capabilityRequest{})
			require.True(t, eligible)
			ordinaryAdmissions := 0
			previous := mutationBeforeAdmission
			mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
			t.Cleanup(func() { mutationBeforeAdmission = previous })
			ctx := WithSessionCWD(WithSessionID(t.Context(), "physical-"+kind), f.worktree)
			result, err := f.srv.wrapToolHandler(func(handlerCtx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				require.True(t, byteEditFixtureViewMatches(handlerCtx, f))
				return f.srv.handleEditFile(handlerCtx, request)
			})(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.IsError, viewResultText(t, result))
			require.Zero(t, ordinaryAdmissions, "physical edit must not enter materialized admission")
			fresh := resultFreshness(t, result)
			require.Equal(t, "file", fresh["freshness_scope"])
			require.Equal(t, "pending", fresh["graph_freshness"])
			_, refused := f.srv.lifecycle.CheckoutMutationRefusal(t.Context(), f.checkoutID, f.worktree)
			require.False(t, refused)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Contains(t, string(data), "func AfterPhysicalMotion() {}")
			if kind == "unrelated_save_unavailable_head" {
				other, readErr := os.ReadFile(filepath.Join(f.worktree, "concurrent.go"))
				require.NoError(t, readErr)
				require.Equal(t, unrelated, other)
			}
			primaryAfter, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
			require.NoError(t, err)
			require.Equal(t, primaryBefore, primaryAfter)
			f.awaitMutation(t, f.worktree, result)
		})
	}
}

func TestPhysicalEditTargetDriftRefusesBeforeWithdrawingRoute(t *testing.T) {
	cases := []struct {
		name        string
		wantMessage string
	}{
		{"edit_file", errTargetFileChanged},
		{"edit_file_base_sha", errBaseSHADrift},
		{"write_file_no_base_sha", errTargetFileChanged},
		{"write_file_base_sha", errBaseSHADrift},
		{"write_file_create_no_base_sha", errTargetFileChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRealCheckoutMutationFixture(t)
			target := filepath.Join(f.worktree, "edit.go")
			if tc.name == "write_file_create_no_base_sha" {
				target = filepath.Join(f.worktree, "created_race.go")
			}
			var original []byte
			if tc.name != "write_file_create_no_base_sha" {
				var err error
				original, err = os.ReadFile(target)
				require.NoError(t, err)
			}
			beforeRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			require.True(t, found)
			external := []byte("package repo\n\nfunc ExternalTargetDrift() {}\n")
			f.srv.mutationPreCommitHook = func(*mutationCommitRecord) {
				require.NoError(t, os.WriteFile(target, external, 0o644))
			}

			var r *mcplib.CallToolResult
			switch tc.name {
			case "edit_file":
				r = f.edit(t, f.worktree, map[string]any{
					"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func Clobbered() {}", "format": "json",
				})
			case "edit_file_base_sha":
				r = f.edit(t, f.worktree, map[string]any{
					"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func Clobbered() {}",
					"base_sha": gitBlobSHA(original), "format": "json",
				})
			case "write_file_no_base_sha":
				ctx := WithSessionCWD(WithSessionID(t.Context(), "write-target-drift-plain"), f.worktree)
				var callErr error
				r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
					"path": "repo/edit.go", "content": "package repo\n\nfunc Clobbered() {}\n", "format": "json",
				}))
				require.NoError(t, callErr)
			case "write_file_base_sha":
				ctx := WithSessionCWD(WithSessionID(t.Context(), "write-target-drift"), f.worktree)
				var callErr error
				r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
					"path": "repo/edit.go", "content": "package repo\n\nfunc Clobbered() {}\n",
					"base_sha": gitBlobSHA(original), "format": "json",
				}))
				require.NoError(t, callErr)
			case "write_file_create_no_base_sha":
				ctx := WithSessionCWD(WithSessionID(t.Context(), "write-create-drift-plain"), f.worktree)
				var callErr error
				r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
					"path": "repo/created_race.go", "content": "package repo\n\nfunc ClobberedCreate() {}\n", "format": "json",
				}))
				require.NoError(t, callErr)
			}
			require.True(t, r.IsError, viewResultText(t, r))
			text := viewResultText(t, r)
			require.Contains(t, text, "disk_status=not_applied")
			require.Contains(t, text, tc.wantMessage)
			if tc.wantMessage == errTargetFileChanged {
				require.NotContains(t, text, "base_sha mismatch")
			}
			afterDisk, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, external, afterDisk, "external target bytes must be preserved on drift")
			afterRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, beforeRoute, afterRoute, "target drift refusal must not withdraw the dirty route")
			_, refused := f.srv.lifecycle.CheckoutMutationRefusal(t.Context(), f.checkoutID, f.worktree)
			require.False(t, refused, "target byte drift must not arm read_only native fallback")
		})
	}
}

func TestPhysicalEditGitCheckoutSameTargetRefusesPreCommitAndPostPrepare(t *testing.T) {
	for _, stage := range []string{"pre_commit", "post_prepare"} {
		for _, tool := range []string{"edit_file", "write_file_overwrite", "write_file_create"} {
			t.Run(stage+"/"+tool, func(t *testing.T) {
				f := newRealCheckoutMutationFixture(t)

				// Commit the worktree's edit.go ("func New() {}") onto start-target, then
				// create an alternate commit on other-target that rewrites edit.go and adds
				// created_by_checkout.go, and switch back to start-target so git checkout
				// other-target cleanly rewrites the target inside the hook.
				checkoutMutationGit(t, f.worktree, "checkout", "-b", "start-target")
				checkoutMutationGit(t, f.worktree, "add", "edit.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "commit initial edit.go")

				checkedOutEdit := "package repo\n\nfunc CheckedOutTarget() {}\n"
				checkedOutCreate := "package repo\n\nfunc CreatedByCheckout() {}\n"
				checkoutMutationGit(t, f.worktree, "checkout", "-b", "other-target")
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "edit.go"), []byte(checkedOutEdit), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "created_by_checkout.go"), []byte(checkedOutCreate), 0o644))
				checkoutMutationGit(t, f.worktree, "add", "edit.go", "created_by_checkout.go")
				checkoutMutationGit(t, f.worktree, "commit", "-m", "alternate target bytes")
				checkoutMutationGit(t, f.worktree, "checkout", "start-target")
				require.Eventually(t, func() bool {
					route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					return err == nil && found && route.State == store_sqlite.RouteActive
				}, 15*time.Second, 25*time.Millisecond)

				beforeRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)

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

				target := filepath.Join(f.worktree, "edit.go")
				wantBytes := checkedOutEdit
				var r *mcplib.CallToolResult
				switch tool {
				case "edit_file":
					r = f.edit(t, f.worktree, map[string]any{
						"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LostUpdate() {}", "format": "json",
					})
				case "write_file_overwrite":
					ctx := WithSessionCWD(WithSessionID(t.Context(), "git-race-overwrite"), f.worktree)
					var callErr error
					r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
						"path": "repo/edit.go", "content": "package repo\n\nfunc LostUpdate() {}\n", "format": "json",
					}))
					require.NoError(t, callErr)
				case "write_file_create":
					target = filepath.Join(f.worktree, "created_by_checkout.go")
					wantBytes = checkedOutCreate
					ctx := WithSessionCWD(WithSessionID(t.Context(), "git-race-create"), f.worktree)
					var callErr error
					r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
						"path": "repo/created_by_checkout.go", "content": "package repo\n\nfunc LostCreate() {}\n", "format": "json",
					}))
					require.NoError(t, callErr)
				}

				require.True(t, hookFired, "expected %s hook to run", stage)
				require.True(t, r.IsError, viewResultText(t, r))
				text := viewResultText(t, r)
				require.Contains(t, text, "disk_status=not_applied")
				require.Contains(t, text, errTargetFileChanged)
				require.NotContains(t, text, "base_sha mismatch")

				afterDisk, err := os.ReadFile(target)
				require.NoError(t, err)
				require.Equal(t, wantBytes, string(afterDisk), "git checkout target bytes must remain untouched")

				_, refused := f.srv.lifecycle.CheckoutMutationRefusal(t.Context(), f.checkoutID, f.worktree)
				require.False(t, refused, "target drift must not arm read_only native fallback")

				if stage == "pre_commit" {
					afterRoute, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, beforeRoute, afterRoute, "pre-commit target drift must not withdraw the dirty route")
				} else {
					// Post-Prepare refusal may have withdrawn the dirty route before
					// rejecting the write; Close() must recover the checkout to RouteActive.
					require.Eventually(t, func() bool {
						route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
						return err == nil && found && route.State == store_sqlite.RouteActive
					}, 15*time.Second, 25*time.Millisecond, "withdrawn route did not recover after post-Prepare refusal")
				}
			})
		}
	}
}

func TestPhysicalEditHeadMoveUnrelatedFileExactGraphReadBack(t *testing.T) {
	for _, timing := range []string{"before_admission", "during_prepare"} {
		for _, tool := range []string{"edit_file", "write_file"} {
			t.Run(timing+"/"+tool, func(t *testing.T) {
				f := newRealCheckoutMutationFixture(t)
				baseHead := checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD")

				// Create an alternate commit that changes only an unrelated file so
				// HEAD moves underneath the edit without touching repo/edit.go.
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
				previous := mutationBeforeAdmission
				mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
				t.Cleanup(func() { mutationBeforeAdmission = previous })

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

				const wantDecl = "func AfterHeadMoveReadBack() {}"
				const wantFile = "package repo\n\n" + wantDecl + "\n"
				var r *mcplib.CallToolResult
				if tool == "edit_file" {
					r = f.edit(t, f.worktree, map[string]any{
						"path": "repo/edit.go", "old_string": "func New() {}", "new_string": wantDecl, "format": "json",
					})
				} else {
					ctx := WithSessionCWD(WithSessionID(t.Context(), "head-move-write"), f.worktree)
					var callErr error
					r, callErr = f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
						"path": "repo/edit.go", "content": wantFile, "format": "json",
					}))
					require.NoError(t, callErr)
				}
				require.True(t, moved, "HEAD move did not run")
				require.False(t, r.IsError, viewResultText(t, r))
				require.Zero(t, ordinaryAdmissions, "physical edit must not enter materialized admission")

				f.awaitMutation(t, f.worktree, r)

				diskBytes, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
				require.NoError(t, err)
				require.Contains(t, string(diskBytes), wantDecl)

				// Exact graph read-back (#1670): must serve the worktree view (not base
				// fallback) with exact bytes and symbol attribution for the new content.
				readCtx := WithSessionCWD(WithSessionID(t.Context(), "head-move-exact-readback"), f.worktree)
				symReq := mcplib.CallToolRequest{}
				symReq.Params.Name = "get_symbol_source"
				symReq.Params.Arguments = map[string]any{
					"id":            "repo/edit.go::AfterHeadMoveReadBack",
					"context_lines": 0,
					"require_exact": true,
					"format":        "json",
				}
				symRes, err := f.srv.wrapToolHandler(f.srv.handleGetSymbolSource)(readCtx, symReq)
				require.NoError(t, err)
				require.False(t, symRes.IsError, viewResultText(t, symRes))

				fresh := resultFreshness(t, symRes)
				require.Equal(t, true, fresh["exact"])
				require.Equal(t, "worktree:"+f.checkoutID, fresh["actual_view"])

				payload := decodeFileOpsResult(t, symRes)
				require.Equal(t, "repo/edit.go::AfterHeadMoveReadBack", payload["id"])
				require.Equal(t, "AfterHeadMoveReadBack", payload["name"])
				require.Contains(t, payload["source"], wantDecl)

				var reader graph.Reader
				checkReq := mcplib.CallToolRequest{}
				checkReq.Params.Name = "get_symbol"
				checkReq.Params.Arguments = map[string]any{"require_exact": true}
				checkRes, err := f.srv.wrapToolHandler(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					reader = f.srv.readerFor(ctx)
					return mcplib.NewToolResultText(`{"ok":true}`), nil
				})(readCtx, checkReq)
				require.NoError(t, err)
				require.False(t, checkRes.IsError, viewResultText(t, checkRes))
				require.True(t, hasNode(reader, "repo/edit.go::AfterHeadMoveReadBack"))
				require.False(t, hasNode(reader, "repo/edit.go::New"))
				require.True(t, hasNode(reader, "repo/unrelated.go::UnrelatedHeadMove"))
			})
		}
	}
}

func TestPhysicalEditAndWriteDryRunAcrossBlockedPublicationAndGuards(t *testing.T) {
	t.Run("nonblocking_across_blocked_parser", func(t *testing.T) {
		f, blocked := newBlockedLifecycleFixture(t)
		prior := f.edit(t, f.worktree, map[string]any{"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json"})
		require.False(t, prior.IsError, viewResultText(t, prior))
		select {
		case <-blocked.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("prior publication never entered parser")
		}
		defer blocked.unblock()

		ordinaryAdmissions := 0
		previous := mutationBeforeAdmission
		mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
		t.Cleanup(func() { mutationBeforeAdmission = previous })

		beforeEdit, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		editRes := f.edit(t, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": "LifecycleBlocked", "new_string": "DryRunPreview", "dry_run": true, "format": "json",
		})
		require.False(t, editRes.IsError, viewResultText(t, editRes))
		editPayload := decodeFileOpsResult(t, editRes)
		require.Equal(t, "would_apply", editPayload["status"])
		require.Equal(t, true, editPayload["dry_run"])
		require.Contains(t, editPayload["diff"], "DryRunPreview")
		editFresh := resultFreshness(t, editRes)
		require.Equal(t, "file", editFresh["freshness_scope"])
		require.NotEmpty(t, editFresh["checkout_incarnation"])

		ctx := WithSessionCWD(WithSessionID(t.Context(), "write-dry-run-blocked"), f.worktree)
		writeRes, err := f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
			"path": "repo/new_preview.go", "content": "package repo\nfunc PreviewCreate() {}\n", "dry_run": true, "format": "json",
		}))
		require.NoError(t, err)
		require.False(t, writeRes.IsError, viewResultText(t, writeRes))
		writePayload := decodeFileOpsResult(t, writeRes)
		require.Equal(t, "would_create", writePayload["status"])
		require.Equal(t, true, writePayload["dry_run"])
		require.Contains(t, writePayload["diff"], "PreviewCreate")
		writeFresh := resultFreshness(t, writeRes)
		require.Equal(t, "file", writeFresh["freshness_scope"])
		require.NotEmpty(t, writeFresh["checkout_incarnation"])

		require.Zero(t, ordinaryAdmissions)
		afterEdit, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, err)
		require.Equal(t, beforeEdit, afterEdit)
		_, statErr := os.Stat(filepath.Join(f.worktree, "new_preview.go"))
		require.True(t, os.IsNotExist(statErr))

		// Outside-root, .git, symlink escape, and UTF-16 write_file previews still refuse while blocked.
		utf16Path := filepath.Join(f.worktree, "utf16_preview.go")
		utf16Bytes := utf16LEWithBOM(t, "package repo\nfunc Legacy() {}\n")
		require.NoError(t, os.WriteFile(utf16Path, utf16Bytes, 0o644))
		utf16Res, err := f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
			"path": "repo/utf16_preview.go", "content": "package repo\nfunc UTF8() {}\n", "dry_run": true, "format": "json",
		}))
		require.NoError(t, err)
		require.True(t, utf16Res.IsError)
		require.Contains(t, viewResultText(t, utf16Res), "UTF-16")

		outsideRes := f.edit(t, f.worktree, map[string]any{
			"path": filepath.Join(f.primary, "edit.go"), "old_string": "Old", "new_string": "Bad", "dry_run": true, "format": "json",
		})
		require.True(t, outsideRes.IsError)

		gitRes, err := f.srv.wrapToolHandler(f.srv.handleWriteFile)(ctx, writeFileRequest(map[string]any{
			"path": filepath.Join(f.worktree, ".git"), "content": "bad", "dry_run": true, "format": "json",
		}))
		require.NoError(t, err)
		require.True(t, gitRes.IsError)

		escapeLink := filepath.Join(f.worktree, "escape.go")
		if linkErr := os.Symlink(filepath.Join(f.primary, "edit.go"), escapeLink); linkErr == nil {
			symlinkRes := f.edit(t, f.worktree, map[string]any{
				"path": "repo/escape.go", "old_string": "Old", "new_string": "Bad", "dry_run": true, "format": "json",
			})
			require.True(t, symlinkRes.IsError)
		}

		blocked.unblock()
		f.awaitMutation(t, f.worktree, prior)
	})

	t.Run("refuses_sibling_repo_prefixed_path_and_nonready_or_retired_checkouts", func(t *testing.T) {
		stack := newViewStackWithSibling(t)
		lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
			MultiIndexer: stack.srv.multiIndexer, ConfigManager: stack.srv.configManager,
			Graph: stack.store, Logger: zap.NewNop(), ViewLeases: stack.leases,
		})
		require.NoError(t, err)
		stack.srv.lifecycle = lifecycle

		// Sibling-repo prefixed path must be refused rather than re-rooted into the worktree.
		res, err := stack.callHandler(t, stack.worktreeRoot, "edit_file", map[string]any{
			"path": "sibling/sibling.go", "old_string": "func Sibling() {}", "new_string": "func Bad() {}", "dry_run": true, "format": "json",
		}, stack.srv.handleEditFile)
		require.NoError(t, err)
		require.True(t, res.IsError, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "outside selected working copy")

		// Retired route refuses dry_run with CodeViewBuilding.
		retireRoute(t, stack)
		ctx := routeRefusalContext(t, stack.worktreeRoot, "edit_file")
		req := mcplib.CallToolRequest{}
		req.Params.Name = "edit_file"
		req.Params.Arguments = map[string]any{
			"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func Bad() {}", "dry_run": true, "format": "json",
		}
		retiredRes, err := stack.srv.wrapToolHandler(stack.srv.handleEditFile)(ctx, req)
		require.NoError(t, err)
		require.True(t, retiredRes.IsError)
		require.Contains(t, viewResultText(t, retiredRes), graphview.CodeViewBuilding)

		// Unavailable/grace checkout refuses dry_run with CodeCheckoutInaccessible.
		checkout, found, err := stack.store.Catalog().GetCheckout(t.Context(), "wt-view")
		require.NoError(t, err)
		require.True(t, found)
		checkout.State = store_sqlite.CheckoutStateUnavailable
		require.NoError(t, stack.store.Catalog().UpsertCheckout(t.Context(), checkout))
		unavailRes, err := stack.callHandler(t, stack.worktreeRoot, "edit_file", map[string]any{
			"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func Bad() {}", "dry_run": true, "format": "json",
		}, stack.srv.handleEditFile)
		require.NoError(t, err)
		require.True(t, unavailRes.IsError)
		require.Contains(t, viewResultText(t, unavailRes), graphview.CodeCheckoutInaccessible)
	})
}

func TestCommitFileMutationRefusesSourceDryRunView(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	target := filepath.Join(f.worktree, "edit.go")
	before, err := os.ReadFile(target)
	require.NoError(t, err)
	ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindWorktree, viewRoot: f.worktree, sourceScope: "file", sourceDryRun: true})
	record, err := f.srv.commitHeldFileMutationForTest(t, ctx, "write_file", "", "", "repo/edit.go", target, []byte("package repo\nfunc Bad() {}\n"), 0o644)
	require.ErrorIs(t, err, errMutationNotApplied)
	require.ErrorContains(t, err, "dry-run view cannot commit bytes to disk")
	require.Equal(t, mutationDiskNotApplied, record.diskStatus())
	after, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
