//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/agents"
)

func TestPhysicalBatchPublishesChainedSymbolicHead(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	branch := checkoutMutationGit(t, f.worktree, "symbolic-ref", "HEAD")
	checkoutMutationGit(t, f.worktree, "symbolic-ref", "refs/heads/alias", branch)
	checkoutMutationGit(t, f.worktree, "symbolic-ref", "HEAD", "refs/heads/alias")
	result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID))
	payload := awaitWorktreeBatch(t, f, f.worktree, f.worktree, result)
	require.Equal(t, "committed", payload["disk_status"])
	requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
}

func TestPhysicalBatchChecksEntireSetBeforeWriting(t *testing.T) {
	for _, at := range []string{"prepared", "after_prepare", "authorized"} {
		t.Run(at, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "active")()
			f.srv.ToolCallTimeout = -1 // execute the injection on this test goroutine
			// The transaction installs caller.go before edit.go. Altering the
			// last file must stop the first rename, not trigger a late rollback.
			var effects []string
			f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
				if step == at {
					require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "edit.go"), []byte("user save"), 0o600))
				}
				if step == "replaced" || step == "restored" {
					effects = append(effects, path)
				}
			}}
			result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID))
			payload := lifecycleResultPayload(t, result)
			if at == "authorized" {
				require.Equal(t, "recovery_conflict", payload["status"])
				require.Equal(t, "conflict", payload["disk_status"])
			} else {
				require.Equal(t, "aborted", payload["status"])
				require.Equal(t, "unchanged", payload["disk_status"])
			}
			require.Equal(t, "not_started", payload["graph_status"])
			require.Empty(t, effects)
			requireNoPhysicalStages(t, f.worktree)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", "user save", 0o600)
			requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
			if at == "prepared" {
				route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				require.NoError(t, err)
				require.True(t, found)
				require.Positive(t, route.DirtyGenerationID)
			}
		})
	}
}

func TestPhysicalBatchRechecksSiblingGitProtection(t *testing.T) {
	for _, at := range []string{"staged", "authorized"} {
		t.Run(at, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "active")()
			f.srv.ToolCallTimeout = -1
			var filled, replaced []string
			f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
				switch step {
				case "staged":
					filled = append(filled, filepath.Base(path))
				case "replaced":
					replaced = append(replaced, path)
				}
				if step == at && (step != "staged" || len(filled) == 1) {
					// Both files have the same parent and config. Only the
					// second leaf becomes protected, never caller.go.
					checkoutMutationGit(t, f.worktree, "config", "core.hooksPath", "edit.go")
				}
			}}
			result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID))
			payload := lifecycleResultPayload(t, result)
			require.Empty(t, replaced, "refuse the entire set before the first rename")
			if at == "staged" {
				require.Equal(t, []string{"caller.go"}, filled, "the second reservation must not receive payload bytes")
				require.Equal(t, "aborted", payload["status"])
				require.Equal(t, "unchanged", payload["disk_status"])
			} else {
				require.Equal(t, "recovery_conflict", payload["status"])
			}
			requireWorktreeBatchOriginals(t, f)
		})
	}
}

