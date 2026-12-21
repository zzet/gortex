package indexer

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
)

// Compiler preparation during a physical write burst.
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

// checkoutClosurePrep runs at most one preparation per coordinator; a request
// while one runs is remembered and served when it ends, with the tickets then
// waiting. The coordinator's admission mutex guards both fields.
type checkoutClosurePrep struct {
	done  chan struct{} // nil while idle; one completion across all repeats
	again bool
}

// prepareClosureForDeferredBatches starts, or asks the running one to repeat,
// the closure preparation for the batch files of the waiting tickets. A
// closed coordinator starts nothing.
func (c *CheckoutCoordinator) prepareClosureForDeferredBatches() {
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
	if f.done != nil {
		f.again = true
		c.mu.Unlock()
		return
	}
	f.done = make(chan struct{})
	c.mu.Unlock()
	go func() {
		for {
			c.runClosurePreparation(lifetime)
			c.mu.Lock()
			again := f.again && !c.sourceMutationsClosing && lifetime.Err() == nil
			f.again = false
			if !again {
				close(f.done)
				f.done = nil
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}()
}

func (c *CheckoutCoordinator) runClosurePreparation(ctx context.Context) {
	files := c.waitingBatchGoFiles()
	if len(files) == 0 || ctx.Err() != nil {
		return
	}
	start := time.Now()
	outcomes := c.builder.PrepareCheckoutClosure(ctx, c.root, files)
	if c.logger != nil && len(outcomes) > 0 {
		c.logger.Debug("checkout coordinator: compiler closure prepared during byte demand",
			zap.String("checkout", c.checkoutID),
			zap.Int("files", len(files)),
			zap.Any("outcomes", outcomes),
			zap.Duration("elapsed", time.Since(start)))
	}
}

// waitingBatchGoFiles returns the absolute Go files of the batches whose
// tickets wait for a build, or nil when one of them changes a Go module
// manifest (that build loads the whole module instead of its roots).
func (c *CheckoutCoordinator) waitingBatchGoFiles() []string {
	// Enqueue owns an immutable copy of each batch. Snapshot the slices so
	// path handling and sorting don't delay ticket admission or completion.
	c.refreshMu.Lock()
	batches := make([][]CheckoutBatchFile, 0, len(c.refreshWaiters))
	for _, request := range c.refreshWaiters {
		if request != nil && len(request.batchFiles) != 0 {
			batches = append(batches, request.batchFiles)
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
