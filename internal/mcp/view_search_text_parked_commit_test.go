//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/indexer"
)

// TestFirstTextSearchFindsACommitMadeWhileParked: nothing follows the HEAD of a
// worktree without a coordinator, so a commit made in a terminal is first seen
// by the next request. When that request is a search_text, it finds the
// committed text instead of being refused.
func TestFirstTextSearchFindsACommitMadeWhileParked(t *testing.T) {
	const marker = "zephyr-committed-while-parked"
	commitThenSearch := func(t *testing.T, stack *worktreeSearchStack) {
		t.Helper()
		refWriteFiles(t, stack.worktree, map[string]string{
			"later.go": "package repo\n\n// " + marker + "\nfunc Later() {}\n",
		})
		refGit(t, stack.worktree, "add", "later.go")
		refGit(t, stack.worktree, "commit", "-m", "later")
		if got := stack.search(t, stack.worktree, marker); len(got) != 1 || got[0] != "repo/later.go" {
			t.Fatalf("the first search after the commit answered %v, want repo/later.go", got)
		}
	}

	t.Run("after a restart", func(t *testing.T) {
		commitThenSearch(t, newWorktreeSearchStack(t).restartDormant(t))
	})

	// A search shortly before the park leaves its index behind for the next
	// coordinator, so the first search waits for that one.
	// (More than 32 uncommitted files would be read one by one, which takes
	// longer than a search waits.)
	for _, uncommitted := range []int{0, 30} {
		t.Run(fmt.Sprintf("parked after a search with %d uncommitted files", uncommitted), func(t *testing.T) {
			var ahead atomic.Int64
			parkMinutes, releaseDays := 1, 0
			stack := newWorktreeSearchStack(t).restartDormant(t, func(cfg *indexer.CheckoutLifecycleConfig) {
				cfg.Clock = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
				cfg.Idle = indexer.IdleCheckoutConfig{CoordinatorMinutes: &parkMinutes, CheckoutDays: &releaseDays}
			})
			files := make(map[string]string, uncommitted)
			for i := range uncommitted {
				files[fmt.Sprintf("draft_%03d.go", i)] = fmt.Sprintf("package repo\n\nfunc Draft%03d() {}\n", i)
			}
			refWriteFiles(t, stack.worktree, files)
			if got := stack.search(t, stack.worktree, "func Keeper"); len(got) != 1 || got[0] != "repo/keep.go" {
				t.Fatalf("fixture: the search before the park answered %v, want repo/keep.go", got)
			}
			// A busy coordinator is not parked; the next pass tries it again.
			for deadline := time.Now().Add(30 * time.Second); stack.lifecycle.LiveCoordinators("") > 0; {
				if time.Now().After(deadline) {
					t.Fatal("fixture: the worktree was never idle enough to be parked")
				}
				ahead.Add(int64(time.Minute))
				if _, err := stack.lifecycle.ReleaseIdleCheckouts(context.Background()); err != nil {
					t.Fatalf("park the idle worktree: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			commitThenSearch(t, stack)
		})
	}
}