func TestPhysicalBatchRechecksGitProtectionBeforeFillAndAuthorization(t *testing.T) {
	for _, at := range []string{"reserved", "prepared", "after_prepare", "authorized"} {
		t.Run(at, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "active")()
			f.srv.ToolCallTimeout = -1
			// Only the last target becomes protected. A check at its rename
			// would be too late to leave caller.go untouched.
			dir := filepath.Join(f.worktree, "z")
			require.NoError(t, os.Mkdir(dir, 0o755))
			const original = "package repo\n\nfunc New() {}\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "edit.go"), []byte(original), 0o600))
			changes := worktreeBatchChanges("New")
			changes[0].(map[string]any)["path"] = "repo/z/edit.go"
			var protected, replaced bool
			f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
				if step == at {
					checkoutMutationGit(t, f.worktree, "config", "core.hooksPath", "z")
					protected = true
				}
				if step == "replaced" {
					replaced = true
				}
			}}
			result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, physicalTestID))
			payload := lifecycleResultPayload(t, result)
			require.True(t, protected)
			require.False(t, replaced, "replaced a target before refusing the batch")
			if at == "authorized" {
				require.Equal(t, "recovery_conflict", payload["status"])
			} else {
				require.Equal(t, "aborted", payload["status"])
				require.Equal(t, "unchanged", payload["disk_status"])
			}
			requireWorktreeBatchOriginals(t, f)
			requireWorktreeBatchFile(t, dir, "edit.go", original, 0o600)
			if at == "reserved" {
				// Cleanup cannot remove a stage inside the protected directory.
				// No batch bytes may have been written into the reservation.
				for _, name := range physicalStageNames(t, dir) {
					data, err := os.ReadFile(filepath.Join(dir, name))
					require.NoError(t, err)
					require.Empty(t, data)
				}
			}
		})
	}
}

func TestPhysicalBatchRefusesUnownedAfterImage(t *testing.T) {
	for _, tc := range []string{"before_authorization", "same_inode", "replacement", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "cold")()
			changes := worktreeBatchChanges("New")
			if tc == "cancelled" {
				ctx, _ := physicalBatchSelection(t, f)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				failed := false
				f.srv.batchDurabilityOverride = &batchDurabilityOps{
					physicalStep: func(step, _ string) {
						if step == "authorized" {
							cancel()
						}
					},
					writeFile: func(path string, data []byte, mode os.FileMode) error {
						if path == batchManifestPath(physicalTestID) && ctx.Err() != nil {
							failed = true
							return errors.New("abort manifest unavailable")
						}
						return durableAtomicWriteFile(path, data, mode)
					},
				}
				result := runPhysicalChanges(t, f, ctx, changes)
				require.True(t, failed)
				require.NotEqual(t, "committed", result.Status)
				requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
			} else {
				step := "authorized"
				if tc == "before_authorization" {
					step = "after_prepare"
				}
				interruptPhysicalBatch(t, f, changes, step, 1)
			}
			name := filepath.Join(f.worktree, "caller.go")
			const external = "package repo\n\nfunc BatchCaller() { BatchChanged() }\n"
			if tc == "replacement" {
				require.NoError(t, agents.AtomicWriteFile(name, []byte(external), 0o640))
			} else {
				require.NoError(t, os.WriteFile(name, []byte(external), 0o640))
			}
			fresh := restartPhysicalBatch(t, f)
			fresh.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
				if step == "restored" || step == "replaced" {
					t.Errorf("unowned save was mutated: %s", step)
				}
			}}
			reply := replayPhysicalChanges(t, fresh, changes, "v2")
			backup := filepath.Join(batchTransactionDir(physicalTestID), "before-0000.bin")
			if tc == "before_authorization" {
				require.Equal(t, "aborted", reply["status"], "%+v", reply)
				require.Equal(t, "unchanged", reply["disk_status"])
				require.NoFileExists(t, backup)
			} else {
				require.Equal(t, "recovery_conflict", reply["status"], "%+v", reply)
				require.FileExists(t, backup)
			}
			require.Equal(t, "not_started", reply["graph_status"])
			requireWorktreeBatchFile(t, f.worktree, "caller.go", external, 0o640)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireNoPhysicalStages(t, f.worktree)
		})
	}
}

