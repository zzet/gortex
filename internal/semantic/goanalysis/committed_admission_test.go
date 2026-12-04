package goanalysis

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/semantic"
)

// committedContext is the context of a committed tree's pass whose preempt
// cancels it, as the manager builds it.
func committedContext(t *testing.T) (context.Context, *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(nil) })
	preempted := &atomic.Int32{}
	scope := semantic.CheckoutCompilerScope{Committed: true, Preempt: func() {
		preempted.Add(1)
		cancel(semantic.ErrCommittedPassPreempted)
	}}
	return semantic.WithCheckoutCompilerScope(ctx, scope), preempted
}

// An edit's load that finds the admission held by a committed tree's pass
// ends that pass and takes the admission as soon as the pass lets it go.
func TestEditLoadOvertakesACommittedPass(t *testing.T) {
	provider := &Provider{heavyGate: make(chan struct{}, 1), largeGate: make(chan struct{}, 1)}
	committedCtx, preempted := committedContext(t)
	releaseCommitted, err := provider.acquireHeavy(committedCtx, true)
	if err != nil {
		t.Fatalf("committed acquire: %v", err)
	}
	// The committed pass lets its admission go when its context ends, as a
	// cancelled load does.
	go func() {
		<-committedCtx.Done()
		releaseCommitted()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := provider.acquireHeavy(ctx, false)
	if err != nil {
		t.Fatalf("the edit's load waited behind the committed pass: %v", err)
	}
	release()
	if preempted.Load() != 1 {
		t.Errorf("preempted %d times, want 1", preempted.Load())
	}
	if cause := context.Cause(committedCtx); cause != semantic.ErrCommittedPassPreempted {
		t.Errorf("committed pass cause %v, want %v", cause, semantic.ErrCommittedPassPreempted)
	}
}

// A load that finds the admission free preempts nothing.
func TestFreeAdmissionPreemptsNothing(t *testing.T) {
	provider := &Provider{heavyGate: make(chan struct{}, 2), largeGate: make(chan struct{}, 1)}
	committedCtx, preempted := committedContext(t)
	releaseCommitted, err := provider.acquireHeavy(committedCtx, true)
	if err != nil {
		t.Fatalf("committed acquire: %v", err)
	}
	defer releaseCommitted()
	release, err := provider.acquireHeavy(context.Background(), false)
	if err != nil {
		t.Fatalf("edit acquire: %v", err)
	}
	release()
	if preempted.Load() != 0 {
		t.Errorf("a free admission preempted the committed pass %d times", preempted.Load())
	}
}

// A committed pass queued for the admission before an edit's load gives it
// back when it gets it while the edit's load waits: the edit's load found
// nothing to preempt (the pass was queued, not holding), so the pass must
// not keep what the queue order handed it.
func TestCommittedPassGivesWayToAWaitingEdit(t *testing.T) {
	provider := &Provider{heavyGate: make(chan struct{}, 1), largeGate: make(chan struct{}, 1)}
	holder, err := provider.acquireHeavy(context.Background(), false)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	committedCtx, preempted := committedContext(t)
	committedDone := make(chan func(), 1)
	go func() {
		release, err := provider.acquireHeavy(committedCtx, false)
		if err != nil {
			t.Errorf("committed acquire: %v", err)
		}
		committedDone <- release
	}()
	// Let the committed pass queue on the admission first.
	time.Sleep(50 * time.Millisecond)
	editDone := make(chan func(), 1)
	go func() {
		release, err := provider.acquireHeavy(context.Background(), false)
		if err != nil {
			t.Errorf("edit acquire: %v", err)
		}
		editDone <- release
	}()
	for provider.committed.interactive.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	holder()
	select {
	case release := <-editDone:
		release()
	case release := <-committedDone:
		release()
		t.Fatal("the committed pass kept the admission while an edit's load waited for it")
	case <-time.After(5 * time.Second):
		t.Fatal("neither load was admitted")
	}
	select {
	case release := <-committedDone:
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("the committed pass was never admitted after the edit")
	}
	if preempted.Load() != 0 {
		t.Errorf("a pass that held nothing was preempted %d times", preempted.Load())
	}
}

func TestCommittedPassCapsParallelismAndSkipsWarmupPreemption(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	p.warm.quiet = 10 * time.Millisecond
	p.warm.poll = 10 * time.Millisecond
	t.Cleanup(func() { _ = p.Close() })

	var (
		mu             sync.Mutex
		committedFlags []string
		normalFlags    []string
	)
	warmupStarted := make(chan struct{})
	warmupCanceled := make(chan struct{})
	warmupRelease := make(chan struct{})
	var warmupOnce sync.Once

	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if warmupListingFlags(cfg) {
			startedFirst := false
			warmupOnce.Do(func() {
				startedFirst = true
				close(warmupStarted)
			})
			if startedFirst {
				select {
				case <-cfg.Context.Done():
					close(warmupCanceled)
					return nil, cfg.Context.Err()
				case <-warmupRelease:
					return packages.Load(cfg, patterns...)
				}
			}
			return packages.Load(cfg, patterns...)
		}
		if cfg.Mode&packages.NeedTypes != 0 {
			mu.Lock()
			if len(cfg.BuildFlags) > 0 && strings.HasPrefix(cfg.BuildFlags[0], "-p=") {
				committedFlags = slices.Clone(cfg.BuildFlags)
			} else {
				normalFlags = slices.Clone(cfg.BuildFlags)
			}
			mu.Unlock()
			return nil, nil
		}
		return packages.Load(cfg, patterns...)
	}

	require.Equal(t, warmupOutcomeStarted, p.WarmCheckoutCompiler(root, cachedScope))
	select {
	case <-warmupStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("warm-up listing did not start")
	}

	// Committed pass with Preempt == nil must still cap -p, include -trimpath
	// and -buildvcs=false, omit -toolexec, and NOT preempt the active warm-up.
	committedCtx := semantic.WithCheckoutCompilerScope(context.Background(), semantic.CheckoutCompilerScope{Committed: true})
	_, err := p.loadCompilerProgram(committedCtx, root, nil, "./...")
	require.NoError(t, err)

	mu.Lock()
	gotCommitted := slices.Clone(committedFlags)
	mu.Unlock()
	wantCommitted := []string{"-p=" + strconv.Itoa(backgroundBuildParallelism()), "-trimpath", "-buildvcs=false"}
	require.Equal(t, wantCommitted, gotCommitted)
	for _, flag := range gotCommitted {
		require.False(t, strings.HasPrefix(flag, "-toolexec="), "committed pass must not use -toolexec: %v", gotCommitted)
	}

	select {
	case <-warmupCanceled:
		t.Fatal("committed loadCompilerProgram preempted active warm-up")
	case <-time.After(100 * time.Millisecond):
	}
	require.Equal(t, 0, warmupStatus(p, root).Preemptions)

	// Non-committed loadCompilerProgram passes -trimpath and -buildvcs=false
	// without -p, and DOES preempt the active warm-up.
	_, err = p.loadCompilerProgram(context.Background(), root, nil, "./...")
	require.NoError(t, err)

	mu.Lock()
	gotNormal := slices.Clone(normalFlags)
	mu.Unlock()
	require.Equal(t, []string{"-trimpath", "-buildvcs=false"}, gotNormal)

	select {
	case <-warmupCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("non-committed loadCompilerProgram did not preempt active warm-up")
	}
	close(warmupRelease)
	status := waitWarm(t, p, root)
	require.GreaterOrEqual(t, status.Preemptions, 1)
}
