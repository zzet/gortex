//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/query"
)

const physicalTestID = "physical-restart"

// Reload through the public continuation handler with no in-memory state,
// projections or ticket references from the interrupted server.
func restartPhysicalBatch(t *testing.T, f *realCheckoutMutationFixture) *realCheckoutMutationFixture {
	t.Helper()
	s := NewServer(query.NewEngine(f.store), f.store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: f.srv.multiIndexer, ConfigManager: f.srv.configManager,
	})
	s.SetMaterializer(f.srv.materializer)
	s.lifecycle = f.srv.lifecycle
	t.Cleanup(func() { s.DrainBackground() })
	fresh := *f
	fresh.srv = s
	return &fresh
}

func runPhysicalChanges(t *testing.T, f *realCheckoutMutationFixture, ctx context.Context, changes []any) batchTransactionReceipt {
	t.Helper()
	edits, err := parseBatchEdits(changes)
	require.NoError(t, err)
	ctx, release := physicalBatchContext(t, f, ctx)
	defer release()
	result, err := f.srv.runBatchTransaction(ctx, edits, physicalTestID)
	require.NoError(t, err)
	return result
}

func interruptPhysicalBatch(t *testing.T, f *realCheckoutMutationFixture, changes []any, step string, occurrence int) batchTransactionReceipt {
	t.Helper()
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(at, _ string) {
		if at == step {
			occurrence--
			if occurrence == 0 {
				panic("interrupt at " + step)
			}
		}
	}}
	// The registered handler catches the injected panic. Check the exact cut,
	// not just a tool error: a route refusal must not satisfy a crash test.
	result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, physicalTestID))
	require.True(t, result.IsError)
	require.Contains(t, viewResultText(t, result), "interrupt at "+step)
	journal, physical, found, err := readBatchJournal(physicalTestID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, physical)
	return journal
}

func replayPhysicalChanges(t *testing.T, f *realCheckoutMutationFixture, changes []any, evidence string) map[string]any {
	t.Helper()
	args := worktreeBatchArgs(changes, physicalTestID)
	args["commit_evidence"] = evidence
	result := f.facade(t, f.worktree, "edit", args)
	require.NotContains(t, result.Meta.AdditionalFields, batchHandoffMeta)
	payload := lifecycleResultPayload(t, result)
	require.EqualValues(t, 1, payload["version"])
	for _, key := range []string{"phase", "authority", "entries", "proof", "reservations"} {
		require.NotContains(t, payload, key)
	}
	return payload
}

func TestPhysicalBatchRestartMatrix(t *testing.T) {
	for _, route := range []string{"cold", "active", "withdrawn"} {
		for _, tc := range []struct {
			step, name string
			occurrence int
			wantDisk   string
		}{
			{"prepared", "before_prepare", 1, "unchanged"},
			{"after_prepare", "before_authorization", 1, "unchanged"},
			{"authorized", "before_rename", 1, "unchanged"},
			{"replaced", "partial", 1, "rolled_back"},
			{"replaced", "all_installed", 2, "committed"},
			{"committed", "publication_only", 1, "committed"},
		} {
			if route == "withdrawn" && tc.name != "partial" {
				continue
			}
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				f := newWorktreeBatchFixture(t)
				open := freezePhysicalBatchRoute(t, f, route)
				defer open()
				changes := worktreeBatchChanges("New")
				interrupted := interruptPhysicalBatch(t, f, changes, tc.step, tc.occurrence)
				require.Equal(t, route == "active", interrupted.CheckoutGeneration > 0)
				fresh := restartPhysicalBatch(t, f)
				var writes, restores int
				fresh.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
					switch step {
					case "replaced":
						writes++
					case "restored":
						restores++
					}
				}}
				status := worktreeBatchStatus(t, fresh, f.worktree, f.worktree, physicalTestID)
				if tc.step == "committed" {
					require.Equal(t, "committed", status["disk_status"])
				} else {
					require.Equal(t, "unknown", status["disk_status"])
				}
				require.Zero(t, restores, "status must not initiate rollback")
				require.Zero(t, writes)
				var ticket string
				for _, evidence := range []string{"v1", "v2"} {
					reply := replayPhysicalChanges(t, fresh, changes, evidence)
					require.Equal(t, tc.wantDisk, reply["disk_status"], "%+v", reply)
					persisted, found, err := readBatchManifest(physicalTestID)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, tc.wantDisk, persisted.DiskStatus)
					if tc.wantDisk == "committed" {
						require.Equal(t, "committed", reply["status"])
						require.Equal(t, "pending", reply["graph_status"])
						if ticket == "" {
							ticket = persisted.Files[0].ReindexReceipt
							require.NotEmpty(t, ticket)
						}
					} else {
						require.Equal(t, "aborted", reply["status"])
						require.Equal(t, "not_started", reply["graph_status"])
					}
					for _, file := range persisted.Files {
						require.Equal(t, ticket, file.ReindexReceipt)
					}
				}
				require.Zero(t, writes, "replay may never complete forward replacements")
				requireNoPhysicalStages(t, f.worktree)
				if tc.wantDisk == "rolled_back" {
					require.Equal(t, 1, restores)
				} else {
					require.Zero(t, restores)
				}
				if tc.wantDisk == "committed" {
					requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
					requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
				} else {
					requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
					requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
				}
				requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
				requireWorktreeBatchFile(t, f.primary, "caller.go", "package repo\n\nfunc CallerOld() { Old() }\n", 0o640)
				open()
				if tc.wantDisk == "committed" {
					require.Eventually(t, func() bool {
						return worktreeBatchStatus(t, fresh, f.worktree, f.worktree, physicalTestID)["graph_status"] == "fresh"
					}, 15*time.Second, 20*time.Millisecond)
				}
			})
		}
	}
}

