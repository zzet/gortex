//go:build !gortex_mcp_sharded || gortex_mcp_shard2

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

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
)

func publicAdmissionFixture(t *testing.T, shape string) *realCheckoutMutationFixture {
	t.Helper()
	f := newWorktreeBatchFixture(t)
	t.Cleanup(f.srv.DrainBackground)
	if shape == "batch_edit" {
		t.Setenv("GORTEX_TOOLS", "full")
		return restartPhysicalBatch(t, f)
	}
	return f
}

func admissionArgs(shape string, changes []any, id string) map[string]any {
	if shape == "batch_edit" {
		return map[string]any{"edits": changes, "transaction_id": id}
	}
	return worktreeBatchArgs(changes, id)
}

// A real first activation: this checkout did not exist when the fixture's
// original worktree built its route. Install the gate before discovery.
func firstBatchActivation(t *testing.T, f *realCheckoutMutationFixture) func() {
	t.Helper()
	gate := indexer.NewViewBuildGate()
	f.srv.lifecycle.SetBuildGate(gate)
	t.Cleanup(gate.Open)
	root := addWorktreeBatchSibling(t, f)
	checkout, found, err := graphview.RegisteredCheckoutForPath(t.Context(), f.store.Catalog(), root)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, f.checkoutID, checkout.CheckoutID)
	require.True(t, pathkey.EqualPaths(root, checkout.RootPath))
	f.worktree, f.checkoutID = root, checkout.CheckoutID
	require.True(t, f.srv.lifecycle.ActivateCheckout(f.checkoutID, "first batch"))
	awaitPhysicalBatchCoordinator(t, f)
	return gate.Open
}

// The batch is the first request after a restart, so nothing has activated the
// worktree yet. It waits for the coordinator instead of answering "busy".
func TestPhysicalBatchIsFirstRequestOnDormantWorktree(t *testing.T) {
	for _, route := range []string{"cold", "active"} {
		t.Run(route, func(t *testing.T) {
			f := publicAdmissionFixture(t, "edit")
			require.NoError(t, f.srv.lifecycle.Close())
			open := startDormantPhysicalBatchRoute(t, f, route)
			before, _, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			attempts := countPhysicalBatchAdmissions(f)
			const id = "first-request"
			written := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id))
			ticket := requirePendingBatchAdmission(t, f, written, id, before.DirtyGenerationID)
			require.EqualValues(t, 1, attempts.Load())
			open()
			requirePublishedBatchAdmission(t, f, ticket)
		})
	}
}

// The pre-write parse gate also covers a batch that commits from checkout and
// file evidence. The override has to reach the transaction in the batch request.
func TestPhysicalBatchParseGate(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		t.Run(shape, func(t *testing.T) {
			f := publicAdmissionFixture(t, shape)
			open := freezePhysicalBatchRoute(t, f, "active")
			defer open()
			attempts := countPhysicalBatchAdmissions(f)
			changes := worktreeBatchChanges("New")
			const broken = "func broken( {"
			changes[0].(map[string]any)["new_string"] = broken

			refused := lifecycleResultPayload(t, f.facade(t, f.worktree, shape, admissionArgs(shape, changes, "gated")))
			require.Equal(t, "aborted", refused["status"])
			require.Equal(t, "unchanged", refused["disk_status"])
			require.Contains(t, refused["error"], "parse gate: writing")
			requireWorktreeBatchOriginals(t, f)

			args := admissionArgs(shape, changes, "overridden")
			options := args
			if shape == "edit" {
				options = args["options"].(map[string]any)
			}
			options["allow_parse_errors"] = true
			written := lifecycleResultPayload(t, f.facade(t, f.worktree, shape, args))
			require.Equal(t, "committed", written["disk_status"], "%+v", written)
			require.Len(t, written["parse_gate"], 1, "the receipt names the file the override let through")
			data, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
			require.NoError(t, err)
			require.Contains(t, string(data), broken)
			require.EqualValues(t, 2, attempts.Load(), "both batches use the physical route")
		})
	}
}

func countPhysicalBatchAdmissions(f *realCheckoutMutationFixture) *atomic.Int32 {
	var attempts atomic.Int32
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "before_admission" {
			attempts.Add(1)
		}
	}}
	return &attempts
}

