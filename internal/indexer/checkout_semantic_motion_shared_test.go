package indexer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

type motionContextProvider struct {
	*checkoutEnrichSpy
	started     chan context.Context
	canceled    chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	calls       atomic.Int32
	generation  atomic.Int64
}

func newMotionContextProvider(t *testing.T, c *CheckoutCoordinator) *motionContextProvider {
	t.Helper()
	p := &motionContextProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, started: make(chan context.Context, 1), canceled: make(chan struct{}), release: make(chan struct{})}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, CheckoutLSPMaxWorkspaces: 4,
		Providers: []semantic.ProviderConfig{{Name: "checkout-spy", Languages: []string{"go"}, Priority: 1, Enabled: true}}}, zap.NewNop())
	mgr.RegisterProvider(p)
	c.builder.Semantic = mgr
	t.Cleanup(func() { p.unblock(); _ = mgr.Close() })
	return p
}

func (p *motionContextProvider) unblock() { p.releaseOnce.Do(func() { close(p.release) }) }

func (p *motionContextProvider) EnrichRepoContext(ctx context.Context, g graph.Store, _, root string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	p.calls.Add(1)
	p.generation.Store(g.(interface{ ViewGeneration() int64 }).ViewGeneration())
	p.started <- ctx
	select {
	case <-ctx.Done():
		close(p.canceled)
		// The coordinator must drain the actual provider before retrying or
		// publishing, even after the cooperative cancellation was observed.
		<-p.release
		return nil, ctx.Err()
	case <-p.release:
		return p.Enrich(g, root)
	}
}

func semanticMotionReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("semantic motion barrier did not finish")
		var zero T
		return zero
	}
}

func semanticMotionCycle(t *testing.T, c *CheckoutCoordinator, ctx context.Context, p *motionContextProvider) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); c.cycle(ctx) }()
	t.Cleanup(func() { p.unblock(); semanticMotionReceive(t, done) })
	return done
}