// A real batch ticket can disappear with its server. The first status call
// must not recreate it or borrow a live file projection from the old server.
func TestPhysicalBatchPublicTicketRecovery(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	open := freezePhysicalBatchRoute(t, f, "cold")
	defer open()
	t.Setenv("GORTEX_TOOLS", "full")
	legacy := restartPhysicalBatch(t, f)
	legacy.srv.editAckMode = config.EditAckFull
	changes := worktreeBatchChanges("New")
	result := legacy.facade(t, f.worktree, "batch_edit", map[string]any{
		"edits": changes, "transaction_id": physicalTestID, "commit_evidence": "v2",
	})
	ack := lifecycleResultPayload(t, result)
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, "pending", ack["graph_status"])
	require.NotNil(t, result.Meta)
	require.Contains(t, result.Meta.AdditionalFields, batchHandoffMeta)
	checkViews := func(payload map[string]any, exact bool) {
		t.Helper()
		views := payload["file_views"].([]any)
		require.Len(t, views, 2)
		for _, raw := range views {
			file := raw.(map[string]any)
			data, err := os.ReadFile(file["path"].(string))
			require.NoError(t, err)
			require.Equal(t, digestBatchBytes(data), file["content_sha256"])
			require.Equal(t, exact, file["readback_exact"], "%+v", file)
		}
	}
	checkViews(ack, true)
	legacy.srv.DrainBackground()

	t.Setenv("GORTEX_TOOLS", "facade-v1")
	fresh := restartPhysicalBatch(t, f)
	fresh.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "before_replace" || step == "before_restore" {
			t.Errorf("publication replay attempted a source write: %s", step)
		}
	}}
	lookup := map[string]any{"operation": "receipt", "options": map[string]any{"transaction_id": physicalTestID}}
	status := lifecycleResultPayload(t, fresh.facade(t, f.worktree, "change", lookup))
	require.Equal(t, "committed", status["disk_status"])
	require.Equal(t, "untracked", status["graph_status"])
	checkViews(status, false)
	_, registered := fresh.srv.batchTransactions.Load(physicalTestID)
	require.False(t, registered, "status acquired transaction ownership")

	fresh.srv.lifecycle = nil
	unavailable := replayPhysicalChanges(t, fresh, changes, "v2")
	require.Equal(t, "committed", unavailable["disk_status"])
	require.Contains(t, unavailable["error"], "coordinator")
	fresh.srv.lifecycle = f.srv.lifecycle
	resumed := replayPhysicalChanges(t, fresh, changes, "v2")
	require.Equal(t, "pending", resumed["graph_status"])
	checkViews(resumed, false)
	files := resumed["files"].([]any)
	require.Len(t, files, 2)
	ticket := files[0].(map[string]any)["reindex_receipt"]
	require.NotEmpty(t, ticket)
	require.Equal(t, ticket, files[1].(map[string]any)["reindex_receipt"])
	require.NotEqual(t, ack["files"].([]any)[0].(map[string]any)["reindex_receipt"], ticket)
	open()
	require.Eventually(t, func() bool {
		return worktreeBatchStatus(t, fresh, f.worktree, f.worktree, physicalTestID)["graph_status"] == "fresh"
	}, 15*time.Second, 20*time.Millisecond)
	requireWorktreeBatchGraph(t, fresh, f.worktree, f.worktree, "repo/edit.go::BatchChanged", "repo/caller.go::BatchCaller")
}