func TestPhysicalBatchPublicAdmission(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		for _, tc := range []struct{ route, selection string }{
			{"cold", "cwd"}, {"pending", "checkout_id"}, {"withdrawn", "path"},
			{"active", "cwd"}, {"first_activation", "cwd"},
		} {
			t.Run(shape+"/"+tc.route, func(t *testing.T) {
				f := publicAdmissionFixture(t, shape)
				var open func()
				if tc.route == "first_activation" {
					open = firstBatchActivation(t, f)
				} else {
					open = freezePhysicalBatchRoute(t, f, tc.route)
				}
				before, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.Equal(t, tc.route != "cold" && tc.route != "first_activation", found)
				attempts := countPhysicalBatchAdmissions(f)
				var waits atomic.Int32
				f.srv.mutationRouteWaitEntered = func(context.Context) { waits.Add(1) }
				cwd := f.worktree
				if tc.selection != "cwd" {
					cwd = f.primary
				}
				const id = "public-admission"
				request := func(preview bool) map[string]any {
					changes := worktreeBatchChanges("New")
					args := admissionArgs(shape, changes, id)
					if tc.selection != "cwd" {
						value := f.checkoutID
						if tc.selection == "path" {
							value = f.worktree
						}
						args["view"] = map[string]any{"kind": "worktree", tc.selection: value}
						args["require_exact"] = true
						changes[0].(map[string]any)["path"] = "edit.go"
						changes[1].(map[string]any)["path"] = filepath.Join(f.worktree, "caller.go")
					}
					if preview {
						args["dry_run"] = true
					}
					return args
				}
				// No warmup, not even a preview, before the first activation call.
				if tc.route != "first_activation" {
					preview := f.facade(t, cwd, shape, request(true))
					plan := lifecycleResultPayload(t, preview)
					require.Equal(t, true, plan["dry_run"])
					require.EqualValues(t, 0, plan["conflicts"])
					require.Len(t, plan["plan"], 2)
					require.NotContains(t, preview.Meta.AdditionalFields, batchHandoffMeta)
					require.Zero(t, attempts.Load(), "preview acquired physical authority")
					requireNoAdmission(t, f)
					after, present, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
					require.NoError(t, err)
					require.Equal(t, found, present)
					require.Equal(t, before, after)
				}
				written := f.facade(t, cwd, shape, request(false))
				require.Zero(t, waits.Load(), "physical requests must not enter the graph wait")
				require.EqualValues(t, 1, attempts.Load(), "one lease for the complete batch")
				ticket := requirePendingBatchAdmission(t, f, written, id, before.DirtyGenerationID)
				open()
				requirePublishedBatchAdmission(t, f, ticket)
			})
		}
	}
}

func requireNoAdmission(t *testing.T, f *realCheckoutMutationFixture) {
	t.Helper()
	f.srv.batchTransactions.Range(func(key, _ any) bool {
		t.Errorf("unexpected transaction %v", key)
		return false
	})
	require.NoDirExists(t, batchTransactionRoot())
	requireNoBatchTickets(t, f)
	requireNoPhysicalStages(t, f.worktree)
	for _, path := range []string{"edit.go", "caller.go"} {
		require.Nil(t, liveEntry(pendingFileProjections, filepath.Join(f.worktree, path)))
	}
	requireWorktreeBatchOriginals(t, f)
}

