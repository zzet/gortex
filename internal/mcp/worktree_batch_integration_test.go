//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func TestWorktreeBatchFacadeGuardedTwoFileEdit(t *testing.T) {
	for _, selection := range []string{"primary", "base", "cwd", "checkout_id", "path"} {
		t.Run(selection, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			root, cwd, name := f.worktree, f.worktree, "New"
			args := worktreeBatchArgs(worktreeBatchChanges(name), "guarded-two-file")
			if selection == "primary" || selection == "base" {
				root, cwd, name = f.primary, f.primary, "Old"
				args = worktreeBatchArgs(worktreeBatchChanges(name), "guarded-two-file")
				if selection == "base" {
					args["view"] = map[string]any{"kind": "base", "graph_id": indexer.GraphIDFor("repo")}
				}
			} else if selection != "cwd" {
				cwd = f.primary
				view := map[string]any{"kind": "worktree"}
				if selection == "path" {
					view["path"] = f.worktree
				} else {
					view["checkout_id"] = f.checkoutID
				}
				args["view"] = view
			}
			written := f.facade(t, cwd, "edit", args)
			payload := lifecycleResultPayload(t, written)
			require.Equal(t, "committed", payload["status"])
			require.Equal(t, "committed", payload["disk_status"])
			freshness, _ := payload["freshness"].(map[string]any)
			require.NotEqual(t, "declarations", freshness["freshness_scope"],
				"a direct registered batch ACK must retain its mutation freshness")
			state, retained := f.srv.batchTransactions.Load("guarded-two-file")
			require.True(t, retained)
			ack := f.srv.batchAcknowledgement(state.(*batchTransactionState))
			require.Equal(t, "observed", ack.State)
			require.NotNil(t, ack.Snapshot)
			require.EqualValues(t, 3, ack.Snapshot.DiskWrite.Completed, "two physical files and one forward directory-sync envelope")
			require.Equal(t, "measured", ack.Snapshot.ParseGate.State, "the committed cohort now builds actual file projections")
			require.EqualValues(t, 1, ack.Snapshot.ParseGate.Started, "parallel file parses share one actual ACK wall interval")
			require.EqualValues(t, 1, ack.Snapshot.ParseGate.Completed)
			require.NotNil(t, ack.Snapshot.ParseGate.ObservedMS)
			require.GreaterOrEqual(t, *ack.Snapshot.ParseGate.ObservedMS, 0.0, "an actually measured interval may share one clock tick")
			require.True(t, ack.Snapshot.LapsDisjoint)
			if root == f.worktree {
				require.EqualValues(t, 1, ack.Snapshot.TicketAdmission.Completed, "one actual checkout batch admission, not one per file")
				require.Equal(t, f.checkoutID, payload["checkout_id"])
				require.Equal(t, f.worktree, payload["checkout_root"])
			} else {
				require.Empty(t, requireRoutedBatchJournal(t, "guarded-two-file").CheckoutID)
			}
			requireWorktreeBatchFile(t, root, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, root, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
			other, otherName := f.primary, "Old"
			if root == f.primary {
				other, otherName = f.worktree, "New"
			}
			requireWorktreeBatchFile(t, other, "edit.go", "package repo\n\nfunc "+otherName+"() {}\n", 0o600)
			requireWorktreeBatchFile(t, other, "caller.go", "package repo\n\nfunc Caller"+otherName+"() { "+otherName+"() }\n", 0o640)
			awaitWorktreeBatch(t, f, cwd, root, written)
			requireWorktreeBatchGraph(t, f, cwd, root, "repo/edit.go::BatchChanged", "repo/caller.go::BatchCaller")
		})
	}
}

