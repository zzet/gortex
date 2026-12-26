//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"
	"time"
)

// TestASymbolQuestionStartsADormantRoutedCheckout saves one file while the
// daemon is stopped and one after the restart, when nothing watches the
// worktree yet. Neither is in the route the restarted daemon answers from. The
// first question starts the worktree's coordinator, so both are found soon
// after, without a text search.
func TestASymbolQuestionStartsADormantRoutedCheckout(t *testing.T) {
	stack := newWorktreeSearchStack(t)
	stored := stack.dirtyGeneration(t)
	if err := stack.lifecycle.Close(); err != nil {
		t.Fatalf("stop the daemon: %v", err)
	}
	refWriteFiles(t, stack.worktree, map[string]string{"down.go": "package repo\n\nfunc SavedWhileDown() {}\n"})
	restarted := stack.restartDormant(t)
	refWriteFiles(t, stack.worktree, map[string]string{"unwatched.go": "package repo\n\nfunc SavedUnwatched() {}\n"})

	found := func(name string) bool {
		for _, result := range restarted.searchSymbols(t, stack.worktree, name).Results {
			if result.Name == name {
				return true
			}
		}
		return false
	}
	// This question has a symbol for an answer. One without would go on to
	// search the text, which starts the coordinator by itself.
	if !found("Keeper") {
		t.Fatal("the stored route does not answer")
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if current := restarted.dirtyGeneration(t); current > 0 && current != stored {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the question did not make anybody look at the worktree")
		}
	}
	for _, name := range []string{"SavedWhileDown", "SavedUnwatched"} {
		if !found(name) {
			t.Errorf("%s is not found after the worktree was looked at again", name)
		}
	}
	if live := restarted.lifecycle.LiveCoordinators(""); live != 1 {
		t.Errorf("%d live coordinators, want the one the question started", live)
	}
}
