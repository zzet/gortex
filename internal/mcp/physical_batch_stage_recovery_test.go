//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/agents"
)

func physicalStageNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), physicalBatchStagePrefix) {
			names = append(names, entry.Name())
		}
	}
	return names
}

func requireNoPhysicalStages(t *testing.T, dir string) {
	t.Helper()
	require.Empty(t, physicalStageNames(t, dir), "unconsumed stages in %s", dir)
}

// A panic runs deferred cleanup. Exit in a subprocess so recovery sees only
// what the original process made durable, including half-populated sets.
func TestPhysicalBatchStagingProcessExit(t *testing.T) {
	const stepEnv = "GORTEX_TEST_PHYSICAL_STAGE_EXIT"
	const exitCode = 78
	changes := worktreeBatchChanges("New")
	if at := os.Getenv(stepEnv); at != "" {
		dir := os.Getenv(batchTransactionDirEnv)
		f := newWorktreeBatchFixture(t)
		t.Setenv(batchTransactionDirEnv, dir)
		defer freezePhysicalBatchRoute(t, f, "cold")()
		rollback := strings.HasPrefix(at, "restore_")
		if rollback {
			interruptPhysicalBatch(t, f, changes, "replaced", 1)
			f = restartPhysicalBatch(t, f)
		}
		if at == "restore_partial" || at == "restore_zeroed" {
			at = "restore_reserved"
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
			if step == at {
				os.Exit(exitCode)
			}
			if at == "terminal" && step == "authorized" {
				cancel()
			}
		}}
		if rollback {
			replayPhysicalChanges(t, f, changes, "v2")
		} else {
			callCancellableBatch(t, f, ctx, changes)
		}
		t.Fatalf("did not reach %s", at)
	}
	for _, at := range []string{"reserved", "staged", "after_prepare", "restore_reserved", "restore_partial", "restore_zeroed", "restore_staged", "terminal"} {
		t.Run(at, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv(batchTransactionDirEnv, filepath.Join(root, "journal"))
			t.Setenv("GORTEX_TOOLS", "facade-v1")
			exe, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestPhysicalBatchStagingProcessExit$")
			cmd.Env = append(os.Environ(), stepEnv+"="+at, "TEMP="+root, "TMP="+root, "TMPDIR="+root)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
			require.Equal(t, exitCode, exit.ExitCode(), "%s", out)
			r, found, err := readBatchManifest(physicalTestID)
			require.NoError(t, err)
			require.True(t, found)
			var abandoned []string
			var payload []byte
			if at == "restore_partial" || at == "restore_zeroed" {
				_, p, _, err := readBatchJournal(physicalTestID)
				require.NoError(t, err)
				require.Len(t, p.Reservations, 1)
				abandoned = []string{p.Reservations[0].Name}
				payload = []byte("package repo\n")
				if at == "restore_zeroed" {
					payload = make([]byte, len("package repo\n\nfunc CallerNew() { New() }\n"))
				}
				require.NoError(t, os.WriteFile(filepath.Join(r.CheckoutRoot, abandoned[0]), payload, 0o640))
			}
			left := physicalStageNames(t, r.CheckoutRoot)
			require.NotEmpty(t, left, "crash must actually leave stage entries to recover")
			f := openRealCheckoutMutationFixture(t, filepath.Dir(r.CheckoutRoot), nil, nil)
			t.Cleanup(f.srv.DrainBackground)
			worktreeBatchStatus(t, f, f.worktree, f.worktree, physicalTestID)
			require.Equal(t, left, physicalStageNames(t, f.worktree), "status cannot clean or restage files")
			want := "unchanged"
			if strings.HasPrefix(at, "restore_") {
				want = "rolled_back"
			}
			for range 2 {
				result := replayPhysicalChanges(t, f, changes, "v2")
				require.Equal(t, want, result["disk_status"], "%+v", result)
				require.ElementsMatch(t, abandoned, physicalStageNames(t, f.worktree))
			}
			if len(abandoned) != 0 {
				// A torn write is indistinguishable from an external in-place edit.
				got, err := os.ReadFile(filepath.Join(f.worktree, abandoned[0]))
				require.NoError(t, err)
				require.Equal(t, payload, got)
			}
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
		})
	}
}

