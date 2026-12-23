//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

	failCheckoutIngest(t, f)
	failed := settled(edit("func SecondQuickEdit() {}", "func FailedEdit() {}"))
	require.Equal(t, mutationGraphFailed, failed["graph_status"], "%+v", failed)
	require.Contains(t, failed["error"], "injected ingest failure")
	require.NotContains(t, failed, "superseded_by")
	requireGraphTiers(failed, "failed")
}

// A read that requires fresh answers must not take an overtaken edit's ended
// receipt for the current bytes. It waits until the checkout publishes what is
// on disk now, whatever overtook the edit, and then sees those relations.
func TestLinkedWorktreeFreshReadWaitsForWhatOvertookAnEdit(t *testing.T) {
	const target = "repo/helper.go::Helper"
	newFixture := func(t *testing.T) (*realCheckoutMutationFixture, *indexer.ViewBuildGate) {
		linkedPendingEnv(t)
		gate := indexer.NewViewBuildGate()
		gate.Open()
		f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(lifecycle *indexer.CheckoutLifecycle, root string) {
			lifecycle.SetBuildGate(gate)
			write := func(name, body string) {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("package repo\n\n"+body+"\n"), 0o644))
			}
			write("helper.go", "func Helper() {}")
			write("other.go", "func Other() {}")
			checkoutMutationGit(t, root, "add", "-A")
			checkoutMutationGit(t, root, "commit", "-m", "feature")
			checkoutMutationGit(t, root, "switch", "-c", "switched")
			write("switched.go", "func Switched() { Helper() }")
			checkoutMutationGit(t, root, "add", "-A")
			checkoutMutationGit(t, root, "commit", "-m", "switched")
			checkoutMutationGit(t, root, "switch", "feature")
		})
		return f, gate
	}
	edit := func(t *testing.T, f *realCheckoutMutationFixture, file, from, to string) string {
		t.Helper()
		result := f.edit(t, f.worktree, map[string]any{
			"path": "repo/" + file, "old_string": from, "new_string": to, "format": "json",
		})
		require.False(t, result.IsError, viewResultText(t, result))
		receipt, ok := decodeFileOpsResult(t, result)["mutation_receipt"].(string)
		require.True(t, ok)
		return receipt
	}
	// freshCallers reads the callers of target and the freshness block.
	freshCallers := func(t *testing.T, f *realCheckoutMutationFixture) ([]string, map[string]any) {
		req := makeReq("get_callers", map[string]any{
			"id": target, "depth": 1, "format": "json", requireFreshArgName: true,
			waitDeadlineArgName: time.Now().Add(20 * time.Second).UTC().Format(time.RFC3339Nano),
		})
		ctx := WithSessionCWD(WithSessionID(t.Context(), "overtaken-edit-reader"), f.worktree)
		result, err := f.srv.wrapToolHandler(f.srv.handleGetCallers)(ctx, req)
		if !assert.NoError(t, err) || !assert.False(t, result.IsError, viewResultText(t, result)) {
			return nil, nil
		}
		payload := decodeFileOpsResult(t, result)
		var callers []string
		nodes, _ := payload["nodes"].([]any)
		for _, node := range nodes {
			if id, _ := node.(map[string]any)["id"].(string); id != target {
				callers = append(callers, id)
			}
		}
		slices.Sort(callers)
		freshness, _ := payload["freshness"].(map[string]any)
		return callers, freshness
	}

	for _, tc := range []struct {
		name     string
		overtake func(*testing.T, *realCheckoutMutationFixture)
		first    string
		callers  []string
	}{
		{"newer edit of the same file", func(t *testing.T, f *realCheckoutMutationFixture) {
			edit(t, f, "edit.go", "func New()", "func Renamed()")
		}, mutationGraphSuperseded, []string{"repo/edit.go::Renamed"}},
		{"edit of another file", func(t *testing.T, f *realCheckoutMutationFixture) {
			edit(t, f, "other.go", "func Other() {}", "func Other() { Helper() }")
		}, mutationGraphFresh, []string{"repo/edit.go::New", "repo/other.go::Other"}},
		{"branch switch", func(t *testing.T, f *realCheckoutMutationFixture) {
			checkoutMutationGit(t, f.worktree, "switch", "--discard-changes", "switched")
		}, mutationGraphSuperseded, []string{"repo/switched.go::Switched"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, gate := newFixture(t)
			release := holdWorktreePublication(t, gate)
			first := edit(t, f, "edit.go", "func New() {}", "func New() { Helper() }")
			tc.overtake(t, f)

			var callers []string
			var freshness map[string]any
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				callers, freshness = freshCallers(t, f)
			}()
			select {
			case <-answered:
				t.Fatalf("answered before the checkout published: callers=%v freshness=%+v", callers, freshness)
			case <-time.After(500 * time.Millisecond):
			}
			release()
			<-answered
			require.Equal(t, tc.callers, callers, "%+v", freshness)
			require.Equal(t, true, freshness["fresh"], "%+v", freshness)
			require.NotContains(t, freshness, "pending_files")

			require.Eventually(t, func() bool {
				status := f.mutationStatus(t, f.worktree, f.worktree, first)
				return status["graph_status"] == tc.first
			}, 20*time.Second, 10*time.Millisecond, "the first receipt did not end %s", tc.first)
			// The ended receipt leaves no gap behind: this read has nothing to wait for.
			callers, freshness = freshCallers(t, f)
			require.Equal(t, tc.callers, callers)
			require.Equal(t, true, freshness["fresh"], "%+v", freshness)
		})
	}

	t.Run("the later publication fails", func(t *testing.T) {
		f, gate := newFixture(t)
		release := holdWorktreePublication(t, gate)
		edit(t, f, "edit.go", "func New() {}", "func New() { Helper() }")
		edit(t, f, "edit.go", "func New()", "func Renamed()")
		failCheckoutIngest(t, f)
		release()
		callers, freshness := freshCallers(t, f)
		require.Equal(t, false, freshness["fresh"], "callers=%v freshness=%+v", callers, freshness)
		require.Equal(t, freshReasonPublicationFailed, freshness["fresh_reason"], "%+v", freshness)
	})
}

// failCheckoutIngest makes every later publication of the fixture fail.
func failCheckoutIngest(t *testing.T, f *realCheckoutMutationFixture) {
	t.Helper()
	raw, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	_, err = raw.Exec(`CREATE TRIGGER fail_ingest BEFORE INSERT ON view_generations
		BEGIN SELECT RAISE(ABORT, 'injected ingest failure'); END`)
	require.NoError(t, err)
}
