//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestShadowAdmissionQueuesUntilRelease(t *testing.T) {
	budget := newShadowAdmissionBudget(1024, 1)
	first, err := budget.acquire(context.Background(), 512)
	if err != nil || first == nil {
		t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
	}

	type outcome struct {
		lease *shadowAdmissionLease
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		lease, acquireErr := budget.acquire(context.Background(), 512)
		result <- outcome{lease: lease, err: acquireErr}
	}()
	waitForShadowWaiters(t, budget, 1)
	select {
	case got := <-result:
		t.Fatalf("queued acquire completed before release: %+v", got)
	default:
	}

	first.Release()
	select {
	case got := <-result:
		if got.err != nil || got.lease == nil {
			t.Fatalf("queued acquire = (%v, %v), want lease, nil", got.lease, got.err)
		}
		got.lease.Release()
	case <-time.After(time.Second):
		t.Fatal("queued acquire did not resume after release")
	}
	assertShadowAdmissionIdle(t, budget)
}

func TestShadowAdmissionHardConcurrentCap(t *testing.T) {
	budget := newShadowAdmissionBudget(4096, 2)
	first, err := budget.acquire(context.Background(), 256)
	if err != nil || first == nil {
		t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
	}
	second, err := budget.acquire(context.Background(), 256)
	if err != nil || second == nil {
		t.Fatalf("second acquire = (%v, %v), want lease, nil", second, err)
	}

	thirdResult := make(chan *shadowAdmissionLease, 1)
	go func() {
		lease, _ := budget.acquire(context.Background(), 256)
		thirdResult <- lease
	}()
	waitForShadowWaiters(t, budget, 1)
	stats := budget.snapshot()
	if stats.active != 2 || stats.peakActive != 2 {
		t.Fatalf("active/peak = %d/%d, want 2/2", stats.active, stats.peakActive)
	}

	first.Release()
	third := <-thirdResult
	if third == nil {
		t.Fatal("third acquire returned nil after a slot was released")
	}
	second.Release()
	third.Release()
	assertShadowAdmissionIdle(t, budget)
}

func TestShadowAdmissionWeightedCapacity(t *testing.T) {
	budget := newShadowAdmissionBudget(1000, 2)
	first, err := budget.acquire(context.Background(), 700)
	if err != nil || first == nil {
		t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
	}

	result := make(chan *shadowAdmissionLease, 1)
	go func() {
		lease, _ := budget.acquire(context.Background(), 400)
		result <- lease
	}()
	waitForShadowWaiters(t, budget, 1)
	first.Release()
	second := <-result
	if second == nil {
		t.Fatal("weighted waiter returned nil after capacity was released")
	}
	second.Release()
	assertShadowAdmissionIdle(t, budget)
}

func TestShadowAdmissionCancellationRemovesWaiter(t *testing.T) {
	budget := newShadowAdmissionBudget(1024, 1)
	first, err := budget.acquire(context.Background(), 512)
	if err != nil || first == nil {
		t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, acquireErr := budget.acquire(ctx, 512)
		result <- acquireErr
	}()
	waitForShadowWaiters(t, budget, 1)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire error = %v, want context.Canceled", err)
	}
	stats := budget.snapshot()
	if stats.waiters != 0 || stats.active != 1 || stats.used != 512 {
		t.Fatalf("stats after cancellation = %+v, want only first lease charged", stats)
	}
	first.Release()
	assertShadowAdmissionIdle(t, budget)
}

func TestShadowAdmissionGrantCancellationRaceDoesNotLeak(t *testing.T) {
	for range 200 {
		budget := newShadowAdmissionBudget(1024, 1)
		first, err := budget.acquire(context.Background(), 512)
		if err != nil || first == nil {
			t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			lease, acquireErr := budget.acquire(ctx, 512)
			if lease != nil {
				lease.Release()
			}
			result <- acquireErr
		}()
		waitForShadowWaiters(t, budget, 1)
		go first.Release()
		cancel()
		if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("racing acquire error = %v, want nil or context.Canceled", err)
		}
		waitForShadowIdle(t, budget)
	}
}

func TestShadowAdmissionDisabledAndOversizedFallBack(t *testing.T) {
	for _, test := range []struct {
		name          string
		capacity      int64
		maxConcurrent int
		weight        int64
	}{
		{name: "zero capacity", capacity: 0, maxConcurrent: 1, weight: 1},
		{name: "zero slots", capacity: 1024, maxConcurrent: 0, weight: 1},
		{name: "oversized", capacity: 1024, maxConcurrent: 1, weight: 1025},
	} {
		t.Run(test.name, func(t *testing.T) {
			budget := newShadowAdmissionBudget(test.capacity, test.maxConcurrent)
			lease, err := budget.acquire(context.Background(), test.weight)
			if err != nil || lease != nil {
				t.Fatalf("fallback acquire = (%v, %v), want nil, nil", lease, err)
			}
			assertShadowAdmissionIdle(t, budget)
		})
	}
}

