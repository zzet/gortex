//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// This opt-in measurement uses the real coordinator and store, with one primary,
// one edited checkout and two continuously changing background checkouts.
func TestCheckoutAdmissionConcurrentAcceptance(t *testing.T) {
	if os.Getenv("GORTEX_ADMISSION_ACCEPTANCE") != "1" {
		t.Skip("set GORTEX_ADMISSION_ACCEPTANCE=1 for the 100-edit workload")
	}
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed_base_%t", committed), func(t *testing.T) { testCheckoutAdmissionConcurrentAcceptance(t, committed) })
	}
}

func testCheckoutAdmissionConcurrentAcceptance(t *testing.T, committed bool) {
	var f *coordinatorFixture
	var c *CheckoutCoordinator
	var lifecycle *CheckoutLifecycle
	if committed {
		base := newUnpublishedCommittedBaseFixture(t)
		base.publishBase(t)
		f = base.coordinatorFixture
		gate := NewViewBuildGate()
		gate.Open()
		c = f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true})
		if out := c.reconcile(t.Context()); out.Err != nil {
			t.Fatal(out.Err)
		}
		lifecycle = &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	} else {
		f, c, lifecycle = newCheckoutMutationFixture(t)
	}
	var jobs []*CheckoutCoordinator
	for i := 0; i < 2; i++ {
		name := fmt.Sprintf("admission-background-%d", i)
		root := filepath.Join(filepath.Dir(f.worktree), name)
		builderGit(t, f.primary, "worktree", "add", "-b", name, root)
		sibling := *f
		sibling.checkoutID = f.siblingCheckout(name)
		sibling.worktree = root
		job := sibling.coordinator(t, CheckoutCoordinatorConfig{Gate: c.gate, Debounce: time.Hour, debounceDemand: true})
		if out := job.reconcile(t.Context()); out.Err != nil {
			t.Fatal(out.Err)
		}
		job.cycleDone = func(out CheckoutCycle) {
			if out.DirtyBuilt || out.CommitBuilt || out.Err != nil {
				t.Logf("background_outcome dirty_built=%t generation=%d rescheduled=%t error=%v", out.DirtyBuilt, out.DirtyGenerationID, out.Rescheduled, out.Err)
			}
		}
		jobs = append(jobs, job)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	start := make(chan struct{})
	first := make(chan time.Duration, 2)
	ready := make(chan struct{}, 2)
	errs := make(chan error, 2)
	began := time.Now()
	for _, job := range jobs {
		wg.Add(1)
		go func(job *CheckoutCoordinator) {
			defer wg.Done()
			<-start
			published := false
			for n := 0; ctx.Err() == nil; n++ {
				for file := 0; file < 64; file++ {
					var body strings.Builder
					body.WriteString("package fixture\n\n")
					for symbol := 0; symbol < 32; symbol++ {
						fmt.Fprintf(&body, "func Background%dFile%dSymbol%d() int { return %d }\n", n, file, symbol, n)
					}
					if err := os.WriteFile(filepath.Join(job.root, fmt.Sprintf("background_%d.go", file)), []byte(body.String()), 0600); err != nil {
						errs <- err
						return
					}
				}
				if n == 0 {
					ready <- struct{}{}
				}
				before, _, readErr := f.catalog.GetCheckoutRoute(ctx, job.checkoutID)
				if readErr != nil {
					if ctx.Err() == nil {
						errs <- readErr
					}
					return
				}
				for ctx.Err() == nil {
					job.cycle(ctx)
					{
						route, found, err := f.catalog.GetCheckoutRoute(ctx, job.checkoutID)
						if ctx.Err() != nil {
							return
						}
						if err != nil {
							errs <- err
							return
						}
						if found && route.DirtyGenerationID > 0 && route.DirtyGenerationID != before.DirtyGenerationID {
							if !published {
								first <- time.Since(began)
								published = true
							}
							break
						}
					}
				}
			}
		}(job)
	}
	close(start)
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case err := <-errs:
			t.Fatal(err)
		case <-time.After(10 * time.Second):
			t.Fatal("background fixture preparation timed out")
		}
	}
	t.Log("fixture: 4 worktrees, two background jobs each changing 64 files / 2048 functions per generation")
	admissions := make([]time.Duration, 0, 100)
	completions := make([]time.Duration, 0, 100)
	for i := 0; i < 100; i++ {
		started := time.Now()
		editCtx, done := context.WithTimeout(ctx, 10*time.Second)
		route := f.route()
		lease, err := lifecycle.BeginCheckoutMutation(editCtx, f.checkoutID, f.worktree, route.RouteEpoch)
		if err != nil {
			done()
			t.Fatalf("edit %d admission: %v", i, err)
		}
		admitted := time.Since(started)
		body := fmt.Sprintf("package fixture\n\nfunc AcceptanceEdit%d() {}\n", i)
		err = lease.Prepare(editCtx)
		if err == nil {
			err = os.WriteFile(filepath.Join(f.worktree, "helper.go"), []byte(body), 0600)
		}
		if err == nil {
			_, err = lease.Refresh(editCtx)
		}
		lease.Close()
		elapsed := time.Since(started)
		done()
		if err != nil {
			t.Fatalf("edit %d completion: %v", i, err)
		}
		actual, err := os.ReadFile(filepath.Join(f.worktree, "helper.go"))
		if err != nil || string(actual) != body {
			t.Fatalf("edit %d persisted bytes mismatch: %v", i, err)
		}
		admissions = append(admissions, admitted)
		completions = append(completions, elapsed)
		t.Logf("sample=%d admission_ns=%d completion_ns=%d", i, admitted.Nanoseconds(), elapsed.Nanoseconds())
	}
	cancel()
	wg.Wait()
	for len(errs) > 0 {
		t.Error(<-errs)
	}
	if len(first) != 2 {
		t.Fatalf("only %d/2 background jobs published", len(first))
	}
	for len(first) > 0 {
		elapsed := <-first
		t.Logf("background_first_publish_ns=%d", elapsed.Nanoseconds())
		if elapsed > 60*time.Second {
			t.Error("background publication exceeded 60s")
		}
	}
	sort.Slice(admissions, func(i, j int) bool { return admissions[i] < admissions[j] })
	sort.Slice(completions, func(i, j int) bool { return completions[i] < completions[j] })
	t.Logf("hardware=%s/%s cpus=%d worktrees=4 edits=100 admission_p95=%s admission_max=%s completion_p95=%s completion_max=%s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), admissions[94], admissions[99], completions[94], completions[99])
	if admissions[94] > 2*time.Second || admissions[99] > 5*time.Second || completions[94] > 5*time.Second || completions[99] > 10*time.Second {
		t.Fatal("latency threshold exceeded")
	}
}