// requireWorktreeBatchStillCommits is the positive control for a test that runs
// several refused or rolled-back batches against one fixture: a valid batch in
// each named checkout still commits and publishes, so no refusal the cases
// asserted was caused by state an earlier case left behind.
func requireWorktreeBatchStillCommits(t *testing.T, f *realCheckoutMutationFixture, transaction string, roots ...string) {
	t.Helper()
	f.srv.batchWriteOverride = nil
	for _, root := range roots {
		name := "New"
		if root == f.primary {
			name = "Old"
		}
		// A transaction ID is bound to its checkout, so each gets its own.
		written := f.facade(t, root, "edit", worktreeBatchArgs(worktreeBatchChanges(name), transaction+"-"+name))
		require.Equal(t, "committed", lifecycleResultPayload(t, written)["status"], "a valid batch in %s was refused", root)
		requireWorktreeBatchFile(t, root, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
		requireWorktreeBatchFile(t, root, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
		awaitWorktreeBatch(t, f, root, root, written)
	}
}

func TestWorktreeBatchFacadeFailurePreservesBothFiles(t *testing.T) {
	// Every case aborts and is asserted to leave both checkouts byte- and
	// mode-identical, so all of them share one fixture; each uses its own
	// transaction ID, and the control at the end proves the fixture still
	// commits a valid batch in both checkouts.
	f := newWorktreeBatchFixture(t)
	for _, checkout := range []string{"primary", "worktree"} {
		for _, failure := range []string{"second_guard", "second_commit", "second_post_write"} {
			t.Run(checkout+"/"+failure, func(t *testing.T) {
				root, name := f.worktree, "New"
				if checkout == "primary" {
					root, name = f.primary, "Old"
				}
				changes := worktreeBatchChanges(name)
				var writes atomic.Int64
				if failure == "second_guard" {
					changes[1].(map[string]any)["old_string"] = "guard no longer matches"
				}
				f.srv.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
					call := writes.Add(1)
					if call == 2 && failure == "second_commit" {
						return errors.New("injected second batch commit failure")
					}
					if err := agents.AtomicWriteFile(path, content, mode); err != nil {
						return err
					}
					if call == 2 && failure == "second_post_write" {
						return errors.New("injected second batch post-write failure")
					}
					return nil
				}
				id := "failure-" + checkout + "-" + failure
				args := worktreeBatchArgs(changes, id)
				if checkout == "worktree" {
					args["require_complete"] = true // batchWriteOverride only observes the routed writer.
				}
				result := f.facade(t, root, "edit", args)
				requireRoutedBatchJournal(t, id)
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, "aborted", payload["status"])
				if failure == "second_guard" {
					require.Zero(t, writes.Load())
					require.Equal(t, "unchanged", payload["disk_status"])
				} else {
					require.GreaterOrEqual(t, writes.Load(), int64(2))
					require.Equal(t, "rolled_back", payload["disk_status"])
				}
				require.Equal(t, "not_started", payload["graph_status"])
				requireWorktreeBatchOriginals(t, f)
			})
		}
	}
	requireWorktreeBatchStillCommits(t, f, "failure-control", f.primary, f.worktree)
}

