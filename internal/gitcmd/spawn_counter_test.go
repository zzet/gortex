package gitcmd

import (
	"context"
	"sync/atomic"
	"testing"
)

// A counter carried on the context sees exactly the Git processes started
// with that context, and a context derived from it still counts.
func TestWithSpawnCounterCountsOnlyItsOwnSpawns(t *testing.T) {
	withFakeGit(t, "exit 0\n")
	var mine atomic.Int64
	ctx := WithSpawnCounter(context.Background(), &mine)
	if _, err := Run(ctx, "", "rev-parse", "--absolute-git-dir"); err != nil {
		t.Fatal(err)
	}
	derived, cancel := context.WithCancel(WithClass(ctx, Interactive))
	defer cancel()
	if _, err := Run(derived, "", "worktree", "list", "--porcelain", "-z"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), "", "rev-parse", "--absolute-git-dir"); err != nil {
		t.Fatal(err)
	}
	if got := mine.Load(); got != 2 {
		t.Fatalf("counted %d spawns, want the 2 started with the counting context", got)
	}
}

// Counting adds no allocation to the spawn path.
func TestCountSpawnDoesNotAllocate(t *testing.T) {
	var counter atomic.Int64
	ctx := WithClass(WithSpawnCounter(context.Background(), &counter), Interactive)
	if allocs := testing.AllocsPerRun(100, func() { countSpawn(ctx) }); allocs != 0 {
		t.Fatalf("countSpawn allocates %.1f times per call", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { countSpawn(context.Background()) }); allocs != 0 {
		t.Fatalf("countSpawn without a counter allocates %.1f times per call", allocs)
	}
}