func TestShadowAdmissionReleaseIsIdempotent(t *testing.T) {
	budget := newShadowAdmissionBudget(1024, 1)
	lease, err := budget.acquire(context.Background(), 512)
	if err != nil || lease == nil {
		t.Fatalf("acquire = (%v, %v), want lease, nil", lease, err)
	}
	lease.Release()
	lease.Release()
	assertShadowAdmissionIdle(t, budget)
}

func TestShadowAdmissionIsProcessWideAcrossMultiIndexers(t *testing.T) {
	g := graph.New()
	reg := parser.NewRegistry()
	logger := zap.NewNop()
	first := NewMultiIndexer(g, reg, search.NewNull(), nil, logger)
	second := NewMultiIndexer(g, reg, search.NewNull(), nil, logger)
	standalone := New(g, reg, config.IndexConfig{}, logger)
	if first.shadowAdmission == nil || first.shadowAdmission != second.shadowAdmission ||
		first.shadowAdmission != standalone.shadowAdmission {
		t.Fatal("indexers do not share one process-wide shadow admission gate")
	}
}

func TestShadowAdmissionWeightRejectsPriorLargeRepoShape(t *testing.T) {
	weight := shadowAdmissionWeight(35_000, 0)
	if weight <= defaultShadowProcessBudgetBytes {
		t.Fatalf("35k-file shadow charge = %d, must exceed default 1 GiB budget", weight)
	}
}

func TestShadowAdmissionSetCapacityInPlacePropagation(t *testing.T) {
	orig := ProcessShadowBudgetBytes()
	t.Cleanup(func() {
		SetProcessShadowBudgetBytes(orig)
	})

	g := graph.New()
	reg := parser.NewRegistry()
	logger := zap.NewNop()
	mi := NewMultiIndexer(g, reg, search.NewNull(), nil, logger)
	standalone := New(g, reg, config.IndexConfig{}, logger)

	newCap := daemonShadowBudgetCeil
	if orig == newCap {
		newCap = defaultShadowProcessBudgetBytes + (256 << 20)
	}
	prev := SetProcessShadowBudgetBytes(newCap)
	if prev != orig {
		t.Fatalf("SetProcessShadowBudgetBytes(%d) prev = %d, want %d", newCap, prev, orig)
	}
	if mi.shadowAdmission != standalone.shadowAdmission || mi.shadowAdmission != processShadowAdmission {
		t.Fatal("existing indexers no longer share the identical processShadowAdmission pointer")
	}
	if got := ProcessShadowBudgetBytes(); got != newCap {
		t.Fatalf("ProcessShadowBudgetBytes() = %d, want %d", got, newCap)
	}
	if got := mi.shadowAdmission.snapshot().capacity; got != newCap {
		t.Fatalf("MultiIndexer shadowAdmission capacity = %d, want %d", got, newCap)
	}
	if got := standalone.shadowAdmission.snapshot().capacity; got != newCap {
		t.Fatalf("standalone Indexer shadowAdmission capacity = %d, want %d", got, newCap)
	}
}

