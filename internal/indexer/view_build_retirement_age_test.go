//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type retirementAgeAcquisition struct {
	ready  chan func()
	done   chan error
	cancel context.CancelFunc
}

// Every test acquisition owns cancellation and a join, including intended-red
// assertions. No assertion holds the gate mutex.
func startRetirementAgeAcquisition(t *testing.T, g *ViewBuildGate, priority ViewBuildPriority, credit *time.Duration) *retirementAgeAcquisition {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a := &retirementAgeAcquisition{ready: make(chan func(), 1), done: make(chan error, 1), cancel: cancel}
	go func() {
		var r func()
		var err error
		if credit == nil {
			r, err = g.Acquire(ctx, priority)
		} else {
			r, err = g.acquireRetirement(ctx, *credit)
		}
		if err == nil {
			a.ready <- r
		}
		a.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-a.done; err == nil {
			(<-a.ready)()
		}
	})
	return a
}

func (a *retirementAgeAcquisition) release(t *testing.T) {
	t.Helper()
	select {
	case r := <-a.ready:
		r()
		// Cleanup still joins the acquisition but must not release twice.
		a.ready <- func() {}
	default:
		t.Fatal("expected admitted acquisition")
	}
}

func TestRetirementAdmissionCarriesAgeAcrossRepeatedTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewViewBuildGate()
		g.Open()
		holder := startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
		synctest.Wait()
		credit := viewBuildBackgroundStarvation
		for turn := 0; turn < 2; turn++ {
			debt := startRetirementAgeAcquisition(t, g, ViewBuildBackground, &credit)
			foreground := make([]*retirementAgeAcquisition, maxInteractiveBuildBurst+1)
			for i := range foreground {
				foreground[i] = startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
				synctest.Wait()
			}
			// Start a fresh foreground burst before releasing the actual holder.
			g.mu.Lock()
			g.interactiveBurst = 0
			g.mu.Unlock()
			holder.release(t)
			synctest.Wait()
			for i := 0; i < maxInteractiveBuildBurst; i++ {
				select {
				case r := <-debt.ready:
					debt.ready <- r
					t.Fatal("debt bypassed foreground burst")
				default:
				}
				foreground[i].release(t)
				synctest.Wait()
			}
			debt.release(t)
			synctest.Wait()
			holder = foreground[maxInteractiveBuildBurst]
		}
		holder.release(t)
	})
}

func TestRetirementAdmissionWithInteractiveBacklog(t *testing.T) {
	for _, tc := range []struct {
		name           string
		producerLead   time.Duration
		waitTogether   time.Duration
		retirementHead bool
		want           string
	}{
		{name: "credit behind fresh producer cannot pass edit", want: "edit"},
		{name: "credit cannot steal starved producer turn", producerLead: viewBuildBackgroundStarvation, want: "producer"},
		{name: "own wait qualifies non-head retirement", waitTogether: viewBuildBackgroundStarvation, want: "retirement"},
		{name: "fresh alternate cannot block credited head", retirementHead: true, want: "retirement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := NewViewBuildGate()
				g.Open()
				queue := func(priority ViewBuildPriority, credit *time.Duration) *retirementAgeAcquisition {
					a := startRetirementAgeAcquisition(t, g, priority, credit)
					synctest.Wait()
					return a
				}
				credit := viewBuildBackgroundStarvation
				var holder, producer, retirement *retirementAgeAcquisition
				if tc.retirementHead {
					// Alternation prefers the producer, but it has not waited
					// long enough to compete with interactive work.
					holder = queue(ViewBuildBackground, &credit)
					retirement = queue(ViewBuildBackground, &credit)
					producer = queue(ViewBuildBackground, nil)
				} else {
					holder = queue(ViewBuildBackground, nil)
					producer = queue(ViewBuildBackground, nil)
					time.Sleep(tc.producerLead)
					retirement = queue(ViewBuildBackground, &credit)
				}
				time.Sleep(tc.waitTogether)
				var burst [maxInteractiveBuildBurst]*retirementAgeAcquisition
				for i := range burst {
					burst[i] = queue(ViewBuildInteractive, nil)
				}
				edit := queue(ViewBuildInteractive, nil)
				holder.release(t)
				for _, a := range burst {
					synctest.Wait()
					a.release(t)
				}
				synctest.Wait()
				winner := map[string]*retirementAgeAcquisition{"edit": edit, "producer": producer, "retirement": retirement}
				winner[tc.want].release(t)
			})
		})
	}
}