func TestWorktreeBatchPhysicalFailurePreservesBothFiles(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	t.Cleanup(f.srv.DrainBackground)
	var attempts, installs, restores int
	var failSync bool
	f.srv.batchDurabilityOverride = &batchDurabilityOps{
		physicalStep: func(step, _ string) {
			switch step {
			case "before_replace":
				attempts++
			case "replaced":
				installs++
			case "restored":
				restores++
			}
		},
		syncDirectory: func(dir string) error {
			if failSync && installs == 2 && dir == f.worktree {
				failSync = false
				return errors.New("injected physical commit directory sync failure")
			}
			return syncBatchDirectory(dir)
		},
	}
	for _, failure := range []string{"second_guard", "commit_sync", "control"} {
		t.Run(failure, func(t *testing.T) {
			attempts, installs, restores = 0, 0, 0
			changes := worktreeBatchChanges("New")
			if failure == "second_guard" {
				// Make edit.go second in both the request and the ordered plan.
				changes[0], changes[1] = changes[1], changes[0]
				changes[1].(map[string]any)["old_string"] = "guard no longer matches"
			}
			failSync = failure == "commit_sync"
			id := "physical-" + failure
			result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, id))
			payload := lifecycleResultPayload(t, result)
			journal, physical, found, err := readBatchJournal(id)
			require.NoError(t, err)
			require.True(t, found)
			require.NotNil(t, physical)
			switch failure {
			case "control":
				require.Equal(t, "committed", payload["disk_status"])
				require.Equal(t, 2, attempts)
				require.Equal(t, 2, installs)
				require.Zero(t, restores)
				awaitWorktreeBatch(t, f, f.worktree, f.worktree, result)
				return
			case "second_guard":
				require.Equal(t, "unchanged", payload["disk_status"])
				require.Contains(t, payload["error"], "old_string not found")
				require.Len(t, journal.Results, 2)
				require.Equal(t, "skipped", journal.Results[0].Status)
				require.Equal(t, "failed", journal.Results[1].Status)
				require.Equal(t, "repo/edit.go", journal.Results[1].FilePath)
				require.Zero(t, attempts)
				require.Zero(t, installs)
				require.Zero(t, restores)
			case "commit_sync":
				require.Contains(t, payload["error"], "injected physical commit directory sync failure")
				require.Equal(t, "rolled_back", payload["disk_status"])
				require.Equal(t, 2, installs)
				require.Equal(t, 2, restores)
			}
			require.Equal(t, "aborted", payload["status"])
			require.Equal(t, "not_started", payload["graph_status"])
			for _, item := range journal.Results {
				require.Empty(t, item.ReindexReceipt)
			}
			requireNoBatchTickets(t, f)
			requireWorktreeBatchOriginals(t, f)
		})
	}
}