// The gate is still closed. Require a durable physical decision and exactly
// one live publication receipt, not just a successful handler response.
func requirePendingBatchAdmission(t *testing.T, f *realCheckoutMutationFixture, result *mcplib.CallToolResult, id string, generation int64) string {
	t.Helper()
	payload := lifecycleResultPayload(t, result)
	require.EqualValues(t, 1, payload["version"])
	require.Equal(t, "committed", payload["disk_status"])
	require.Equal(t, "pending", payload["graph_status"])
	require.Equal(t, f.checkoutID, payload["checkout_id"])
	require.Equal(t, id, payload["transaction_id"])
	data, err := platform.ReadFile(batchManifestPath(id))
	require.NoError(t, err)
	var disk physicalBatchEnvelope
	require.NoError(t, json.Unmarshal(data, &disk))
	require.Equal(t, 2, disk.Version)
	require.Equal(t, "physical", disk.Authority)
	require.Equal(t, f.checkoutID, disk.Proof.CheckoutID)
	require.True(t, pathkey.EqualPaths(f.worktree, disk.Proof.Root))
	require.Equal(t, checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD"), disk.Proof.HeadCommit)
	require.Equal(t, id, disk.Receipt.TransactionID)
	require.Equal(t, generation, disk.Receipt.CheckoutGeneration)
	require.Equal(t, "committed", disk.Receipt.DiskStatus)
	require.Equal(t, "pending", disk.Receipt.GraphStatus)
	require.Len(t, disk.Entries, 2)
	require.Len(t, disk.Receipt.Files, 2)
	ticket := disk.Receipt.Files[0].ReindexReceipt
	require.NotEmpty(t, ticket)
	require.Equal(t, ticket, disk.Receipt.Files[1].ReindexReceipt)
	pending, found := f.srv.mutationReceiptState(ticket)
	require.True(t, found)
	require.True(t, pending.Pending)
	require.Equal(t, f.checkoutID, pending.checkoutID)
	require.Equal(t, disk.Proof.Incarnation, pending.checkoutIncarnation)
	f.srv.mutationReceipts.Range(func(key, _ any) bool {
		require.Equal(t, ticket, key, "only the shared batch receipt may be live")
		return true
	})
	requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
	requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
	requireWorktreeBatchFile(t, f.primary, "caller.go", "package repo\n\nfunc CallerOld() { Old() }\n", 0o640)
	requireNoPhysicalStages(t, f.worktree)
	return ticket
}

func requirePublishedBatchAdmission(t *testing.T, f *realCheckoutMutationFixture, ticket string) {
	t.Helper()
	var outcome mutationReindexOutcome
	require.Eventually(t, func() bool {
		var found bool
		outcome, found = f.srv.mutationReceiptState(ticket)
		return found && !outcome.Pending
	}, 20*time.Second, 10*time.Millisecond)
	require.NoError(t, outcome.Err)
	require.True(t, outcome.Reindexed)
	route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, graphview.RouteReady(route))
	require.EqualValues(t, route.DirtyGenerationID, outcome.AppliedGeneration)
	generation := f.store.AtGeneration(route.DirtyGenerationID)
	require.NotNil(t, generation.GetNode("repo/edit.go::BatchChanged"))
	require.NotNil(t, generation.GetNode("repo/caller.go::BatchCaller"))
}

// Reserve time for the routed refusal without opening the gate or waiting
// out the default tool deadline. A timeout is not a valid refusal.
func requireBatchAdmissionRefusal(t *testing.T, f *realCheckoutMutationFixture, cwd, shape string, args map[string]any, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(WithSessionCWD(WithSessionID(t.Context(), "admission-refusal"), cwd), mutationRouteWaitMargin)
	defer cancel()
	tool := f.srv.mcpServer.GetTool(shape)
	require.NotNil(t, tool)
	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = shape, args
	refused, err := tool.Handler(ctx, req)
	require.NoError(t, err)
	require.True(t, refused.IsError, "%+v", refused.Content)
	text := viewResultText(t, refused)
	require.Contains(t, text, reason)
	require.NotContains(t, text, "Native read/edit is allowed")
	requireNoAdmission(t, f)
}

func TestGraphRequiredTextBatchKeepsRoutedAuthority(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		t.Run(shape, func(t *testing.T) {
			f := publicAdmissionFixture(t, shape)
			open := freezePhysicalBatchRoute(t, f, "cold")
			attempts := countPhysicalBatchAdmissions(f)
			const id = "graph-required"
			request := func() map[string]any {
				args := admissionArgs(shape, worktreeBatchChanges("New"), id)
				args["require_complete"] = true
				return args
			}
			args := request()
			args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
			requireBatchAdmissionRefusal(t, f, f.worktree, shape, args, graphview.CodeViewBuilding)
			open()
			require.Eventually(t, func() bool {
				route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				return err == nil && found && graphview.RouteReady(route)
			}, 15*time.Second, 20*time.Millisecond)
			written := f.facade(t, f.worktree, shape, request())
			require.Equal(t, "committed", lifecycleResultPayload(t, written)["disk_status"])
			require.Zero(t, attempts.Load(), "neither graph-required request may take a physical lease")
			routed := requireRoutedBatchJournal(t, id)
			require.Positive(t, routed.CheckoutGeneration)
			require.Equal(t, f.checkoutID, routed.CheckoutID)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
		})
	}
}

