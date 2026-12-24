package indexer

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
)

// Compiler preparation while a build can't start yet: during a physical write
// burst, and while the build waits for the lane.
//
// While queued physical writers hold byte demand, every coordinator cycle is
// deferred (deferByteDemandCycle), so the build that serves the burst's
// tickets starts only after the last write. On a checkout whose compiler
// state is cold, that build then spends most of its time in the go-types
// pass's dependency-closure listing — work that depends on the roots'
// package directories and import sets, not on the bytes still landing.
//
// So a deferred cycle hands the Go files of the tickets already waiting to
// the semantic providers, which run that same listing now
// (semantic.CheckoutClosurePreparer). The pass still validates the retained
// closure against the files it reads, and lists again when it does not
// validate, so preparing early moves work without loosening freshness. It
// writes nothing to the graph, takes no cycle lock or build lane, and is
// cancelled with the coordinator.
//
// The same holds for a ticket's cycle that finds the lane taken. One build runs
// at a time, so when many new worktrees are edited at once, each cold listing
// would otherwise delay every build queued behind it. Here the files are
// already on disk, so several checkouts list at once, in arrival order, and a
// pass that starts before its listing ends waits for it instead of listing
// again (semantic.WithSettledCheckoutSources). This preparation is cancelled
// with its cycle.

// checkoutClosurePrep runs at most one preparation per coordinator; a request
// while one runs is remembered and served when it ends, with the tickets then
// waiting. The coordinator's admission mutex guards the fields.
type checkoutClosurePrep struct {
	done  chan struct{} // nil while idle; one completion across all repeats
	again bool
	// The latest request's bounds: its context, and whether all writes are on
	// disk.
	ctx     context.Context
	settled bool
}

// prepareClosureForQueuedBuild prepares for a ticket's cycle about to queue for
// the lane. With the lane free the build starts at once and lists for itself.
// The cycle calls the returned function when it ends.
func (c *CheckoutCoordinator) prepareClosureForQueuedBuild(lane ViewBuildGateStats) context.CancelFunc {
	if !lane.Active && lane.InteractiveQueued == 0 {
		return func() {}
	}
	build, end := context.WithCancel(c.lifetimeContext())
	c.prepareClosureForWaitingBatches(build, true)
	return end
}

// prepareClosureForWaitingBatches starts, or asks the running one to repeat,
// the closure preparation for the files of the waiting tickets. It ends with
// ctx: the coordinator's lifetime while writes still land, and with settled the
// cycle that queues for the lane. A closed coordinator starts nothing.
func (c *CheckoutCoordinator) prepareClosureForWaitingBatches(ctx context.Context, settled bool) {
	if c == nil || c.builder == nil || c.builder.Semantic == nil {
		return
	}
	f := &c.closurePrep
	lifetime := c.lifetimeContext()
	c.mu.Lock()
	if c.sourceMutationsClosing || lifetime.Err() != nil {
		c.mu.Unlock()
		return
	}
	f.ctx, f.settled = ctx, settled
	if f.done != nil {
		f.again = true
		c.mu.Unlock()
		return
	}
	f.done = make(chan struct{})
	c.mu.Unlock()
	go func() {
		for {
			c.runClosurePreparation(ctx, settled)
			c.mu.Lock()
			ctx, settled = f.ctx, f.settled
			again := f.again && !c.sourceMutationsClosing && lifetime.Err() == nil
			f.again = false
			if !again {
				close(f.done)
				f.done, f.ctx = nil, nil
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}()
}

func (c *CheckoutCoordinator) runClosurePreparation(ctx context.Context, settled bool) {
	files := c.waitingGoFiles(settled)
	if len(files) == 0 || ctx.Err() != nil {
		return
	}
	if settled {
		ctx = semantic.WithSettledCheckoutSources(ctx)
	}
	start := time.Now()
	outcomes := c.builder.PrepareCheckoutClosure(ctx, c.root, files)
	if c.logger != nil && len(outcomes) > 0 {
		c.logger.Debug("checkout coordinator: compiler closure prepared ahead of its build",
			zap.String("checkout", c.checkoutID),
			zap.Int("files", len(files)),
			zap.Bool("settled", settled),
			zap.Any("outcomes", outcomes),
			zap.Duration("elapsed", time.Since(start)))
	}
}

// waitingGoFiles returns the absolute Go files of the batches whose tickets
// wait for a build, and with singles those of single-file edits too, or nil
// when one of them changes a Go module manifest (that build loads the whole
// module instead of its roots).
func (c *CheckoutCoordinator) waitingGoFiles(singles bool) []string {
	// Enqueue owns an immutable copy of each batch. Snapshot the slices so
	// path handling and sorting don't delay ticket admission or completion.
	c.refreshMu.Lock()
	batches := make([][]CheckoutBatchFile, 0, len(c.refreshWaiters))
	for _, request := range c.refreshWaiters {
		switch {
		case request == nil:
		case len(request.batchFiles) != 0:
			batches = append(batches, request.batchFiles)
		case singles && request.contentHash != "":
			batches = append(batches, []CheckoutBatchFile{{Path: request.ticket.Ticket.Path}})
		}
	}
	c.refreshMu.Unlock()

	seen := map[string]struct{}{}
	for _, batch := range batches {
		for _, file := range batch {
			if !strings.HasSuffix(file.Path, ".go") {
				if rel, err := filepath.Rel(c.root, file.Path); err == nil && goModuleManifestPath(rel) {
					return nil
				}
				continue
			}
			if !file.Absent {
				seen[file.Path] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// waitClosurePreparation joins the active worker. A deadline ends only this
// wait; the worker keeps its completion channel until it actually finishes.
func (c *CheckoutCoordinator) waitClosurePreparation(ctx context.Context) error {
	c.mu.Lock()
	done := c.closurePrep.done
	c.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
