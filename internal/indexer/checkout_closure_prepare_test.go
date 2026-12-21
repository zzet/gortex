//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
)

// closurePrepSpy is a semantic provider that records closure preparations and
// holds each one until release is closed.
type closurePrepSpy struct {
	*checkoutEnrichSpy
	mu        sync.Mutex
	calls     [][]string
	prepRoots []string
	scopes    []semantic.CheckoutCompilerScope
	started   chan struct{}
	draining  chan struct{} // when set, hold cancellation cleanup until release
	release   chan struct{}
}

func (s *closurePrepSpy) PrepareCheckoutClosure(ctx context.Context, root string, files []string, scope semantic.CheckoutCompilerScope) string {
	s.mu.Lock()
	s.calls = append(s.calls, append([]string(nil), files...))
	s.prepRoots = append(s.prepRoots, root)
	s.scopes = append(s.scopes, scope)
	s.mu.Unlock()
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		if s.draining != nil {
			close(s.draining)
			<-s.release
		}
	}
	return "listed"
}

func (s *closurePrepSpy) recorded() ([][]string, []string, []semantic.CheckoutCompilerScope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.calls...), append([]string(nil), s.prepRoots...), append([]semantic.CheckoutCompilerScope(nil), s.scopes...)
}

func newClosurePrepManager(t *testing.T) (*semantic.Manager, *closurePrepSpy) {
	t.Helper()
	spy := &closurePrepSpy{checkoutEnrichSpy: &checkoutEnrichSpy{}, started: make(chan struct{}, 8), release: make(chan struct{})}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, CheckoutLSPMaxWorkspaces: 4, Providers: []semantic.ProviderConfig{{Name: "checkout-spy", Languages: []string{"go"}, Priority: 1, Enabled: true}}}, zap.NewNop())
	mgr.RegisterProvider(spy)
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr, spy
}

func closurePrepCoordinator(t *testing.T) (*CheckoutCoordinator, *closurePrepSpy, string) {
	t.Helper()
	root := t.TempDir()
	mgr, spy := newClosurePrepManager(t)
	lifetime, cancel := context.WithCancel(context.Background())
	c := &CheckoutCoordinator{
		checkoutID:     "closure-prep",
		root:           root,
		builder:        &SparseGenerationBuilder{Semantic: mgr},
		lifetime:       lifetime,
		cancelLifetime: cancel,
	}
	t.Cleanup(func() {
		cancel()
		require.NoError(t, c.waitClosurePreparation(context.Background()))
	})
	return c, spy, root
}

func waitClosurePrep(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for closure preparation")
	}
}

// A cycle deferred for byte demand hands the Go files of the waiting batches
// to the semantic providers, one preparation at a time; a deferral while one
// runs repeats it once, with the tickets then waiting.
func TestByteDemandDeferralPreparesWaitingBatchClosure(t *testing.T) {
	c, spy, root := closurePrepCoordinator(t)
	a, b := filepath.Join(root, "pkg", "a.go"), filepath.Join(root, "pkg", "b.go")
	c.refreshWaiters = map[uint64]*checkoutRefreshRequest{
		1: {batchFiles: []CheckoutBatchFile{{Path: b}, {Path: filepath.Join(root, "README.md")}, {Path: filepath.Join(root, "pkg", "gone.go"), Absent: true}}},
		2: {batchFiles: []CheckoutBatchFile{{Path: a}}},
	}

	c.deferByteDemandCycle()
	waitClosurePrep(t, spy.started)
	other := filepath.Join(root, "other", "c.go")
	c.refreshMu.Lock()
	c.refreshWaiters[3] = &checkoutRefreshRequest{batchFiles: []CheckoutBatchFile{{Path: other}}}
	c.refreshMu.Unlock()
	c.deferByteDemandCycle()
	c.deferByteDemandCycle()
	close(spy.release)
	waitClosurePrep(t, spy.started)
	require.NoError(t, c.waitClosurePreparation(t.Context()))

	calls, roots, scopes := spy.recorded()
	require.Equal(t, [][]string{{a, b}, {other, a, b}}, calls, "Go files only, sorted; one repeat for both later deferrals")
	require.Equal(t, []string{root, root}, roots)
	for _, scope := range scopes {
		require.True(t, scope.HandleRoots)
		require.True(t, scope.TypecheckCache)
	}
}

// A waiting batch that changes a module manifest leads to a whole-module
// load, so nothing is prepared; neither is anything without a waiting batch
// or after the coordinator closed.
func TestByteDemandDeferralSkipsClosurePreparation(t *testing.T) {
	c, spy, root := closurePrepCoordinator(t)
	close(spy.release)

	c.deferByteDemandCycle()
	require.NoError(t, c.waitClosurePreparation(t.Context()))
	c.refreshWaiters = map[uint64]*checkoutRefreshRequest{
		1: {batchFiles: []CheckoutBatchFile{{Path: filepath.Join(root, "pkg", "a.go")}, {Path: filepath.Join(root, "go.mod")}}},
	}
	c.deferByteDemandCycle()
	require.NoError(t, c.waitClosurePreparation(t.Context()))
	calls, _, _ := spy.recorded()
	require.Empty(t, calls)

	c.refreshWaiters[1] = &checkoutRefreshRequest{batchFiles: []CheckoutBatchFile{{Path: filepath.Join(root, "pkg", "a.go")}}}
	c.cancelLifetime()
	c.deferByteDemandCycle()
	require.NoError(t, c.waitClosurePreparation(t.Context()))
	calls, _, _ = spy.recorded()
	require.Empty(t, calls, "a closed coordinator prepares nothing")
}

func TestCheckoutCoordinatorCloseDeadlineDuringClosurePreparation(t *testing.T) {
	mgr, spy := newClosurePrepManager(t)
	spy.draining = make(chan struct{})
	release := sync.OnceFunc(func() { close(spy.release) })
	defer release()
	f, c, l := newCheckoutMutationFixtureWith(t, func(b *SparseGenerationBuilder) { b.Semantic = mgr })
	batch, _ := beginTestPhysicalBatch(t, f, l)
	require.NoError(t, batch.Prepare(t.Context()))
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc Ready(){}\n")
	path := filepath.Join(f.worktree, "helper.go")
	_, err := batch.EnqueueBatchRefresh(t.Context(), []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
	require.NoError(t, err)

	// A second writer defers the cycle and starts preparation for the ticket.
	idle, _ := c.acquirePhysicalDemand()
	require.False(t, idle)
	c.cycle(t.Context())
	c.decrementByteDemand()
	batch.Close()
	waitClosurePrep(t, spy.started)
	c.Cancel()
	waitClosurePrep(t, spy.draining)

	// Both waits must expire: the first deadline must not detach the worker.
	result := make(chan error, 1)
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		go func() { result <- c.CloseContext(ctx) }()
		select {
		case err := <-result:
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("CloseContext blocked past its deadline on canceled closure preparation")
		}
	}
	release()
	require.NoError(t, c.CloseContext(t.Context()))
}
