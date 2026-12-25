package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// Each checkout starts with different target and caller names. A batch that
// accidentally plans from the primary graph cannot satisfy the worktree guards.
func newWorktreeBatchFixture(t *testing.T) *realCheckoutMutationFixture {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	return newRealCheckoutMutationFixtureWithSetup(t, nil, func(_ *indexer.CheckoutLifecycle, worktree string) {
		for root, name := range map[string]string{
			filepath.Join(filepath.Dir(worktree), "repo"): "Old", worktree: "New",
		} {
			for file, source := range map[string]string{
				"edit.go":   "package repo\n\nfunc " + name + "() {}\n",
				"caller.go": "package repo\n\nfunc Caller" + name + "() { " + name + "() }\n",
			} {
				path := filepath.Join(root, file)
				require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
				mode := os.FileMode(0o600)
				if file == "caller.go" {
					mode = 0o640
				}
				require.NoError(t, os.Chmod(path, mode))
			}
		}
	})
}

func worktreeBatchChanges(name string) []any {
	return []any{
		map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "func " + name + "() {}", "new_string": "func BatchChanged() {}"},
		map[string]any{"op": "edit_file", "path": "repo/caller.go", "old_string": "func Caller" + name + "() { " + name + "() }", "new_string": "func BatchCaller() { BatchChanged() }"},
	}
}

func worktreeBatchArgs(changes []any, transaction string) map[string]any {
	return map[string]any{"operation": "batch", "changes": changes, "options": map[string]any{"transaction_id": transaction}}
}

func worktreeBatchStatus(t *testing.T, f *realCheckoutMutationFixture, cwd, root, transaction string) map[string]any {
	t.Helper()
	args := map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": transaction, "status_only": true},
	}
	if root != f.primary {
		args["view"] = map[string]any{"kind": "worktree", "path": root}
	}
	return lifecycleResultPayload(t, f.facade(t, cwd, "edit", args))
}

func awaitWorktreeBatch(t *testing.T, f *realCheckoutMutationFixture, cwd, root string, result *mcplib.CallToolResult) map[string]any {
	t.Helper()
	payload := lifecycleResultPayload(t, result)
	transaction, ok := payload["transaction_id"].(string)
	require.True(t, ok, "batch must expose its durable transaction ID: %+v", payload)
	require.NotEmpty(t, transaction)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		payload = worktreeBatchStatus(t, f, cwd, root, transaction)
		if payload["graph_status"] == "fresh" {
			return payload
		}
		require.Equal(t, "pending", payload["graph_status"], "unexpected batch publication outcome: %+v", payload)
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("batch graph did not become fresh: %+v", payload)
	return nil
}

func requireWorktreeBatchFile(t testing.TB, root, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		// Windows chmod preserves only the writable/read-only distinction.
		require.Equal(t, mode&0o200, info.Mode().Perm()&0o200)
		return
	}
	require.Equal(t, mode, info.Mode().Perm())
}

func worktreeBatchReadArgs(f *realCheckoutMutationFixture, root string, args map[string]any) map[string]any {
	args["require_exact"] = true
	if root != f.primary {
		args["view"] = map[string]any{"kind": "worktree", "path": root}
	}
	return args
}

func requireWorktreeBatchGraph(t *testing.T, f *realCheckoutMutationFixture, cwd, root, target, caller string) {
	t.Helper()
	source := f.facade(t, cwd, "read", worktreeBatchReadArgs(f, root, map[string]any{
		"operation": "source", "target": map[string]any{"symbol": target},
	}))
	require.False(t, source.IsError, viewResultText(t, source))
	if root != f.primary {
		require.Equal(t, true, resultFreshness(t, source)["exact"])
	}
	require.Contains(t, viewResultText(t, source), "func BatchChanged()")
	callers := f.facade(t, cwd, "relations", worktreeBatchReadArgs(f, root, map[string]any{
		"operation": "callers", "target": map[string]any{"symbol": target},
	}))
	require.False(t, callers.IsError, viewResultText(t, callers))
	if root != f.primary {
		require.Equal(t, true, resultFreshness(t, callers)["exact"])
	}
	require.Contains(t, viewResultText(t, callers), caller)
	search := f.facade(t, cwd, "search", worktreeBatchReadArgs(f, root, map[string]any{
		"operation": "symbols", "query": "BatchChanged",
	}))
	require.False(t, search.IsError, viewResultText(t, search))
	require.Contains(t, viewResultText(t, search), target)
}
