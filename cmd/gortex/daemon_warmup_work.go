package main

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// warmupGlobalWork keeps the workspace record (global_passes_pending, the one
// work-outstanding record with an empty prefix) for one startup. The
// workspace passes — resolve, the derived passes and the end-of-batch passes —
// run once for every repository that changed, after each repository's own
// load. A kill in that window used to leave every repository looking current,
// so the next start skipped the passes the changed repositories still owed.
//
// Each repository joins the record before its first file is replaced (owe),
// and the record is removed once the end-of-batch passes are done. A startup
// that finds one left behind adds its repositories to its own changed set, so
// the passes run again with a bounded scope. Resuming counts against the same
// attempt bound as a repository's own recovery; past it the record forces
// nothing.
type warmupGlobalWork struct {
	ws      graph.RepoWorkStore
	logger  *zap.Logger
	resumed bool
	// prev is the record an earlier startup left, read before this startup
	// writes its own; found says there was one.
	prev  graph.RepoWork
	found bool
	done  bool

	mu   sync.Mutex
	owed []string
}

func newWarmupGlobalWork(store graph.Store, logger *zap.Logger) *warmupGlobalWork {
	ws, _ := store.(graph.RepoWorkStore)
	if logger == nil {
		logger = zap.NewNop()
	}
	w := &warmupGlobalWork{ws: ws, logger: logger}
	if ws != nil {
		w.prev, w.found = graph.FindRepoWork(ws.RepoWork(""), graph.RepoWorkGlobalPasses)
	}
	return w
}

// owe adds one repository to the record. What an earlier startup left in it
// stays. Loads run in parallel, so repositories join one after the other. A
// record past the attempt bound counts from zero again once a repository joins
// that was not in it: that one never failed. One for the whole workspace names
// no repository, so nothing joins it and its count stays.
func (w *warmupGlobalWork) owe(prefix string) error {
	if w == nil || w.ws == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if (w.found && w.prevWhole()) || slices.Contains(w.prev.Passes, prefix) || slices.Contains(w.owed, prefix) {
		return nil
	}
	if err := w.ws.BeginRepoWork(graph.RepoWork{
		Kind:   graph.RepoWorkGlobalPasses,
		Passes: slices.Concat(w.prev.Passes, w.owed, []string{prefix}),
	}); err != nil {
		return fmt.Errorf("record outstanding workspace passes for %s: %w", prefix, err)
	}
	if w.prev.RecoveryExhausted() && len(w.owed) == 0 {
		if err := w.ws.SetRepoWorkAttempts("", graph.RepoWorkGlobalPasses, 0); err != nil {
			return fmt.Errorf("restart the attempts of the workspace passes for %s: %w", prefix, err)
		}
	}
	w.owed = append(w.owed, prefix)
	return nil
}

// prevWhole reports whether the earlier startup's record covers the whole
// workspace.
func (w *warmupGlobalWork) prevWhole() bool {
	return w.prev.Phase == graph.GlobalPassesPhaseWorkspace || len(w.prev.Passes) == 0
}

// resume takes over the workspace record an earlier startup left. It returns the
// repository prefixes the passes still owe (only those tracked is true for),
// and whole when that startup could not name them. ok is false when there is
// nothing to resume, including a record past the attempt bound.
func (w *warmupGlobalWork) resume(tracked func(string) bool) (prefixes []string, whole, ok bool) {
	if w == nil || w.ws == nil {
		return nil, false, false
	}
	row := w.prev
	if !w.found {
		return nil, false, false
	}
	if row.RecoveryExhausted() {
		w.logger.Error("daemon: automatic recovery stopped",
			zap.String("kind", string(row.Kind)),
			zap.Int("attempts", row.Attempts),
			zap.String("action", row.Summary()))
		return nil, false, false
	}
	if err := w.ws.SetRepoWorkAttempts("", graph.RepoWorkGlobalPasses, row.Attempts+1); err != nil {
		w.logger.Warn("daemon: record workspace pass attempt failed", zap.Error(err))
	}
	w.resumed = true
	whole = w.prevWhole()
	for _, prefix := range row.Passes {
		if tracked == nil || tracked(prefix) {
			prefixes = append(prefixes, prefix)
		}
	}
	w.logger.Info("daemon: resuming workspace passes an interrupted startup left",
		zap.Bool("whole_workspace", whole),
		zap.Strings("repos", prefixes),
		zap.Int("attempt", row.Attempts+1))
	return prefixes, whole, true
}

// begin records that this startup owes the workspace passes for changed, or
// for the whole workspace when whole is set. An existing record keeps its
// start time and attempt count, and is not written again when it says the same.
func (w *warmupGlobalWork) begin(changed map[string]struct{}, whole bool) {
	if w == nil || w.ws == nil {
		return
	}
	work := graph.RepoWork{Kind: graph.RepoWorkGlobalPasses}
	if whole {
		work.Phase = graph.GlobalPassesPhaseWorkspace
	} else {
		for prefix := range changed {
			work.Passes = append(work.Passes, prefix)
		}
	}
	if row, ok := graph.FindRepoWork(w.ws.RepoWork(""), graph.RepoWorkGlobalPasses); ok &&
		row.Phase == work.Phase && slices.Equal(row.Passes, graph.NormalizeRepoWorkPasses(work.Passes)) {
		return
	}
	if err := w.ws.BeginRepoWork(work); err != nil {
		// Without the record a kill before the passes finish goes unnoticed
		// by the next start, as before this record existed; the passes
		// themselves still run now.
		w.logger.Warn("daemon: record outstanding workspace passes failed", zap.Error(err))
	}
}

// end removes the record once the workspace passes completed.
func (w *warmupGlobalWork) end() {
	if w == nil || w.ws == nil {
		return
	}
	if err := w.ws.EndRepoWork("", graph.RepoWorkGlobalPasses); err != nil {
		w.logger.Warn("daemon: clear outstanding workspace passes failed", zap.Error(err))
		return
	}
	w.done = true
}

// settle runs when warmup returns. A resumed record whose passes did not
// finish because the startup was cancelled (a graceful shutdown) gets its
// attempt back; a failure keeps the count.
func (w *warmupGlobalWork) settle(ctx context.Context) {
	if w == nil || w.ws == nil || w.done || !w.resumed || ctx == nil || ctx.Err() == nil {
		return
	}
	if err := w.ws.SetRepoWorkAttempts("", graph.RepoWorkGlobalPasses, w.prev.Attempts); err != nil {
		w.logger.Warn("daemon: restore workspace pass attempt failed", zap.Error(err))
	}
}
