package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
)

// motionRepo is a git repository with one committed file and one dirty file in
// pkg/, so a working-copy sample has a dirty path and a dirty directory.
func motionRepo(t *testing.T) (string, *gitstate.DirtySampler) {
	t.Helper()
	builderIsolateGit(t)
	root := builderTempDir(t, "motion")
	builderGit(t, root, "init", "--initial-branch=main")
	builderWriteTree(t, root, map[string]string{
		"pkg/a.go":   "package pkg\n\nfunc A() {}\n",
		"other/b.go": "package other\n\nfunc B() {}\n",
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "base")
	builderWriteTree(t, root, map[string]string{"pkg/a.go": "package pkg\n\nfunc A() { _ = 1 }\n"})
	sampler, err := gitstate.NewDirtySampler(root, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return root, sampler
}

// startMotionCycle runs one coordinator cycle through the real admission path
// over a real sampler, with the checkout marked as watched. The cycle's work
// is the barrier (it stands in for the build). prepare runs on the coordinator
// before the cycle starts.
func startMotionCycle(t *testing.T, gate *ViewBuildGate, root string, sampler *gitstate.DirtySampler, prepare func(*CheckoutCoordinator), work func(ctx context.Context)) (*CheckoutCoordinator, <-chan CheckoutCycle) {
	t.Helper()
	// An empty catalog: the cycle's observed-change record reads the route.
	store := builderOpenStoreAt(t, filepath.Join(t.TempDir(), "motion.sqlite"))
	t.Cleanup(func() { _ = store.Close() })
	lifetime, cancel := context.WithCancel(t.Context())
	outcomes := make(chan CheckoutCycle, 1)
	c := &CheckoutCoordinator{
		checkoutID:     "moving",
		root:           root,
		sampler:        sampler,
		catalog:        store.Catalog(),
		quiet:          300 * time.Millisecond,
		gate:           gate,
		logger:         zap.NewNop(),
		signal:         make(chan struct{}, 1),
		done:           make(chan struct{}),
		lifetime:       lifetime,
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) { return CheckoutCycle{}, false },
		cycleBarrier:   work,
		cycleDone:      func(out CheckoutCycle) { outcomes <- out },
	}
	// A watcher that reports nothing on its own: the test reports changes.
	c.motion.watch = &checkoutWatch{}
	if prepare != nil {
		prepare(c)
	}
	go func() {
		defer close(c.done)
		c.cycle(lifetime)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			t.Error("cycle did not stop")
		}
	})
	return c, outcomes
}

func awaitMotionOutcome(t *testing.T, outcomes <-chan CheckoutCycle) CheckoutCycle {
	t.Helper()
	select {
	case out := <-outcomes:
		return out
	case <-time.After(5 * time.Second):
		t.Fatal("cycle reported no outcome")
		return CheckoutCycle{}
	}
}

// motionFixtureCycles records a live coordinator's cycles with their instants.
type motionFixtureCycles struct {
	mu     sync.Mutex
	cycles []CheckoutCycle
	at     []time.Time
}

func (r *motionFixtureCycles) record(out CheckoutCycle) {
	r.mu.Lock()
	r.cycles = append(r.cycles, out)
	r.at = append(r.at, time.Now())
	r.mu.Unlock()
}

// published waits for a cycle after since that routed a working-tree
// generation describing the checkout as it is now.
func (r *motionFixtureCycles) published(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, since time.Time, within time.Duration) time.Duration {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		var hit time.Time
		for i, out := range r.cycles {
			if r.at[i].After(since) && out.Err == nil && out.DirtyGenerationID > 0 && (out.DirtyBuilt || out.DirtyReused) {
				hit = r.at[i]
			}
		}
		r.mu.Unlock()
		if !hit.IsZero() {
			snap, err := c.sampler.Sample(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if row, found := f.generation(f.route().DirtyGenerationID); found && row.LowerViewFingerprint == snap.Fingerprint {
				return hit.Sub(since)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no generation describing the working tree was published within %s", within)
	return 0
}

func motionAtomicWrite(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".save"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// liveMotionCoordinator starts a fixture coordinator with the production quiet
// window, no poll, and — through the lifecycle's wiring — a file watcher. An
// optional cfg supplies the builder and the build gate.
func liveMotionCoordinator(t *testing.T, f *coordinatorFixture, cycles *motionFixtureCycles, cfg ...CheckoutCoordinatorConfig) *CheckoutCoordinator {
	t.Helper()
	var config CheckoutCoordinatorConfig
	if len(cfg) > 0 {
		config = cfg[0]
	}
	config.PollInterval, config.cycleDone = -1, cycles.record
	c := f.coordinator(t, config)
	c.Signal("initial")
	cycles.published(t, f, c, time.Time{}, 60*time.Second)
	(&CheckoutLifecycle{cfgWatchCheckouts: true, logger: zap.NewNop()}).watchCheckout(c, builderRepoPrefix, f.worktree)
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.motion.mu.Lock()
		attached := c.motion.watch != nil
		c.motion.mu.Unlock()
		if attached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the checkout's watcher was not attached")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Let the backend's startup replay pass before the test writes.
	time.Sleep(500 * time.Millisecond)
	return c
}

// linkedWorktreeSavePublication proves the native watcher publishes the exact
// current tree within the existing bounded wait. The opt-in measurement owns
// the tighter latency assertion; regular CI retains publication correctness.
func linkedWorktreeSavePublication(t *testing.T) (time.Duration, time.Duration) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a native file watcher")
	}
	t.Setenv(checkoutWatchDisableEnv, "")
	f := newCoordinatorFixture(t)
	cycles := &motionFixtureCycles{}
	c := liveMotionCoordinator(t, f, cycles)
	saved := time.Now()
	motionAtomicWrite(t, filepath.Join(f.worktree, "helper.go"), "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
	took := cycles.published(t, f, c, saved, 5*time.Second)
	return took, c.quiet
}
