//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/search/trigram"
)

func TestCheckoutSearcherRejectsFullBuildAfterRouteWithdrawal(t *testing.T) {
	const marker = "routed-checkout-marker"
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	worktreeWrite(t, f.worktree, "island.go", builderTreeA()["island.go"]+"\n// "+marker+"\n")
	coordinatorReconcile(t, c)
	route := f.route()
	require.Positive(t, route.DirtyGenerationID)
	require.Empty(t, c.textSearchStats().Rebuilds)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(func() {
		cancel()
		resume()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("checkout search did not join after releasing the builder")
		}
	})

	var result *trigram.Searcher
	var buildErr error
	go func() {
		defer close(done)
		result, buildErr = c.textSearcherAttempt(ctx, false, func(root string, paths []string) *trigram.Searcher {
			close(started)
			<-release
			return trigram.Build(root, paths)
		})
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("the cold search returned before the builder started: %v", buildErr)
	case <-ctx.Done():
		t.Fatal("the cold search did not reach the builder")
	}

	epoch := route.RouteEpoch
	require.NoError(t, c.clearDirtySlot(ctx, &route))
	withdrawn := f.route()
	require.Zero(t, withdrawn.DirtyGenerationID)
	require.Greater(t, withdrawn.RouteEpoch, epoch)
	resume()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the cold search did not finish after releasing the builder")
	}

	require.ErrorIs(t, buildErr, errCheckoutTextUnavailable)
	require.Nil(t, result)
	c.textMu.Lock()
	cached, key, flight := c.textIndex, c.textKey, c.textState.buildDone
	c.textMu.Unlock()
	require.Nil(t, cached)
	require.Empty(t, key)
	require.Nil(t, flight)
	require.Empty(t, c.textSearchStats().Rebuilds)

	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	query := CheckoutTextQuery{CheckoutID: f.checkoutID, Query: marker}
	matches, served, err := lifecycle.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.False(t, served)
	require.Empty(t, matches)

	coordinatorReconcile(t, c)
	require.Positive(t, f.route().DirtyGenerationID)
	matches, served, err = lifecycle.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, []string{"island.go"}, grepPaths(matches))
	require.Equal(t, map[string]int{textRebuildFirstUse: 1}, c.textSearchStats().Rebuilds)
}

// checkoutTextObservedWait is used only by the actual wait helper. Observing
// Done here proves the waiter has entered its select, without a clock or a
// dependency on the earlier catalog lookups.
type checkoutTextObservedWait struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (ctx *checkoutTextObservedWait) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func TestCheckoutSearcherCanceledWaiterKeepsFullBuildOwner(t *testing.T) {
	const marker = "single-flight-checkout-marker"
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	worktreeWrite(t, f.worktree, "island.go", builderTreeA()["island.go"]+"\n// "+marker+"\n")
	coordinatorReconcile(t, c)
	require.Positive(t, f.route().DirtyGenerationID)

	started := make(chan struct{})
	release := make(chan struct{})
	ownerDone := make(chan struct{})
	waiterDone := make(chan struct{})
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(func() {
		cancel()
		resume()
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		for _, done := range []<-chan struct{}{ownerDone, waiterDone} {
			select {
			case <-done:
			case <-timeout.C:
				t.Error("checkout build owner or waiter did not join")
				return
			}
		}
	})

	var owner *trigram.Searcher
	var ownerErr error
	go func() {
		defer close(ownerDone)
		owner, ownerErr = c.textSearcherAttempt(ctx, false, func(root string, paths []string) *trigram.Searcher {
			close(started)
			<-release
			return trigram.Build(root, paths)
		})
	}()
	waitCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	wait := &checkoutTextObservedWait{Context: waitCtx, entered: make(chan struct{})}
	admitWaiter := make(chan struct{})
	var chosen <-chan struct{}
	var waiterErr error
	go func() {
		defer close(waiterDone)
		select {
		case <-admitWaiter:
		case <-ctx.Done():
			return
		}
		c.textMu.Lock()
		chosen = c.textState.buildDone
		if chosen == nil {
			c.textMu.Unlock()
			return
		}
		waiterErr = c.waitCheckoutTextBuild(wait, chosen)
	}()

	select {
	case <-started:
	case <-ownerDone:
		t.Fatalf("the owner returned before its builder started: %v", ownerErr)
	case <-ctx.Done():
		t.Fatal("the owner did not reach its builder")
	}
	close(admitWaiter)
	select {
	case <-wait.entered:
	case <-waiterDone:
		t.Fatal("the waiter returned before it joined the full-build wait")
	case <-ctx.Done():
		t.Fatal("the waiter did not reach the full-build wait")
	}
	if c.textMu.TryLock() {
		sameFlight := c.textState.buildDone == chosen
		c.textMu.Unlock()
		require.True(t, sameFlight, "the waiter must select the real held owner's token")
	} else {
		t.Error("the waiter held textMu while its owner was still building")
	}

	cancelWaiter()
	select {
	case <-waiterDone:
		require.ErrorIs(t, waiterErr, context.Canceled)
	case <-ctx.Done():
		t.Fatal("the canceled waiter did not leave the held owner")
	}
	select {
	case <-ownerDone:
		t.Fatal("canceling the waiter completed the held owner")
	default:
	}
	resume()
	select {
	case <-ownerDone:
	case <-ctx.Done():
		t.Fatal("the owner did not finish after releasing the builder")
	}
	require.NoError(t, ownerErr)
	require.NotNil(t, owner)
	require.Equal(t, []string{"island.go"}, grepPaths(owner.Grep(marker, 0)))
	reused, err := c.textSearcher(t.Context())
	require.NoError(t, err)
	require.Same(t, owner, reused)
	require.Equal(t, map[string]int{textRebuildFirstUse: 1}, c.textSearchStats().Rebuilds)
}
