package gitcmd

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// The limiter's weight follows the host's CPUs, not the daemon's GOMAXPROCS:
// at GOMAXPROCS=1 a second git child still starts while one is running.
func TestGitLimiterAtGOMAXPROCSOneAdmitsTwoConcurrentChildren(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("a single-CPU host has a weight of one by design")
	}
	t.Setenv(concurrencyEnv, "")
	previous := runtime.GOMAXPROCS(1)
	t.Cleanup(func() {
		runtime.GOMAXPROCS(previous)
		SetConcurrency(int(defaultConcurrency()))
	})
	SetConcurrency(int(defaultConcurrency()))
	if got := defaultConcurrency(); got < 2 {
		t.Fatalf("weight at GOMAXPROCS=1 on %d CPUs = %d, want at least 2", runtime.NumCPU(), got)
	}

	// Hold one slot the way a running git child does, then run another.
	if err := gitSlots.acquire(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	defer gitSlots.release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := Run(ctx, t.TempDir(), "--version"); err != nil {
		t.Fatalf("a second git child did not start while one slot was held: %v", err)
	}
}

// GORTEX_GIT_CONCURRENCY overrides the weight; a malformed value is ignored.
func TestGitLimiterWeightIsEnvOverridable(t *testing.T) {
	t.Setenv(concurrencyEnv, "3")
	if got := defaultConcurrency(); got != 3 {
		t.Fatalf("weight with %s=3 is %d", concurrencyEnv, got)
	}
	t.Setenv(concurrencyEnv, "zero")
	if got := defaultConcurrency(); got < 1 || got > maxDefaultConcurrency {
		t.Fatalf("a malformed override gave weight %d", got)
	}
}

type gitSlotGrant struct {
	name    string
	release chan struct{}
}

func holdGitSlots(t *testing.T, slots int) (context.Context, func(), chan gitSlotGrant) {
	t.Helper()
	SetConcurrency(slots)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for range slots {
		if err := gitSlots.acquire(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, gitSlots.release, make(chan gitSlotGrant, 102)
}

func queueGitSlot(ctx context.Context, name string, grants chan<- gitSlotGrant) {
	go func() {
		if err := gitSlots.acquire(ctx, ""); err != nil {
			return
		}
		defer gitSlots.release()
		grant := gitSlotGrant{name: name, release: make(chan struct{})}
		grants <- grant
		select {
		case <-grant.release:
		case <-ctx.Done():
		}
	}()
	synctest.Wait()
}

func awaitGitSlot(t *testing.T, grants <-chan gitSlotGrant, want string) func() {
	t.Helper()
	select {
	case grant := <-grants:
		if grant.name != want {
			t.Fatalf("admitted %s, want %s", grant.name, want)
		}
		return func() { close(grant.release) }
	case <-time.After(50 * time.Millisecond):
		t.Fatalf("%s was not admitted within 50 ms of release", want)
		return nil
	}
}

func TestGitcmdInteractiveServedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, grants := holdGitSlots(t, 1)
		queueGitSlot(ctx, "background", grants)
		queueGitSlot(WithClass(ctx, Interactive), "interactive", grants)
		release()
		awaitGitSlot(t, grants, "interactive")()
		awaitGitSlot(t, grants, "background")()
	})
}

func TestGitcmdBackgroundFairnessPerCheckout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, grants := holdGitSlots(t, 1)
		checkoutA := WithCheckout(ctx, "a")
		for i := range 100 {
			queueGitSlot(checkoutA, fmt.Sprintf("a-%d", i), grants)
		}
		queueGitSlot(WithCheckout(ctx, "b"), "b", grants)
		release()
		awaitGitSlot(t, grants, "a-0")()
		awaitGitSlot(t, grants, "b")()
		awaitGitSlot(t, grants, "a-1")()
	})
}

func TestGitcmdBackgroundAging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, grants := holdGitSlots(t, 1)
		queueGitSlot(ctx, "background-1", grants)
		queueGitSlot(ctx, "background-2", grants)
		queueGitSlot(WithClass(ctx, Interactive), "interactive-1", grants)
		queueGitSlot(WithClass(ctx, Interactive), "interactive-2", grants)
		release()
		first := awaitGitSlot(t, grants, "interactive-1")

		// Once the wait bound passes, background makes progress even
		// while interactive work is still queued.
		queueGitSlot(WithClass(ctx, Interactive), "interactive-3", grants)
		time.Sleep(2 * time.Second)
		first()
		awaitGitSlot(t, grants, "background-1")()
		awaitGitSlot(t, grants, "interactive-2")()
		awaitGitSlot(t, grants, "background-2")()
		awaitGitSlot(t, grants, "interactive-3")()
	})
}

func TestGitcmdResizePreservesHeldSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, grants := holdGitSlots(t, 2)
		SetConcurrency(1)
		queueGitSlot(ctx, "waiting", grants)
		release()
		synctest.Wait()
		if len(grants) != 0 {
			release()
			t.Fatal("resizing admitted a new caller while a held slot still filled the limit")
		}
		release()
		awaitGitSlot(t, grants, "waiting")()
	})
}

func TestGitcmdCanceledHandoffReturnsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, release, grants := holdGitSlots(t, 1)
		canceled, cancel := context.WithCancel(WithClass(ctx, Interactive))
		defer cancel()
		queueGitSlot(canceled, "canceled", grants)
		queueGitSlot(ctx, "background", grants)
		cancel()
		release()
		awaitGitSlot(t, grants, "background")()
	})
}
