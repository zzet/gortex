//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// A second edit of a file can land before the first one's refresh runs. The
// first receipt then ends superseded, which is not a failure, and names the
// edit that replaced it. A refresh that really fails still reads failed.
func TestLinkedWorktreeOvertakenEditReportsSuperseded(t *testing.T) {
	gate := indexer.NewViewBuildGate()
	gate.Open()
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(lifecycle *indexer.CheckoutLifecycle, _ string) {
		lifecycle.SetBuildGate(gate)
	})
	edit := func(from, to string) string {
		t.Helper()
		result := f.edit(t, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": from, "new_string": to, "format": "json",
		})
		require.False(t, result.IsError, viewResultText(t, result))
		receipt, ok := decodeFileOpsResult(t, result)["mutation_receipt"].(string)
		require.True(t, ok)
		return receipt
	}
	settled := func(receipt string) map[string]any {
		t.Helper()
		var status map[string]any
		require.Eventually(t, func() bool {
			status = f.mutationStatus(t, f.worktree, f.worktree, receipt)
			return status["graph_status_terminal"] == true
		}, 20*time.Second, 10*time.Millisecond, "receipt never settled")
		require.Equal(t, mutationDiskCommitted, status["disk_status"])
		return status
	}
	requireGraphTiers := func(status map[string]any, want string) {
		t.Helper()
		tiers, ok := status["tier_state"].(map[string]any)
		require.True(t, ok, "%+v", status)
		for _, tier := range []string{"file_graph", "relations", "derived"} {
			require.Equal(t, want, tiers[tier], "%s: %+v", tier, status)
		}
	}

	release := holdWorktreePublication(t, gate)
	first := edit("func New() {}", "func FirstQuickEdit() {}")
	second := edit("func FirstQuickEdit() {}", "func SecondQuickEdit() {}")
	release()

	newer := settled(second)
	require.Equal(t, mutationGraphFresh, newer["graph_status"], "%+v", newer)
	require.NotContains(t, newer, "superseded_by")
	older := settled(first)
	require.Equal(t, mutationGraphSuperseded, older["graph_status"], "%+v", older)
	require.Equal(t, second, older["superseded_by"])
	require.Contains(t, older["graph_note"], "not a failure")
	requireGraphTiers(older, "superseded")

	raw, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	_, err = raw.Exec(`CREATE TRIGGER fail_ingest BEFORE INSERT ON view_generations
		BEGIN SELECT RAISE(ABORT, 'injected ingest failure'); END`)
	require.NoError(t, err)
	failed := settled(edit("func SecondQuickEdit() {}", "func FailedEdit() {}"))
	require.Equal(t, mutationGraphFailed, failed["graph_status"], "%+v", failed)
	require.Contains(t, failed["error"], "injected ingest failure")
	require.NotContains(t, failed, "superseded_by")
	requireGraphTiers(failed, "failed")
}