func TestPhysicalBatchAbortSyncRetryCleansStages(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	defer freezePhysicalBatchRoute(t, f, "cold")()
	ctx, _ := physicalBatchSelection(t, f)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changes := worktreeBatchChanges("New")
	var aborted, failed bool
	f.srv.batchDurabilityOverride = &batchDurabilityOps{
		physicalStep: func(step, _ string) {
			if step == "authorized" {
				cancel()
			}
		},
		writeFile: func(path string, data []byte, mode os.FileMode) error {
			if path == batchManifestPath(physicalTestID) {
				var env physicalBatchEnvelope
				require.NoError(t, json.Unmarshal(data, &env))
				aborted = env.Receipt.Status == "aborted"
			}
			return durableAtomicWriteFile(path, data, mode)
		},
		syncDirectory: func(dir string) error {
			if !failed && aborted && dir == batchTransactionDir(physicalTestID) {
				failed = true
				return errors.New("abort manifest directory sync")
			}
			return syncBatchDirectory(dir)
		},
	}
	result := runPhysicalChanges(t, f, ctx, changes)
	require.True(t, failed)
	require.Equal(t, "unknown", result.DiskStatus)
	f.srv.batchDurabilityOverride = nil
	retry := replayPhysicalChanges(t, f, changes, "v2")
	require.Equal(t, "unchanged", retry["disk_status"])
	requireNoPhysicalStages(t, f.worktree)
	require.NoFileExists(t, filepath.Join(batchTransactionDir(physicalTestID), "before-0000.bin"))
}

func TestPhysicalBatchCleanupPreservesForeignStages(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	defer freezePhysicalBatchRoute(t, f, "cold")()
	ctx, _ := physicalBatchSelection(t, f)
	changes := worktreeBatchChanges("New")
	unrelated := newPhysicalStageName()
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, unrelated), []byte("other transaction"), 0o600))
	var foreign string
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step != "authorized" {
			return
		}
		r, p, found, err := readBatchJournal(physicalTestID)
		require.NoError(t, err)
		require.True(t, found)
		foreign = p.Entries[0].Forward.Name
		path := filepath.Join(f.worktree, foreign)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, agents.AtomicWriteFile(path, data, r.Files[0].Mode))
	}}
	result := runPhysicalChanges(t, f, ctx, changes)
	require.Equal(t, "recovery_conflict", result.Status)
	require.ElementsMatch(t, []string{unrelated, foreign}, physicalStageNames(t, f.worktree))
	res := replayPhysicalChanges(t, restartPhysicalBatch(t, f), changes, "v1")
	require.Equal(t, "conflict", res["disk_status"])
	require.ElementsMatch(t, []string{unrelated, foreign}, physicalStageNames(t, f.worktree))
	require.FileExists(t, filepath.Join(batchTransactionDir(physicalTestID), "before-0000.bin"))
}

func TestPhysicalBatchLeaseLossCleansOwnedStages(t *testing.T) {
	for _, at := range []string{"prepared", "authorized", "replaced", "admin_marker", "terminal"} {
		t.Run(at, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "withdrawn")()
			changes := worktreeBatchChanges("New")
			advance := func() {
				checkoutMutationGit(t, f.worktree, "commit", "--allow-empty", "-m", "move HEAD")
			}
			switch at {
			case "prepared", "authorized":
				interruptPhysicalBatch(t, f, changes, at, 1)
				advance()
			default:
				f.srv.ToolCallTimeout = -1
				f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
					if at == "terminal" && step == "terminal" {
						panic(step)
					}
					if at == "admin_marker" && step == "authorized" {
						path := filepath.Join(f.worktree, ".git")
						data, err := os.ReadFile(path)
						require.NoError(t, err)
						require.NoError(t, agents.AtomicWriteFile(path, data, 0o600))
					}
					if at == "replaced" && step == "replaced" || at == "terminal" && step == "authorized" {
						advance()
					}
				}}
				result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, physicalTestID))
				if at == "terminal" {
					require.True(t, result.IsError)
					require.Contains(t, viewResultText(t, result), "terminal")
				} else {
					require.Equal(t, "recovery_conflict", lifecycleResultPayload(t, result)["status"])
					requireNoPhysicalStages(t, f.worktree)
				}
			}
			fresh := restartPhysicalBatch(t, f)
			if at == "prepared" || at == "authorized" || at == "terminal" {
				worktreeBatchStatus(t, fresh, f.worktree, f.worktree, physicalTestID)
				require.NotEmpty(t, physicalStageNames(t, f.worktree), "status must leave cleanup to replay")
			}
			result := replayPhysicalChanges(t, fresh, changes, "v2")
			backup := filepath.Join(batchTransactionDir(physicalTestID), "before-0000.bin")
			if at == "prepared" {
				require.Equal(t, "aborted", result["status"])
				require.Equal(t, "unchanged", result["disk_status"])
				require.NoFileExists(t, backup)
			} else {
				require.Equal(t, "recovery_conflict", result["status"], "%+v", result)
				require.FileExists(t, backup)
			}
			requireNoPhysicalStages(t, f.worktree)
			caller := "package repo\n\nfunc CallerNew() { New() }\n"
			if at == "replaced" {
				caller = "package repo\n\nfunc BatchCaller() { BatchChanged() }\n"
			}
			requireWorktreeBatchFile(t, f.worktree, "caller.go", caller, 0o640)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
		})
	}
}