func TestWorktreeBatchFacadeMoveAndDelete(t *testing.T) {
	for _, checkout := range []string{"primary", "worktree"} {
		t.Run(checkout, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			root, name := f.worktree, "New"
			if checkout == "primary" {
				root, name = f.primary, "Old"
			}
			source := "package repo\n\nfunc " + name + "() {}\n"
			caller := "package repo\n\nfunc Caller" + name + "() { " + name + "() }\n"
			result := f.facade(t, root, "edit", worktreeBatchArgs([]any{
				map[string]any{"op": "move_file", "source": "repo/edit.go", "destination": "repo/moved.go", "expected_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(source)))},
				map[string]any{"op": "delete_file", "path": "repo/caller.go", "expected_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(caller)))},
			}, "move-and-delete"))
			requireRoutedBatchJournal(t, "move-and-delete")
			require.Equal(t, "committed", lifecycleResultPayload(t, result)["status"])
			requireWorktreeBatchFile(t, root, "moved.go", source, 0o600)
			for _, file := range []string{"edit.go", "caller.go"} {
				_, err := os.Stat(filepath.Join(root, file))
				require.True(t, os.IsNotExist(err), "%s survived batch: %v", file, err)
			}
			awaitWorktreeBatch(t, f, root, root, result)
			read := f.facade(t, root, "read", worktreeBatchReadArgs(f, root, map[string]any{
				"operation": "source", "target": map[string]any{"symbol": "repo/moved.go::" + name},
			}))
			require.False(t, read.IsError, viewResultText(t, read))
			if root != f.primary {
				require.Equal(t, true, resultFreshness(t, read)["exact"])
			}
			for _, symbol := range []string{"repo/edit.go::" + name, "repo/caller.go::Caller" + name} {
				missing := f.facade(t, root, "read", worktreeBatchReadArgs(f, root, map[string]any{
					"operation": "source", "target": map[string]any{"symbol": symbol},
				}))
				require.True(t, missing.IsError, "removed symbol remains visible: %s: %s", symbol, viewResultText(t, missing))
			}
		})
	}
}

// When neither the commit nor the rollback finishes, the report says for every
// file and operation what is on disk, moves and deletes included.
func TestWorktreeBatchConflictReportsMoveAndDelete(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failRemove    string
		failSync      bool
		onDisk        [3]string // caller.go, edit.go, moved.go
		move, deleted string
	}{
		{"delete refused", "caller.go", false, [3]string{"original", "original", "new"}, "skipped", "failed"},
		{"move source kept", "edit.go", false, [3]string{"new", "original", "new"}, "failed", "applied"},
		{"written but not synced", "", true, [3]string{"new", "new", "new"}, "applied", "applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			f.srv.batchRemoveOverride = func(path string) error {
				if filepath.Base(path) == tc.failRemove {
					return errors.New("injected remove failure")
				}
				return os.Remove(path)
			}
			inWorktree := func(path string) bool { return filepath.Base(filepath.Dir(path)) == filepath.Base(f.worktree) }
			f.srv.batchDurabilityOverride = &batchDurabilityOps{
				writeFile: func(path string, content []byte, mode os.FileMode) error {
					if inWorktree(path) {
						return errors.New("injected restore failure")
					}
					return durableAtomicWriteFile(path, content, mode)
				},
				removeFile: func(path string) error {
					if inWorktree(path) {
						return errors.New("injected restore failure")
					}
					return os.Remove(path)
				},
				syncDirectory: func(dir string) error {
					if tc.failSync && filepath.Base(dir) == filepath.Base(f.worktree) {
						return errors.New("injected sync failure")
					}
					return syncBatchDirectory(dir)
				},
			}
			f.srv.batchWriteOverride = durableAtomicWriteFile
			hash := func(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }
			payload := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", worktreeBatchArgs([]any{
				map[string]any{"op": "move_file", "source": "repo/edit.go", "destination": "repo/moved.go", "expected_sha256": hash("package repo\n\nfunc New() {}\n")},
				map[string]any{"op": "delete_file", "path": "repo/caller.go", "expected_sha256": hash("package repo\n\nfunc CallerNew() { New() }\n")},
			}, "move-delete-conflict")))
			require.Equal(t, "recovery_conflict", payload["status"], "%+v", payload)
			require.Equal(t, "conflict", payload["disk_status"])
			for i, name := range []string{"caller.go", "edit.go", "moved.go"} {
				file := payload["files"].([]any)[i].(map[string]any)
				require.Equal(t, "repo/"+name, file["relative_path"])
				require.Equal(t, tc.onDisk[i], file["on_disk"], name)
				_, err := os.Stat(filepath.Join(f.worktree, name))
				require.Equal(t, (tc.onDisk[i] == "new") == (name == "moved.go"), err == nil, "%s: %v", name, err)
			}
			results := make(map[string]map[string]any)
			for _, raw := range payload["results"].([]any) {
				result := raw.(map[string]any)
				results[result["op"].(string)] = result
			}
			require.Equal(t, tc.move, results["move_file"]["status"])
			require.Equal(t, tc.deleted, results["delete_file"]["status"])
			if tc.failSync {
				require.Contains(t, results["move_file"]["error"], "injected sync failure")
			}
		})
	}
}

func TestWorktreeBatchFacadeMixedSymbolAndFileEdit(t *testing.T) {
	for _, checkout := range []string{"primary", "worktree"} {
		t.Run(checkout, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			root, name := f.worktree, "New"
			if checkout == "primary" {
				root, name = f.primary, "Old"
			}
			changes := worktreeBatchChanges(name)
			changes[0] = map[string]any{
				"op": "edit_symbol", "id": "repo/edit.go::" + name,
				"old_source": "func " + name + "() {}", "new_source": "func BatchChanged() {}",
			}
			written := f.facade(t, root, "edit", worktreeBatchArgs(changes, "mixed-symbol-file"))
			requireRoutedBatchJournal(t, "mixed-symbol-file")
			require.Equal(t, "committed", lifecycleResultPayload(t, written)["status"])
			requireWorktreeBatchFile(t, root, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, root, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
			awaitWorktreeBatch(t, f, root, root, written)
			requireWorktreeBatchGraph(t, f, root, root, "repo/edit.go::BatchChanged", "repo/caller.go::BatchCaller")
		})
	}
}

