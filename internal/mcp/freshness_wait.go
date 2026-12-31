package mcp

import (
	"context"
	"slices"
	"time"

	"github.com/zzet/gortex/internal/indexer"
)

const (
	// freshnessPoll is how often a wait computes its scope again when
	// something in it finishes without a signal, such as a mutation receipt.
	freshnessPoll = 25 * time.Millisecond
	// freshnessSignalledPoll is the same for a scope whose every pending file
	// is one the watcher signals. It only bounds what no signal announces:
	// another file joining the scope, or a replaced watcher.
	freshnessSignalledPoll = 100 * time.Millisecond
)

// freshnessWatch is what a wait saw just before it computed its scope. Take one
// before every freshnessFor of a wait: a publication between the two closes
// changed, so it cannot be missed.
type freshnessWatch struct {
	at      time.Time
	changed <-chan struct{} // nil when the watcher cannot signal
	tiers   map[string]indexer.MutationTierState
	startup bool
}

func (s *Server) watchFreshness(ctx context.Context) freshnessWatch {
	watch := freshnessWatch{at: time.Now(), changed: s.tiersChanged()}
	if watch.changed == nil {
		return watch
	}
	var watched bool
	if watch.tiers, watched = s.canonicalTierPaths(ctx); !watched {
		return freshnessWatch{at: watch.at}
	}
	watch.startup = s.multiIndexer != nil && s.multiIndexer.RelationsPending()
	return watch
}

func (s *Server) tiersChanged() <-chan struct{} {
	watcher, ok := s.currentWatcher().(interface{ TiersChanged() <-chan struct{} })
	if !ok {
		return nil
	}
	return watcher.TiersChanged()
}

// awaitFreshnessChange blocks until label, computed right after watch was taken,
// is worth computing again, or until deadline. It reports false when ctx ended.
// Returning is not evidence of freshness: the caller computes the scope again.
//
// A signal for some other file only costs a comparison of in-memory tiers; the
// scope walk, which reads the store, waits until a file that held label back
// has changed.
func (s *Server) awaitFreshnessChange(ctx context.Context, watch freshnessWatch, scope string, label relationFreshness, deadline time.Time, poll time.Duration) bool {
	blocking, signalled := s.blockingTiers(ctx, watch, scope, label)
	if !signalled {
		poll = min(poll, freshnessPoll)
	}
	until := watch.at.Add(poll)
	if deadline.Before(until) {
		until = deadline
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	for {
		select {
		case <-watch.changed:
			watch.changed = s.tiersChanged()
			if s.blockersMoved(ctx, watch, blocking) {
				return true
			}
		case <-timer.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
}

// blockingTiers returns the watched tiers that hold label back. all reports
// whether they account for every file of the label, and so whether every change
// that can complete it is signalled.
func (s *Server) blockingTiers(ctx context.Context, watch freshnessWatch, scope string, label relationFreshness) (blocking map[string]indexer.MutationTierState, all bool) {
	blocking = make(map[string]indexer.MutationTierState, len(label.files))
	covered := make(map[string]bool, len(label.files))
	for path, tiers := range watch.tiers {
		if scopedTierState(scope, tiers) == "" {
			continue
		}
		key := s.repoRelativeForRequest(ctx, path)
		if _, found := slices.BinarySearch(label.files, key); found {
			blocking[path], covered[key] = tiers, true
		}
	}
	if len(label.files) == 0 {
		return blocking, watch.startup // only the shared relation boundary is pending
	}
	return blocking, len(covered) == len(label.files)
}

func (s *Server) blockersMoved(ctx context.Context, watch freshnessWatch, blocking map[string]indexer.MutationTierState) bool {
	if watch.changed == nil {
		return true // the watcher was replaced
	}
	if watch.startup && !s.multiIndexer.RelationsPending() {
		return true
	}
	if len(blocking) == 0 {
		return false
	}
	current, watched := s.canonicalTierPaths(ctx)
	if !watched {
		return true
	}
	for path, before := range blocking {
		if now, ok := current[path]; !ok || now != before {
			return true
		}
	}
	return false
}