func TestRetirementAdmissionAlternatesWithProducersAfterPromotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewViewBuildGate()
		release := holdPromotionTestGate(t, g)
		queue := func(priority ViewBuildPriority, credit *time.Duration) *retirementAgeAcquisition {
			a := startRetirementAgeAcquisition(t, g, priority, credit)
			synctest.Wait()
			return a
		}
		first := queue(ViewBuildBackground, nil)
		second := queue(ViewBuildBackground, nil)
		credit := time.Duration(0)
		debt := queue(ViewBuildBackground, &credit)
		demand := make(chan struct{}, 1)
		promoted := queuePromotionTestAcquisition(t, g, ViewBuildBackground, demand)
		synctest.Wait()
		time.Sleep(viewBuildBackgroundStarvation) // debt ages while queued
		demand <- struct{}{}
		release()
		synctest.Wait()
		promoted.admitted(t)()
		synctest.Wait()

		// Even a second aged offer cannot take two consecutive background
		// turns. An intervening interactive grant must not reset that rule.
		credit = viewBuildBackgroundStarvation
		next := queue(ViewBuildBackground, &credit)
		edit := queue(ViewBuildInteractive, nil)
		for _, a := range []*retirementAgeAcquisition{debt, edit, first, next, second} {
			a.release(t)
			synctest.Wait()
		}
		assertPromotionTestDrained(t, g)
	})
}

func TestRetirementAdmissionYoungDebtKeepsFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewViewBuildGate()
		release := holdPromotionTestGate(t, g)
		build := startRetirementAgeAcquisition(t, g, ViewBuildBackground, nil)
		synctest.Wait()
		credit := viewBuildBackgroundStarvation - time.Nanosecond
		debt := startRetirementAgeAcquisition(t, g, ViewBuildBackground, &credit)
		synctest.Wait()
		release()
		synctest.Wait()
		build.release(t)
		synctest.Wait()
		debt.release(t)
	})
}

func TestRetirementAdmissionClampAndOrdinaryBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, credit := range []time.Duration{-time.Hour, 0, time.Second, time.Hour} {
			g := NewViewBuildGate()
			g.Open()
			holder := startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
			synctest.Wait()
			debt := startRetirementAgeAcquisition(t, g, ViewBuildBackground, &credit)
			synctest.Wait()
			g.mu.Lock()
			actual := g.background[0].backgroundAgeCredit
			enqueued := g.background[0].enqueuedAt
			g.mu.Unlock()
			want := max(time.Duration(0), min(credit, g.backgroundStarvation))
			if actual != want || time.Since(enqueued) != 0 {
				t.Fatalf("credit=%s enqueue age=%s; want %s and zero", actual, time.Since(enqueued), want)
			}
			debt.cancel()
			synctest.Wait()
			holder.release(t)
		}
		g := NewViewBuildGate()
		g.Open()
		holder := startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
		synctest.Wait()
		ordinary := startRetirementAgeAcquisition(t, g, ViewBuildBackground, nil)
		foreground := startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
		synctest.Wait()
		g.mu.Lock()
		g.interactiveBurst = maxInteractiveBuildBurst
		g.mu.Unlock()
		holder.release(t)
		synctest.Wait()
		select {
		case r := <-ordinary.ready:
			ordinary.ready <- r
			t.Fatal("ordinary background skipped fresh aging")
		default:
		}
		foreground.release(t)
		synctest.Wait()
		ordinary.release(t)
	})
}

func TestRetirementAdmissionCancellationAndRejection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewViewBuildGate()
		g.Open()
		holder := startRetirementAgeAcquisition(t, g, ViewBuildInteractive, nil)
		synctest.Wait()
		credit := time.Hour
		debt := startRetirementAgeAcquisition(t, g, ViewBuildBackground, &credit)
		synctest.Wait()
		debt.cancel()
		synctest.Wait()
		if g.Stats().BackgroundQueued != 0 {
			t.Fatal("canceled waiter remains queued")
		}
		// Force the supported queue limit refusal without adding fake waiters.
		g.mu.Lock()
		g.backgroundLimit = 0
		g.mu.Unlock()
		_, err := g.acquireRetirement(context.Background(), credit)
		if !errors.Is(err, ErrViewBuildQueueFull) {
			t.Fatalf("queue refusal=%v", err)
		}
		holder.release(t)
		admitted := startRetirementAgeAcquisition(t, g, ViewBuildBackground, &credit)
		synctest.Wait()
		admitted.cancel()
		admitted.release(t)
		synctest.Wait()
		if g.Stats().Active {
			t.Fatal("cancellation lost an already-granted permit")
		}
	})
}