func TestWorktreeBatchFacadeDryRunKeepsRouteAndFiles(t *testing.T) {
	// A preview is asserted to leave the route and both checkouts untouched,
	// so the two previews share one fixture, each under its own transaction ID.
	f := newWorktreeBatchFixture(t)
	for _, checkout := range []string{"primary", "worktree"} {
		t.Run(checkout, func(t *testing.T) {
			root, name := f.worktree, "New"
			if checkout == "primary" {
				root, name = f.primary, "Old"
			}
			before, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			require.True(t, found)
			args := worktreeBatchArgs(worktreeBatchChanges(name), "dry-run-only-"+checkout)
			args["dry_run"] = true
			preview := f.facade(t, root, "edit", args)
			payload := lifecycleResultPayload(t, preview)
			require.Equal(t, true, payload["dry_run"])
			require.Equal(t, float64(0), payload["conflicts"])
			require.Len(t, payload["plan"], 2)
			after, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, before, after, "dry run must retain the published worktree route")
			requireWorktreeBatchOriginals(t, f)
		})
	}
}

func TestWorktreeBatchFacadeRejectsForeignAndSymlinkPaths(t *testing.T) {
	// Every case is a refused batch asserted to leave all three checkouts
	// unchanged, so they share one fixture and one sibling; each uses its own
	// transaction ID, and the control at the end proves the worktree still
	// commits a valid batch.
	f := newWorktreeBatchFixture(t)
	sibling := filepath.Join(filepath.Dir(f.primary), "sibling")
	checkoutMutationGit(t, f.primary, "worktree", "add", "-b", "sibling", sibling)
	for _, target := range []string{"absolute_primary", "absolute_sibling", "nested_symlink"} {
		t.Run(target, func(t *testing.T) {
			path := filepath.Join(f.primary, "edit.go")
			switch target {
			case "absolute_sibling":
				path = filepath.Join(sibling, "edit.go")
			case "nested_symlink":
				nested := filepath.Join(f.worktree, "nested")
				require.NoError(t, os.Mkdir(nested, 0o755))
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(nested)) })
				link := filepath.Join(nested, "outside")
				if err := os.Symlink(f.primary, link); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				path = "repo/nested/outside/edit.go"
			}
			primaryBefore, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
			require.NoError(t, err)
			siblingBefore, err := os.ReadFile(filepath.Join(sibling, "edit.go"))
			require.NoError(t, err)
			changes := worktreeBatchChanges("New")
			changes[1] = map[string]any{"op": "edit_file", "path": path, "old_string": "Old", "new_string": "MustNotLand"}
			result := f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, "foreign-path-"+target))
			if !result.IsError {
				payload := lifecycleResultPayload(t, result)
				require.Equal(t, "aborted", payload["status"])
				require.Equal(t, "unchanged", payload["disk_status"])
			}
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
			primaryAfter, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
			require.NoError(t, err)
			require.Equal(t, primaryBefore, primaryAfter)
			siblingAfter, err := os.ReadFile(filepath.Join(sibling, "edit.go"))
			require.NoError(t, err)
			require.Equal(t, siblingBefore, siblingAfter)
		})
	}
	requireWorktreeBatchStillCommits(t, f, "foreign-path-control", f.worktree)
}