func TestPhysicalBatchCommitPersistencePrecedesSuccess(t *testing.T) {
	for _, failure := range []string{"manifest", "sync"} {
		t.Run(failure, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			open := freezePhysicalBatchRoute(t, f, "active")
			defer open()
			ctx, _ := physicalBatchSelection(t, f)
			changes := worktreeBatchChanges("New")
			var committing, failed bool
			f.srv.batchDurabilityOverride = &batchDurabilityOps{
				writeFile: func(path string, data []byte, mode os.FileMode) error {
					if path == batchManifestPath(physicalTestID) {
						var envelope struct{ Receipt batchTransactionReceipt }
						require.NoError(t, json.Unmarshal(data, &envelope))
						if envelope.Receipt.Status == "committed" {
							committing = true
							// Even a waiter arriving inside the durable write must not
							// observe the tentative disk decision as committed.
							status, err := f.srv.batchTransactionStatus(ctx, physicalTestID)
							require.NoError(t, err)
							require.NotEqual(t, "committed", status.DiskStatus)
							if failure == "manifest" {
								failed = true
								return errors.New("committed manifest unavailable")
							}
						}
					}
					return durableAtomicWriteFile(path, data, mode)
				},
				syncDirectory: func(dir string) error {
					if committing && failure == "sync" && dir == batchTransactionDir(physicalTestID) {
						failed = true
						return errors.New("manifest sync unavailable")
					}
					return syncBatchDirectory(dir)
				},
			}
			result := runPhysicalChanges(t, f, ctx, changes)
			require.True(t, failed)
			require.Equal(t, "unknown", result.DiskStatus, "%+v", result)
			for _, file := range result.Files {
				require.Empty(t, file.ReindexReceipt)
				require.FileExists(t, filepath.Join(batchTransactionDir(physicalTestID), file.Backup))
			}
			requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			owner := f
			if failure == "manifest" {
				owner = restartPhysicalBatch(t, f)
			}
			owner.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
				if step == "replaced" || step == "restored" {
					t.Errorf("repeat execution during persistence retry: %s", step)
				}
			}}
			reply := replayPhysicalChanges(t, owner, changes, "v1")
			require.Equal(t, "committed", reply["disk_status"], "%+v", reply)
			// A later edit to B must not turn a durable commit into a rollback of A.
			require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "edit.go"), []byte(primitiveWorktreeSource), 0o600))
			fresh := restartPhysicalBatch(t, owner)
			replayed := replayPhysicalChanges(t, fresh, changes, "v2")
			require.Equal(t, "committed", replayed["disk_status"])
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
		})
	}
}

func TestPhysicalBatchRefusesDriftBeforeRestore(t *testing.T) {
	for _, at := range []string{"before_replay", "before_restore", "permissions", "backup"} {
		t.Run(at, func(t *testing.T) {
			if at == "permissions" && runtime.GOOS == "windows" {
				t.Skip("Windows has no per-group read permission bit")
			}
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "withdrawn")()
			changes := worktreeBatchChanges("New")
			journal := interruptPhysicalBatch(t, f, changes, "replaced", 1)
			fresh := restartPhysicalBatch(t, f)
			first := journal.Files[0]
			want := "package repo\n\nfunc BatchCaller() { BatchChanged() }\n"
			mode := os.FileMode(0o640)
			switch at {
			case "permissions":
				mode = 0o600
				require.NoError(t, os.Chmod(first.Path, mode))
			case "backup":
				require.NoError(t, os.WriteFile(filepath.Join(batchTransactionDir(physicalTestID), first.Backup), []byte("broken"), 0o600))
			case "before_replay":
				want = "foreign save"
				require.NoError(t, os.WriteFile(first.Path, []byte(want), mode))
			case "before_restore":
				want = "late save"
				fresh.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
					if step == "before_restore" {
						require.NoError(t, os.WriteFile(path, []byte(want), mode))
					}
				}}
			}
			reply := replayPhysicalChanges(t, fresh, changes, "v2")
			require.Equal(t, "recovery_conflict", reply["status"], "%+v", reply)
			requireWorktreeBatchFile(t, f.worktree, "caller.go", want, mode)
			require.FileExists(t, filepath.Join(batchTransactionDir(physicalTestID), first.Backup))
		})
	}
}
