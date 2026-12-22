package semantic

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrApplyWithdrawn reports a write or provider call refused because its
// repository's enrichment was withdrawn.
var ErrApplyWithdrawn = errors.New("semantic: enrichment withdrawn for a repository being removed")

// ApplyFence lets the owner of a repository withdraw an enrichment pass's
// right to write to the graph without waiting for the pass's compute. A
// repository teardown withdraws it before purging the repository, so an
// enrichment pass that is still computing (a go/packages load, an LSP sweep)
// cannot write the repository's nodes and edges back after the purge.
//
// A fenced pass runs under Context. Each of its graph writes is admitted:
// one made while holding the store's resolve mutex through BeginApply, which
// never blocks, and any other through AdmitApply. Withdraw waits only for the
// writes already admitted, never for the pass's compute, and never for
// another pass's hold on the resolve mutex.
type ApplyFence struct {
	ctx    context.Context
	cancel context.CancelFunc

	writers  sync.RWMutex
	withdraw sync.Once

	superseded atomic.Bool
}

type applyFenceKey struct{}

// NewApplyFence returns an open fence.
func NewApplyFence() *ApplyFence {
	ctx, cancel := context.WithCancel(context.Background())
	f := &ApplyFence{cancel: cancel}
	f.ctx = context.WithValue(ctx, applyFenceKey{}, f)
	return f
}

// Context is the parent context for a fenced pass. Withdraw cancels it, so
// the pass's compute stops at its next cancellation check, and it carries the
// fence to BeginApply, AdmitApply and ApplyFenced.
func (f *ApplyFence) Context() context.Context { return f.ctx }

// Withdrawn reports whether Withdraw has started.
func (f *ApplyFence) Withdrawn() bool { return f.ctx.Err() != nil }

// Withdraw cancels the fence and returns once no write of the pass can still
// land: admitted writes have finished and every later one is refused. It is
// idempotent; a concurrent call waits for the first.
func (f *ApplyFence) Withdraw() {
	f.withdraw.Do(func() {
		f.cancel()
		// An empty critical section: the barrier that waits out the writes
		// admitted before the cancel above.
		f.writers.Lock()
		f.writers.Unlock() //nolint:staticcheck // barrier
	})
}

// Supersede records that the teardown which withdrew f did not commit and its
// owner replaced f with a fresh fence: the repository is still tracked, so a
// pass f withdrew was cancelled, not removed with its repository. Every
// indexer that shares f sees it, including one a re-index has replaced.
func (f *ApplyFence) Supersede() { f.superseded.Store(true) }

// Superseded reports whether Supersede was called.
func (f *ApplyFence) Superseded() bool { return f.superseded.Load() }

func applyFenceFrom(ctx context.Context) *ApplyFence {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(applyFenceKey{}).(*ApplyFence)
	return f
}

func noRelease() {}

// BeginApply admits one write made while the caller holds the store's
// resolve mutex. It never blocks, so it cannot invert against a write that
// waits for the mutex inside AdmitApply. When ok, the caller writes and then
// calls release; otherwise it must not write. A context without a fence is
// always admitted.
func BeginApply(ctx context.Context) (release func(), ok bool) {
	f := applyFenceFrom(ctx)
	if f == nil {
		return noRelease, true
	}
	// A failed TryRLock means a withdrawal holds or waits for the write side.
	if !f.writers.TryRLock() {
		return nil, false
	}
	if f.Withdrawn() {
		f.writers.RUnlock()
		return nil, false
	}
	return f.writers.RUnlock, true
}

// AdmitApply runs write unless ctx's fence has been withdrawn, and reports
// whether it ran. Withdraw waits for an admitted write. It may block, so it
// must not be called while holding the store's resolve mutex: use BeginApply
// there. A context without a fence always runs write.
func AdmitApply(ctx context.Context, write func()) bool {
	f := applyFenceFrom(ctx)
	if f == nil {
		write()
		return true
	}
	f.writers.RLock()
	defer f.writers.RUnlock()
	if f.Withdrawn() {
		return false
	}
	write()
	return true
}

// admitLegacyEnrich runs a provider entry point that takes no context inside
// ctx's fence. Such a provider cannot see a withdrawal, so the withdrawal
// waits for the call instead of racing its writes.
func admitLegacyEnrich(ctx context.Context, call func() (*EnrichResult, error)) (*EnrichResult, error) {
	var result *EnrichResult
	var err error
	if !AdmitApply(ctx, func() { result, err = call() }) {
		return nil, ErrApplyWithdrawn
	}
	return result, err
}