func TestShadowAdmissionSetCapacityWakesAndRejectsWaiters(t *testing.T) {
	type outcome struct {
		lease *shadowAdmissionLease
		err   error
	}

	t.Run("raising capacity wakes fitting waiter", func(t *testing.T) {
		budget := newShadowAdmissionBudget(1000, 2)
		first, err := budget.acquire(context.Background(), 700)
		if err != nil || first == nil {
			t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
		}

		res := make(chan outcome, 1)
		go func() {
			lease, acquireErr := budget.acquire(context.Background(), 500)
			res <- outcome{lease: lease, err: acquireErr}
		}()
		waitForShadowWaiters(t, budget, 1)

		if prev := budget.setCapacity(1200); prev != 1000 {
			t.Fatalf("setCapacity(1200) prev = %d, want 1000", prev)
		}
		select {
		case got := <-res:
			if got.err != nil || got.lease == nil {
				t.Fatalf("raised acquire = (%v, %v), want lease, nil", got.lease, got.err)
			}
			got.lease.Release()
		case <-time.After(time.Second):
			t.Fatal("queued waiter did not wake after raising capacity")
		}
		first.Release()
		assertShadowAdmissionIdle(t, budget)
	})

	t.Run("lowering capacity rejects oversized head and grants smaller waiter behind", func(t *testing.T) {
		budget := newShadowAdmissionBudget(1000, 2)
		first, err := budget.acquire(context.Background(), 400)
		if err != nil || first == nil {
			t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
		}

		oversizedRes := make(chan outcome, 1)
		go func() {
			lease, acquireErr := budget.acquire(context.Background(), 800)
			oversizedRes <- outcome{lease: lease, err: acquireErr}
		}()
		waitForShadowWaiters(t, budget, 1)

		smallerRes := make(chan outcome, 1)
		go func() {
			lease, acquireErr := budget.acquire(context.Background(), 250)
			smallerRes <- outcome{lease: lease, err: acquireErr}
		}()
		waitForShadowWaiters(t, budget, 2)

		if prev := budget.setCapacity(700); prev != 1000 {
			t.Fatalf("setCapacity(700) prev = %d, want 1000", prev)
		}

		select {
		case got := <-oversizedRes:
			if got.err != nil || got.lease != nil {
				t.Fatalf("oversized waiter = (%v, %v), want nil, nil", got.lease, got.err)
			}
		case <-time.After(time.Second):
			t.Fatal("oversized waiter deadlocked after lowering capacity")
		}

		select {
		case got := <-smallerRes:
			if got.err != nil || got.lease == nil {
				t.Fatalf("smaller waiter = (%v, %v), want lease, nil", got.lease, got.err)
			}
			got.lease.Release()
		case <-time.After(time.Second):
			t.Fatal("smaller waiter behind rejected head was not granted")
		}
		first.Release()
		assertShadowAdmissionIdle(t, budget)
	})

	t.Run("setting capacity to zero rejects queued waiter without deadlock", func(t *testing.T) {
		budget := newShadowAdmissionBudget(1000, 1)
		first, err := budget.acquire(context.Background(), 500)
		if err != nil || first == nil {
			t.Fatalf("first acquire = (%v, %v), want lease, nil", first, err)
		}

		res := make(chan outcome, 1)
		go func() {
			lease, acquireErr := budget.acquire(context.Background(), 400)
			res <- outcome{lease: lease, err: acquireErr}
		}()
		waitForShadowWaiters(t, budget, 1)

		if prev := budget.setCapacity(0); prev != 1000 {
			t.Fatalf("setCapacity(0) prev = %d, want 1000", prev)
		}
		select {
		case got := <-res:
			if got.err != nil || got.lease != nil {
				t.Fatalf("disabled waiter = (%v, %v), want nil, nil", got.lease, got.err)
			}
		case <-time.After(time.Second):
			t.Fatal("queued waiter deadlocked after disabling capacity")
		}
		first.Release()
		assertShadowAdmissionIdle(t, budget)
	})
}

func TestShadowAdmissionSetCapacityAcquireRace(t *testing.T) {
	budget := newShadowAdmissionBudget(1024, 2)
	capacities := []int64{0, 256, 512, 1024, 2048, -1}
	weights := []int64{128, 384, 768, 1536}

	const iterations = 200
	var wg sync.WaitGroup
	errCh := make(chan error, iterations*4)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iterations {
			budget.setCapacity(capacities[i%len(capacities)])
			runtime.Gosched()
		}
		budget.setCapacity(1024)
	}()

	for worker := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				ctx := context.Background()
				var cancel context.CancelFunc
				if (i+id)%3 == 0 {
					ctx, cancel = context.WithTimeout(ctx, time.Millisecond)
				}
				lease, err := budget.acquire(ctx, weights[(i+id)%len(weights)])
				if cancel != nil {
					cancel()
				}
				if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					errCh <- err
					return
				}
				if lease != nil {
					runtime.Gosched()
					lease.Release()
				}
			}
		}(worker)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected acquire error under concurrent setCapacity: %v", err)
	}
	assertShadowAdmissionIdle(t, budget)
}

func waitForShadowWaiters(t *testing.T, budget *shadowAdmissionBudget, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if got := budget.snapshot().waiters; got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("shadow waiters did not reach %d; stats=%+v", want, budget.snapshot())
		}
		runtime.Gosched()
	}
}

func waitForShadowIdle(t *testing.T, budget *shadowAdmissionBudget) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		stats := budget.snapshot()
		if stats.used == 0 && stats.active == 0 && stats.waiters == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("shadow admission did not become idle: %+v", stats)
		}
		runtime.Gosched()
	}
}

func assertShadowAdmissionIdle(t *testing.T, budget *shadowAdmissionBudget) {
	t.Helper()
	stats := budget.snapshot()
	if stats.used != 0 || stats.active != 0 || stats.waiters != 0 {
		t.Fatalf("shadow admission leaked state: %+v", stats)
	}
}
