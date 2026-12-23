package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// foldWiringEdits are the working-tree edits of tree A the stepped-fold tests
// publish, in order: a body change, a removed function, a deleted file, a
// renamed file, an added file, and further body changes. Each returns the
// label it is reported under.
var foldWiringEdits = []func(t *testing.T, f *coordinatorFixture){
	func(t *testing.T, f *coordinatorFixture) {
		builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
	},
	func(t *testing.T, f *coordinatorFixture) { // a removal: Run no longer calls Compute
		builderWriteFile(t, f.worktree, "caller.go", "package fixture\n\nfunc Run() {\n}\n")
	},
	func(t *testing.T, f *coordinatorFixture) { // a file deletion
		if err := os.Remove(filepath.Join(f.worktree, "gone.go")); err != nil {
			t.Fatal(err)
		}
	},
	func(t *testing.T, f *coordinatorFixture) { // a rename
		if err := os.Rename(filepath.Join(f.worktree, "oldname.go"), filepath.Join(f.worktree, "newname.go")); err != nil {
			t.Fatal(err)
		}
	},
	func(t *testing.T, f *coordinatorFixture) { // an added file
		builderWriteFile(t, f.worktree, "added.go", "package fixture\n\nfunc Added() {\n\tHelper()\n}\n")
	},
	func(t *testing.T, f *coordinatorFixture) {
		builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {\n\tHelper()\n}\n")
	},
	func(t *testing.T, f *coordinatorFixture) {
		builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")
	},
}

// startSteppedFold runs one compaction of out's chain in the background and
// holds it before its first step until the returned proceed is called. It
// returns once the fold is begun (the folding chain is published).
func startSteppedFold(t *testing.T, c *CheckoutCoordinator, out CheckoutCycle) (proceed func(), result <-chan DirtyChainCompaction) {
	t.Helper()
	begun := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	c.compaction.mu.Lock()
	c.compaction.stepHook = func(ctx context.Context, step int) {
		if step == 0 {
			close(begun)
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
	}
	c.compaction.mu.Unlock()
	done := make(chan DirtyChainCompaction, 1)
	go func() { done <- c.compactDirtyChain(context.Background(), out) }()
	select {
	case <-begun:
	case report := <-done:
		t.Fatalf("the fold ended before its first step: %+v", report)
	case <-time.After(30 * time.Second):
		t.Fatal("the fold did not begin")
	}
	return func() { once.Do(func() { close(gate) }) }, done
}

// walMarkProbe records the log size at the start of each step of the real
// fold, and whether the step committed or was refused over the mark.
type walMarkProbe struct {
	inner chainFoldBackend
	store *store_sqlite.Store
	mark  int64

	steps, refused, overCommitted int
	worstCommitted                int64
}

func (p *walMarkProbe) BeginChainFold(ctx context.Context, chain []int64, to int64, owner string) (chainFoldSteps, error) {
	fold, err := p.inner.BeginChainFold(ctx, chain, to, owner)
	if err != nil {
		return nil, err
	}
	return &walMarkProbeFold{chainFoldSteps: fold, p: p}, nil
}

func (p *walMarkProbe) RebaseViewGeneration(ctx context.Context, generationID, fromBase, toBase int64) error {
	return p.inner.RebaseViewGeneration(ctx, generationID, fromBase, toBase)
}

func (p *walMarkProbe) StepRetryable(err error) bool { return p.inner.StepRetryable(err) }

type walMarkProbeFold struct {
	chainFoldSteps
	p *walMarkProbe
}

func (f *walMarkProbeFold) Step(ctx context.Context) (bool, error) {
	mark := f.p.store.WALWriteMark()
	logBytes := int64(0)
	if mark.Valid {
		logBytes = int64(mark.MxFrame) * int64(mark.PageSize+24)
	}
	done, err := f.chainFoldSteps.Step(ctx)
	switch {
	case errors.Is(err, store_sqlite.ErrChainFoldWALMark):
		f.p.refused++
	case err == nil:
		f.p.steps++
		f.p.worstCommitted = max(f.p.worstCommitted, logBytes)
		if logBytes > f.p.mark {
			f.p.overCommitted++
		}
	}
	return done, err
}

// mcpChainFixture is a running chained coordinator over tree, with the
// lifecycle an MCP edit goes through (BeginCheckoutMutation). Its loop is
// parked (every cycle is driven by an edit or by hand: overrides Debounce and
// debounceDemand); the compactor keeps the daemon's settings. With background
// off (an override: compaction closed), the
// compactions an edit schedules are refused, so a test runs its folds by hand.
func mcpChainFixture(t *testing.T, tree map[string]string, background bool) (*coordinatorFixture, *CheckoutCoordinator, *CheckoutLifecycle) {
	t.Helper()
	f := newCoordinatorFixtureWithTree(t, tree)
	gate := NewViewBuildGate()
	gate.Open()
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true})
	if !background {
		c.compaction.mu.Lock()
		c.compaction.closed = true
		c.compaction.mu.Unlock()
	}
	if out := c.reconcile(context.Background()); out.Err != nil {
		t.Fatalf("initial reconcile: %+v", out)
	}
	l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	return f, c, l
}

// mcpEdit is one edit the way an agent's MCP edit makes it: a checkout
// mutation lease (which withdraws the routed working-tree top), the write,
// and the lease's synchronous republish.
func mcpEdit(t *testing.T, l *CheckoutLifecycle, f *coordinatorFixture, write func()) CheckoutCycle {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var m *CheckoutMutation
	var err error
	for {
		m, err = l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
		if err == nil {
			err = m.Prepare(ctx)
		}
		if err == nil {
			break
		}
		if m != nil {
			m.Close()
		}
		if !errors.Is(err, ErrCheckoutMutationRouteMoved) || ctx.Err() != nil {
			t.Fatalf("admit the edit: %v", err)
		}
		// A fold can swap the route between selection and admission. No disk
		// write has happened; select the exact route again within the budget.
		time.Sleep(time.Millisecond)
	}
	defer m.Close()
	write()
	out, err := m.Refresh(ctx)
	if errors.Is(err, ErrCheckoutMutationPending) {
		// A large edit is built in batches: the lease published the first,
		// the checkout's next cycles build the rest.
		c := l.coordinators[f.checkoutID]
		for i := 0; i < 1000 && (out.Rescheduled || out.DirtyBatchRemaining > 0); i++ {
			out = c.reconcile(ctx)
			err = out.Err
		}
	}
	if err != nil {
		t.Fatalf("republish the edit: %v (%+v)", err, out)
	}
	return out
}