func TestWorktreeBatchFacadeTransactionCannotCrossCheckout(t *testing.T) {
	for _, other := range []string{"primary", "sibling"} {
		t.Run(other, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			otherRoot := f.primary
			if other == "sibling" {
				otherRoot = filepath.Join(filepath.Dir(f.primary), "sibling")
				checkoutMutationGit(t, f.primary, "worktree", "add", "-b", "sibling", otherRoot)
				// Real facade admission discovers and activates the new checkout.
				deadline := time.Now().Add(20 * time.Second)
				awaitCheckoutAdmission(t, f.srv, WithSessionCWD(t.Context(), otherRoot), otherRoot, deadline)
				require.Eventually(t, func() bool {
					read := f.facade(t, otherRoot, "read", map[string]any{
						"operation": "source", "target": map[string]any{"symbol": "repo/edit.go::Old"}, "require_exact": true,
					})
					return !read.IsError && resultFreshness(t, read)["exact"] == true
				}, 20*time.Second, 20*time.Millisecond)
			}
			before, err := os.ReadFile(filepath.Join(otherRoot, "edit.go"))
			require.NoError(t, err)
			args := worktreeBatchArgs(worktreeBatchChanges("New"), "checkout-bound-id")
			written := f.facade(t, f.worktree, "edit", args)
			awaitWorktreeBatch(t, f, f.worktree, f.worktree, written)
			retry := f.facade(t, otherRoot, "edit", args)
			require.True(t, retry.IsError, "identical transaction payload must reject a different checkout: %s", viewResultText(t, retry))
			status := f.facade(t, otherRoot, "edit", map[string]any{
				"operation": "batch", "options": map[string]any{"transaction_id": "checkout-bound-id", "status_only": true},
			})
			require.True(t, status.IsError, "a foreign checkout must not read another checkout's transaction: %s", viewResultText(t, status))
			after, err := os.ReadFile(filepath.Join(otherRoot, "edit.go"))
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestWorktreeBatchFacadePendingStatusAndJournalReload(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	f, blocker := newBlockedLifecycleFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "notes.txt"), []byte("before\n"), 0o600))
	baselineTicket, err := f.srv.lifecycle.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	require.NoError(t, err)
	select {
	case ready := <-baselineTicket.Ticket.Done:
		require.NoError(t, ready.Err)
	case <-time.After(10 * time.Second):
		t.Fatal("notes baseline did not publish")
	}
	written := f.facade(t, f.worktree, "edit", worktreeBatchArgs([]any{
		map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}"},
		map[string]any{"op": "edit_file", "path": "repo/notes.txt", "old_string": "before", "new_string": "after"},
	}, "pending-reload"))
	payload := lifecycleResultPayload(t, written)
	require.Equal(t, "committed", payload["disk_status"])
	require.Equal(t, "pending", payload["graph_status"])
	select {
	case <-blocker.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("batch publication did not reach the blocked parser")
	}
	started := time.Now()
	status := worktreeBatchStatus(t, f, f.worktree, f.worktree, "pending-reload")
	require.Less(t, time.Since(started), time.Second, "durable status must not wait for graph readiness")
	require.Equal(t, "pending", status["graph_status"])
	require.Equal(t, "committed", status["disk_status"])
	require.Equal(t, f.checkoutID, status["checkout_id"])
	requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc LifecycleBlocked() {}\n", 0o644)
	requireWorktreeBatchFile(t, f.worktree, "notes.txt", "after\n", 0o600)
	blocker.unblock()
	awaitWorktreeBatch(t, f, f.worktree, f.worktree, written)

	// A fresh server has no batch state or publication receipts in memory.
	// Keep the real catalog/lifecycle so the facade reloads and validates its
	// journal against exactly the same checkout authority as after a restart.
	reloaded := NewServer(query.NewEngine(f.store), f.store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: f.srv.multiIndexer, ConfigManager: f.srv.configManager,
	})
	reloaded.SetMaterializer(f.srv.materializer)
	reloaded.lifecycle = f.srv.lifecycle
	reloadedFixture := *f
	reloadedFixture.srv = reloaded
	fromJournal := worktreeBatchStatus(t, &reloadedFixture, f.worktree, f.worktree, "pending-reload")
	require.Equal(t, "committed", fromJournal["disk_status"])
	require.Equal(t, f.checkoutID, fromJournal["checkout_id"])
	require.Equal(t, status["fingerprint"], fromJournal["fingerprint"])
	require.Equal(t, status["checkout_incarnation"], fromJournal["checkout_incarnation"])
	require.Equal(t, status["checkout_root_identity"], fromJournal["checkout_root_identity"])
	awaitWorktreeBatch(t, &reloadedFixture, f.worktree, f.worktree, written)
	exact := reloadedFixture.facade(t, f.worktree, "read", map[string]any{
		"operation": "source", "target": map[string]any{"symbol": "repo/edit.go::LifecycleBlocked"}, "require_exact": true,
	})
	require.False(t, exact.IsError, viewResultText(t, exact))
	require.Equal(t, true, resultFreshness(t, exact)["exact"])
}
