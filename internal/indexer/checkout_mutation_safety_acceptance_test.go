//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCheckoutMutationCancellationAndHEADSafetyAcceptance(t *testing.T) {
	if os.Getenv("GORTEX_ADMISSION_ACCEPTANCE") != "1" {
		t.Skip("set GORTEX_ADMISSION_ACCEPTANCE=1 for 100 safety cases")
	}
	f, c, l := newCheckoutMutationFixture(t)
	path := filepath.Join(f.worktree, "helper.go")
	for n := 0; n < 100; n++ {
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		route := f.route()
		c.cycleMu.Lock()
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			lease, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, route.RouteEpoch)
			if lease != nil {
				lease.Close()
				result <- fmt.Errorf("canceled waiter received a lease")
				return
			}
			result <- err
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			c.mu.Lock()
			waiting := c.sourceMutations > 0
			c.mu.Unlock()
			if waiting {
				break
			}
			if time.Now().After(deadline) {
				cancel()
				c.cycleMu.Unlock()
				t.Fatal("waiter did not enter source admission")
			}
			runtime.Gosched()
		}
		cancel()
		err = <-result
		c.cycleMu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("case %d cancellation: %v", n, err)
		}
		actual, err := os.ReadFile(path)
		if err != nil || string(actual) != string(before) {
			t.Fatalf("case %d canceled waiter wrote source", n)
		}
		lease, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, route.RouteEpoch)
		if err != nil {
			t.Fatal(err)
		}
		builderGit(t, f.worktree, "commit", "--allow-empty", "-m", fmt.Sprintf("head-move-%d", n))
		err = lease.Prepare(t.Context())
		lease.Close()
		if !errors.Is(err, ErrCheckoutMutationStale) {
			t.Fatalf("case %d changed HEAD was not refused: %v", n, err)
		}
		actual, err = os.ReadFile(path)
		if err != nil || string(actual) != string(before) {
			t.Fatalf("case %d stale edit wrote source", n)
		}
		// Reselect the active route and reread the source, rather than retrying the
		// stale lease against an assumed snapshot.
		route = f.route()
		if _, err = os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
		fresh, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, route.RouteEpoch)
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("package fixture\n\nfunc FreshEdit%d() {}\n", n)
		err = fresh.Prepare(t.Context())
		if err == nil {
			err = os.WriteFile(path, []byte(body), 0600)
		}
		if err == nil {
			_, err = fresh.Refresh(t.Context())
		}
		fresh.Close()
		if err != nil {
			t.Fatalf("case %d fresh edit: %v", n, err)
		}
		actual, err = os.ReadFile(path)
		if err != nil || string(actual) != body {
			t.Fatalf("case %d fresh edit persisted incorrectly", n)
		}
	}
	t.Log("canceled_waiters=100 canceled_writes=0 stale_HEAD_rejections=100 stale_writes=0 freshly_selected_edits=100 correct_persisted_edits=100")
}