func TestPhysicalBatchPublicPublicationFence(t *testing.T) {
	for _, change := range []string{"unrelated", "member", "head"} {
		t.Run(change, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			open := freezePhysicalBatchRoute(t, f, "active")
			defer open()
			changes := worktreeBatchChanges("New")
			// These files have no Go declarations, but they are members of
			// the same disk transaction and the same publication proof.
			for i := range 8 {
				name := fmt.Sprintf("notes%d.txt", i)
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, name), []byte("before"), 0o600))
				changes = append(changes, map[string]any{"path": "repo/" + name, "old_string": "before", "new_string": "after"})
			}
			args := map[string]any{"operation": "batch", "changes": changes}
			ack := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", args))
			id := ack["transaction_id"].(string)
			require.NotEmpty(t, id)
			require.Equal(t, "committed", ack["disk_status"])
			require.Equal(t, "pending", ack["graph_status"])
			files := ack["files"].([]any)
			require.Len(t, files, len(changes))
			ticket := files[0].(map[string]any)["reindex_receipt"]
			require.NotEmpty(t, ticket)
			for _, file := range files {
				require.Equal(t, ticket, file.(map[string]any)["reindex_receipt"])
			}
			want := "failed"
			switch change {
			case "unrelated":
				want = "fresh"
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "other.go"), []byte("package repo\n"), 0o600))
			case "member":
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "notes7.txt"), []byte("editor"), 0o600))
			case "head":
				checkoutMutationGit(t, f.worktree, "commit", "--allow-empty", "-m", "advance HEAD")
			}
			open()
			var status map[string]any
			require.Eventually(t, func() bool {
				status = worktreeBatchStatus(t, f, f.worktree, f.worktree, id)
				return status["graph_status"] != "pending"
			}, 15*time.Second, 20*time.Millisecond)
			require.Equal(t, want, status["graph_status"], "%+v", status)
			require.Equal(t, "committed", status["disk_status"])
			if change == "unrelated" {
				requireWorktreeBatchFile(t, f.worktree, "other.go", "package repo\n", 0o600)
			}
			for i := range 8 {
				content := "after"
				if change == "member" && i == 7 {
					content = "editor"
				}
				requireWorktreeBatchFile(t, f.worktree, fmt.Sprintf("notes%d.txt", i), content, 0o600)
			}
			requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
			requireNoPhysicalStages(t, f.worktree)
		})
	}
}

func TestPhysicalBatchInterruptedRollbackSyncsAllDirectories(t *testing.T) {
	for _, stop := range []struct {
		step  string
		after int
	}{
		{"rollback_authorized", 0}, {"restored", 1}, {"restored", 2},
	} {
		t.Run(fmt.Sprintf("%s_%d", stop.step, stop.after), func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "cold")()
			var dirs []string
			var changes []any
			for _, name := range []string{"a", "b", "c"} {
				dir := filepath.Join(f.worktree, name)
				dirs = append(dirs, dir)
				require.NoError(t, os.Mkdir(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "item.txt"), []byte("old"), 0o600))
				changes = append(changes, map[string]any{"op": "edit_file", "path": "repo/" + name + "/item.txt", "old_string": "old", "new_string": "new"})
			}
			journal := interruptPhysicalBatch(t, f, changes, "replaced", 2)
			first := restartPhysicalBatch(t, f)
			var restored []string
			first.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
				if step == "restored" {
					restored = append(restored, filepath.Dir(path))
				}
				if step == stop.step && len(restored) == stop.after {
					panic(stop.step)
				}
			}}
			interrupted := first.facade(t, first.worktree, "edit", worktreeBatchArgs(changes, physicalTestID))
			require.True(t, interrupted.IsError)
			require.Contains(t, viewResultText(t, interrupted), stop.step)
			for _, file := range journal.Files {
				_, err := readBatchBackup(journal, file)
				require.NoError(t, err)
			}
			second := restartPhysicalBatch(t, f)
			synced := make(map[string]bool)
			second.srv.batchDurabilityOverride = &batchDurabilityOps{
				physicalStep: func(step, path string) {
					if step == "restored" {
						restored = append(restored, filepath.Dir(path))
					}
				},
				syncDirectory: func(dir string) error {
					synced[dir] = true
					return syncBatchDirectory(dir)
				},
				writeFile: func(path string, data []byte, mode os.FileMode) error {
					if path == batchManifestPath(physicalTestID) && bytes.Contains(data, []byte("rolled_back")) {
						for _, dir := range dirs {
							require.True(t, synced[dir], "rollback terminalized before syncing %s", dir)
						}
					}
					return durableAtomicWriteFile(path, data, mode)
				},
			}
			result := replayPhysicalChanges(t, second, changes, "v2")
			require.Equal(t, "rolled_back", result["disk_status"], "%+v", result)
			require.Equal(t, []string{dirs[1], dirs[0]}, restored)
			for _, dir := range dirs {
				require.True(t, synced[dir])
				requireWorktreeBatchFile(t, dir, "item.txt", "old", 0o600)
				requireNoPhysicalStages(t, dir)
			}
			for _, file := range journal.Files {
				require.NoFileExists(t, filepath.Join(batchTransactionDir(physicalTestID), file.Backup))
			}
		})
	}
}