func TestPhysicalBatchNeverAdmitsTextPrefix(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	defer freezePhysicalBatchRoute(t, f, "cold")()
	attempts := countPhysicalBatchAdmissions(f)
	changes := worktreeBatchChanges("New")
	symbol := map[string]any{"op": "edit_symbol", "id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func BatchChanged() {}"}
	move := map[string]any{"op": "move_file", "source": "repo/edit.go", "destination": "repo/moved.go", "expected_sha256": digestBatchBytes([]byte(primitiveWorktreeSource))}
	remove := map[string]any{"op": "delete_file", "path": "repo/edit.go", "expected_sha256": digestBatchBytes([]byte(primitiveWorktreeSource))}
	for _, tc := range []struct {
		name  string
		edits []any
	}{
		{"symbol", []any{symbol}},
		{"symbol_last", []any{changes[1], symbol}},
		{"move_last", []any{changes[1], move}},
		{"delete_last", []any{changes[1], remove}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := worktreeBatchArgs(tc.edits, tc.name)
			args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
			requireBatchAdmissionRefusal(t, f, f.primary, "edit", args, graphview.CodeViewBuilding)
			require.Zero(t, attempts.Load())
			require.NoFileExists(t, filepath.Join(f.worktree, "moved.go"))
		})
	}
}

func TestPhysicalBatchPinsUnpublishedHeadAndPreservesSibling(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	// Activation can refresh the Git index even with graph builds gated.
	// Make the unrelated commit between coordinators, while the route is frozen.
	require.NoError(t, f.srv.lifecycle.Close())
	before, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "unrelated.txt"), []byte("unrelated commit\n"), 0o644))
	checkoutMutationGit(t, f.worktree, "add", "unrelated.txt")
	checkoutMutationGit(t, f.worktree, "commit", "-m", "unrelated commit")
	open := startGatedPhysicalBatchRoute(t, f, "active")
	const sibling = "package repo\n\nfunc SiblingSave() {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "sibling.go"), []byte(sibling), 0o600))
	route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, before, route, "the route did not catch up before admission")
	const id = "unpublished-head"
	written := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id))
	ticket := requirePendingBatchAdmission(t, f, written, id, before.DirtyGenerationID)
	requireWorktreeBatchFile(t, f.worktree, "sibling.go", sibling, 0o600)
	open()
	requirePublishedBatchAdmission(t, f, ticket)
	requireWorktreeBatchFile(t, f.worktree, "sibling.go", sibling, 0o600)
}

func TestPhysicalBatchSelectorRefusals(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	primary, found, err := graphview.RegisteredCheckoutForPath(t.Context(), f.store.Catalog(), f.primary)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.CheckoutModeDedicated, primary.EffectiveMode)
	for _, tc := range []struct {
		kind, value, reason string
	}{
		{"git_ref", "refs/heads/main", graphview.CodeViewReadOnly},
		{"commit", checkoutMutationGit(t, f.primary, "rev-parse", "HEAD"), graphview.CodeViewReadOnly},
		{"worktree", primary.CheckoutID, graphview.CodeCapabilityUnavailable},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			args := worktreeBatchArgs(worktreeBatchChanges("New"), "refused-"+tc.kind)
			if tc.kind == "worktree" {
				args["view"] = map[string]any{"kind": tc.kind, "checkout_id": tc.value}
			} else {
				ref := &refStack{lifecycle: f.srv.lifecycle, graphID: indexer.GraphIDFor("repo")}
				ref.awaitRefViewReady(t, graphview.SelectorKind(tc.kind), tc.value)
				args["view"] = map[string]any{"kind": tc.kind, "value": tc.value, "graph_id": ref.graphID}
			}
			requireBatchAdmissionRefusal(t, f, f.worktree, "edit", args, tc.reason)
		})
	}
	t.Run("other_workspace", func(t *testing.T) {
		other := writeViewRepo(t, filepath.Join(filepath.Dir(f.primary), "other"), "other-workspace", map[string]string{"other.go": "package other\n"})
		checkoutMutationGit(t, other, "init", "--initial-branch=main")
		checkoutMutationGit(t, other, "add", "-A")
		checkoutMutationGit(t, other, "commit", "-m", "other workspace")
		registered, err := f.srv.lifecycle.Register(t.Context(), config.RepoEntry{Path: other, Name: "other"}, indexer.TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, registered.CatalogErr)
		args := worktreeBatchArgs(worktreeBatchChanges("New"), "outside-scope")
		args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
		requireBatchAdmissionRefusal(t, f, other, "edit", args, graphview.CodeSelectorOutOfScope)
	})
}

