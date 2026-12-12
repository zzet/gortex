package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// usageFroms lists the FROM ids of a find_usages JSON payload's edges.
func usageFroms(t *testing.T, res *mcplib.CallToolResult) []string {
	t.Helper()
	require.False(t, res.IsError, resultText(res))
	body := extractTextResult(t, res)
	raw, _ := body["edges"].([]any)
	froms := make([]string, 0, len(raw))
	for _, item := range raw {
		edge, ok := item.(map[string]any)
		require.True(t, ok, "edge row is not an object: %#v", item)
		from, _ := edge["from"].(string)
		froms = append(froms, from)
	}
	return froms
}

// A call site added or removed by an acknowledged local edit shows up in
// find_usages at once, while the edit's reindex is still held. The usage
// lives in the edited file, not the target's, so only binding every pending
// file of the checkout can see it.
func TestFindUsagesSeesPendingCallSite(t *testing.T) {
	cases := []struct {
		name, before, after string
		listedBefore        bool
	}{
		{"added", "package probe\n\nfunc Caller() {}\n", "package probe\n\nfunc Caller() { Target() }\n", false},
		{"removed", "package probe\n\nfunc Caller() { Target() }\n", "package probe\n\nfunc Caller() {}\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_TOOLS", "full")
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			selectedProjectionRegistry(t)
			root := t.TempDir()
			caller := filepath.Join(root, "caller.go")
			require.NoError(t, os.WriteFile(caller, []byte(tc.before), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "target.go"), []byte("package probe\n\nfunc Target() {}\n"), 0o600))
			sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sql.Close()) })
			idx := newProjectionTestIndexer(t, sql)
			_, err = idx.Index(root)
			require.NoError(t, err)
			s := NewServer(query.NewEngine(sql), sql, idx, nil, zap.NewNop(), nil)
			s.editAckMode = config.EditAckLocal
			held := make(chan indexer.MutationResult)
			s.SetWatcher(mutationTestWatcher{done: held})
			t.Cleanup(func() {
				close(held)
				s.mutationReceipts.Range(func(_, value any) bool {
					select {
					case <-value.(*mutationReceipt).done:
					case <-time.After(3 * time.Second):
						t.Error("local edit publication ticket did not join")
					}
					return true
				})
			})
			ctx := relationBarrierRegisteredSession(t, s, "legacy")
			args := map[string]any{"id": "target.go::Target", "format": "json"}

			baseline := usageFroms(t, preselectionRegisteredCall(t, s, ctx, 2, "find_usages", args))
			if tc.listedBefore {
				require.Contains(t, baseline, "caller.go::Caller", "prove the indexed call site before the edit removes it")
			} else {
				require.NotContains(t, baseline, "caller.go::Caller", "no call site exists before the edit adds it")
			}

			ack := preselectionRegisteredCall(t, s, ctx, 3, "edit_file", map[string]any{
				"path": caller, "old_string": tc.before, "new_string": tc.after, "format": "json",
			})
			body := lifecycleResultPayload(t, ack)
			require.Equal(t, "committed", body["disk_status"])
			require.Equal(t, "local", body["ack_mode"])
			require.Equal(t, "pending", body["graph_status"], "the reindex must still be held when find_usages reads")

			reply := preselectionRegisteredCall(t, s, ctx, 4, "find_usages", args)
			froms := usageFroms(t, reply)
			if tc.listedBefore {
				require.NotContains(t, froms, "caller.go::Caller", "a call site the acknowledged edit removed must not be reported")
			} else {
				require.Contains(t, froms, "caller.go::Caller", "find_usages must report the call site the acknowledged edit added")
			}
		})
	}
}

// The same in a linked worktree: the edit's build is held in the parser with
// the route withdrawn, and find_usages, now admitted to the withdrawn working
// tree, reports the call site the edit added to another uncommitted file's
// function, exactly and from the linked checkout.
func TestLinkedPendingFindUsagesSeesNewCallSite(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixtureWithSetup(t, func(_ *indexer.CheckoutLifecycle, worktree string) {
		require.NoError(t, os.WriteFile(filepath.Join(worktree, "other.go"), []byte("package repo\n\nfunc OtherDirty() {}\n"), 0o644))
	})
	edit := startBlockedLinkedEditTo(t, f, blocker, "linked-pending-usages", "func LifecycleBlocked() { OtherDirty() }")

	usages := guardE2ECall(t, f.srv, edit.ctx, 10, "find_usages", map[string]any{"id": "repo/other.go::OtherDirty", "format": "json"})
	requireWithdrawnTreeAnswer(t, f, "find_usages", usages)
	require.Contains(t, usageFroms(t, usages), linkedPendingID, "find_usages must report the call site the acknowledged edit added")

	blocker.unblock()
	f.awaitMutation(t, f.worktree, edit.written)
}
