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
	ctx, _ := physicalBatchSelection(t, f)
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(at, _ string) {
		if at == step {
			occurrence--
			if occurrence == 0 {
				panic(step)
			}
		}
	}}
	require.PanicsWithValue(t, step, func() { runPhysicalChanges(t, f, ctx, changes) })
	journal, found, err := readBatchManifest(physicalTestID)
	require.NoError(t, err)
	require.True(t, found)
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
			edits, err := parseBatchEdits(changes)
			require.NoError(t, err)
			ctx, _ := physicalBatchSelection(t, first)
			require.PanicsWithValue(t, stop.step, func() {
				_, _ = first.srv.runBatchTransaction(ctx, edits, physicalTestID)
			})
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