func TestPhysicalBatchRefusesChangedAuthority(t *testing.T) {
	for _, kind := range []string{"unsaved", "retired", "unavailable", "replaced_root", "no_coordinator"} {
		t.Run(kind, func(t *testing.T) {
			f := publicAdmissionFixture(t, "edit")
			freezePhysicalBatchRoute(t, f, "active")
			catalog := f.store.Catalog()
			want := graphview.CodeViewReadOnly
			switch kind {
			case "unsaved":
				mgr := daemon.NewOverlayManager(time.Minute)
				require.NoError(t, mgr.RegisterWithID("admission-refusal", "checkout-mutations"))
				require.NoError(t, mgr.Push("admission-refusal", daemon.OverlayFile{
					Path:    filepath.Join(f.worktree, "caller.go"),
					Content: "package repo\nfunc UnsavedCaller() {}\n",
				}, nil))
				f.srv.SetOverlayManager(mgr)
			case "retired":
				require.NoError(t, catalog.UpsertCheckoutRoute(t.Context(), store_sqlite.CheckoutRoute{
					CheckoutID: f.checkoutID, GraphID: indexer.GraphIDFor("repo"), State: store_sqlite.RouteRetired,
				}))
				want = graphview.CodeViewBuilding
			case "unavailable":
				checkout, found, err := catalog.GetCheckout(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)
				checkout.State = store_sqlite.CheckoutStateRemovalGrace
				require.NoError(t, catalog.UpsertCheckout(t.Context(), checkout))
				want = graphview.CodeCheckoutInaccessible
			case "replaced_root":
				replaceBatchCheckoutRoot(t, f)
			case "no_coordinator":
				lifecycle := f.srv.lifecycle
				f.srv.lifecycle = nil
				defer func() { f.srv.lifecycle = lifecycle }()
				want = "coordinator"
			}
			for _, preview := range []bool{false, true} {
				if preview && kind == "no_coordinator" {
					continue // a preview does not require a mutation coordinator
				}
				args := worktreeBatchArgs(worktreeBatchChanges("New"), "changed-"+kind)
				args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
				args["dry_run"] = preview
				requireBatchAdmissionRefusal(t, f, f.primary, "edit", args, want)
			}
		})
	}
}

func TestPhysicalBatchRechecksGuardsAfterPreview(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	defer freezePhysicalBatchRoute(t, f, "pending")()
	const id = "preview-drift"
	args := worktreeBatchArgs(worktreeBatchChanges("New"), id)
	args["dry_run"] = true
	preview := f.facade(t, f.worktree, "edit", args)
	require.EqualValues(t, 0, lifecycleResultPayload(t, preview)["conflicts"])
	requireNoAdmission(t, f)
	const saved = "package repo\n\nfunc Saved() {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "edit.go"), []byte(saved), 0o600))
	result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id))
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, "aborted", payload["status"])
	require.Equal(t, "unchanged", payload["disk_status"])
	require.Contains(t, payload["error"], "old_string not found")
	requireNoBatchTickets(t, f)
	requireWorktreeBatchFile(t, f.worktree, "edit.go", saved, 0o600)
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
}

func TestPhysicalBatchDoesNotInferCheckoutFromAbsolutePath(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	defer freezePhysicalBatchRoute(t, f, "cold")()
	changes := worktreeBatchChanges("New")
	changes[0].(map[string]any)["path"] = filepath.Join(f.worktree, "edit.go")
	changes[1].(map[string]any)["path"] = filepath.Join(f.worktree, "caller.go")
	const id = "no-implicit-checkout"
	result := f.facade(t, f.primary, "edit", worktreeBatchArgs(changes, id))
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, "aborted", payload["status"])
	require.Equal(t, "unchanged", payload["disk_status"])
	require.Contains(t, payload["error"], "outside every indexed repository root")
	require.Empty(t, requireRoutedBatchJournal(t, id).CheckoutID)
	requireWorktreeBatchOriginals(t, f)
	requireNoBatchTickets(t, f)
}

// Checkout authority is proven again before every rename. Once it is gone the
// batch may neither install the next file nor restore the ones before it.
func TestPhysicalBatchAuthorityChangeDuringInstall(t *testing.T) {
	for _, kind := range []string{"branch", "removed"} {
		t.Run(kind, func(t *testing.T) {
			f := publicAdmissionFixture(t, "edit")
			defer freezePhysicalBatchRoute(t, f, "cold")()
			f.srv.ToolCallTimeout = -1 // keep the hook on the test's goroutine
			var installs []string
			f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
				if step != "before_replace" {
					return
				}
				installs = append(installs, filepath.Base(path))
				if len(installs) != 2 {
					return
				}
				if kind == "branch" {
					checkoutMutationGit(t, f.worktree, "switch", "-c", "other")
					return
				}
				checkout, found, err := f.store.Catalog().GetCheckout(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)
				checkout.State = store_sqlite.CheckoutStateRemovalGrace
				require.NoError(t, f.store.Catalog().UpsertCheckout(t.Context(), checkout))
			}}
			const id = "authority-change"
			payload := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id)))
			require.Equal(t, []string{"caller.go", "edit.go"}, installs)
			require.Equal(t, "recovery_conflict", payload["status"], "%+v", payload)
			require.Equal(t, "conflict", payload["disk_status"])
			require.Equal(t, "not_started", payload["graph_status"])
			require.Contains(t, payload["error"], "checkout proof does not match")
			files := payload["files"].([]any)
			require.Equal(t, "new", files[0].(map[string]any)["on_disk"])
			require.Equal(t, "original", files[1].(map[string]any)["on_disk"])
			require.Equal(t, "applied", payload["results"].([]any)[0].(map[string]any)["status"])
			requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireWorktreeBatchFile(t, f.primary, "caller.go", "package repo\n\nfunc CallerOld() { Old() }\n", 0o640)
			requireNoBatchTickets(t, f)
		})
	}
}

// The acknowledgement covers disk only. While no graph exists yet, a file read
// serves the new bytes and a symbol read never passes off primary as exact.
func TestPhysicalBatchReadBackBeforeFirstGraph(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	defer freezePhysicalBatchRoute(t, f, "cold")()
	const id = "read-back"
	written := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id))
	requirePendingBatchAdmission(t, f, written, id, 0)
	for name, content := range map[string]string{
		"edit.go":   "package repo\n\nfunc BatchChanged() {}\n",
		"caller.go": "package repo\n\nfunc BatchCaller() { BatchChanged() }\n",
	} {
		read := f.facade(t, f.worktree, "read", map[string]any{"operation": "file", "target": map[string]any{"file": "repo/" + name}})
		require.False(t, read.IsError, viewResultText(t, read))
		require.Equal(t, content, lifecycleResultPayload(t, read)["content"])
		freshness := resultFreshness(t, read)
		require.Equal(t, true, freshness["exact"])
		require.Equal(t, "worktree:"+f.checkoutID, freshness["actual_view"])
		require.Equal(t, "pending", freshness["graph_freshness"])
	}
	source := func(symbol string, exact bool) *mcplib.CallToolResult {
		return f.facade(t, f.worktree, "read", map[string]any{
			"operation": "source", "target": map[string]any{"symbol": symbol}, "require_exact": exact,
		})
	}
	fallback := source("repo/edit.go::Old", false)
	require.False(t, fallback.IsError, viewResultText(t, fallback))
	freshness := resultFreshness(t, fallback)
	require.Equal(t, false, freshness["exact"])
	require.Equal(t, "base", freshness["actual_view"])
	require.Equal(t, graphview.CodeViewBuilding, freshness["fallback_reason"])
	require.True(t, source("repo/edit.go::BatchChanged", false).IsError)
	refused := source("repo/edit.go::Old", true)
	require.True(t, refused.IsError)
	require.Contains(t, viewResultText(t, refused), graphview.CodeViewBuilding)
}

// A request still queued for the checkout when its deadline answers must not
// run later. Only then may its caller trust a "not found" status.
func TestPhysicalBatchDeadlineWhileQueued(t *testing.T) {
	f := publicAdmissionFixture(t, "edit")
	defer freezePhysicalBatchRoute(t, f, "cold")()
	ctx, control := physicalBatchSelection(t, f)
	held, err := f.srv.lifecycle.BeginCheckoutPhysicalBatch(ctx, f.checkoutID, f.worktree, control.Checkout.Incarnation)
	require.NoError(t, err)
	release := sync.OnceFunc(held.Close)
	defer release()
	attempts := countPhysicalBatchAdmissions(f)
	before := AbandonedToolCalls()
	const id = "queued"
	f.srv.ToolCallTimeout = time.Second
	expired := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), id))
	require.True(t, expired.IsError)
	require.Contains(t, viewResultText(t, expired), "the batch outcome is unknown")
	require.EqualValues(t, 1, attempts.Load(), "the request never queued for the checkout")
	f.srv.ToolCallTimeout = time.Minute
	status := f.facade(t, f.worktree, "edit", map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": id, "status_only": true},
	})
	require.True(t, status.IsError)
	require.Contains(t, viewResultText(t, status), "no admission recorded")
	release()
	require.Eventually(t, func() bool { return AbandonedToolCalls() <= before }, 10*time.Second, time.Millisecond)
	requireNoAdmission(t, f)
}
