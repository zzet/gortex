package resolver

import (
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A changed file that declares a common name can have more references parked on
// its stub keys than one admission takes (graph.MaxIncomingSourceCandidateRows).
// Callers can be among them, unlinked when the declaration left another file, and
// only this leg or a whole-graph resolve binds those again. So a pass whose incoming
// leg is refused goes on with the same keys in pages. Each page is within the
// ceiling, has its own write and takes the resolve lock for itself, so passes of
// other repositories get their turn in between. The entry points named Bounded
// stop at the refusal, for a caller that runs the whole graph instead.

// parkedKey is a stub key and how many references an admission found on it.
type parkedKey struct {
	key  string
	rows int
}

// incomingOverflow is what a refused incoming leg still has to resolve.
type incomingOverflow struct {
	parked []parkedKey
	// carry is the pass's declaration evidence: on the keys it names, the
	// pages too resolve only the references that the re-parse unlinked.
	carry *incomingCarry
	// compare is the pass's frontier when its parent bindings are still to be
	// compared, which takes both legs.
	compare *incrementalFileFrontier
}

// notingParked makes read note how many rows it returned for each key.
func notingParked[T any](read func([]string) map[string][]T, parked *[]parkedKey) func([]string) map[string][]T {
	return func(keys []string) map[string][]T {
		rows := read(keys)
		for _, key := range keys {
			if n := len(rows[key]); n > 0 {
				*parked = append(*parked, parkedKey{key: key, rows: n})
			}
		}
		return rows
	}
}

// incomingPages reads the references parked on the keys of a refused admission,
// at most graph.MaxIncomingSourceCandidateRows at a time.
type incomingPages struct {
	graph  graph.Store
	parked []parkedKey
	cursor graph.InEdgeCursor // within parked[0]
}

func (p *incomingPages) done() bool { return len(p.parked) == 0 }

// next reads one page. Caller holds the resolve lock and keeps it until it has
// written what it bound. A store that cannot read a key in parts returns all
// references of a key at once.
func (p *incomingPages) next() (keys []string, byKey map[string][]*graph.Edge) {
	const limit = graph.MaxIncomingSourceCandidateRows
	if pager, ok := p.graph.(graph.InEdgePageReader); ok && p.parked[0].rows > limit {
		key := p.parked[0].key
		edges, cursor, more := pager.InEdgesPage(key, p.cursor, limit)
		p.cursor = cursor
		if !more {
			p.parked, p.cursor = p.parked[1:], graph.InEdgeCursor{}
		}
		return []string{key}, map[string][]*graph.Edge{key: edges}
	}
	rows := 0
	for len(p.parked) > 0 && (len(keys) == 0 || rows+p.parked[0].rows <= limit) {
		keys, rows = append(keys, p.parked[0].key), rows+p.parked[0].rows
		p.parked = p.parked[1:]
	}
	return keys, p.graph.GetInEdgesByNodeIDs(keys)
}

// pendingOn lists the unresolved references of a page that carry admits.
func pendingOn(keys []string, byKey map[string][]*graph.Edge, carry *incomingCarry) []*graph.Edge {
	var pending []*graph.Edge
	for _, key := range keys {
		for _, edge := range byKey[key] {
			if edge != nil && graph.IsUnresolvedTarget(edge.To) && carry.admits(key, edge) {
				pending = append(pending, edge)
			}
		}
	}
	return pending
}

// incomingPageLog reports a leg that was resolved in pages.
func incomingPageLog(logger *zap.Logger, leg string, pages, references, resolved int, refused bool, started time.Time) {
	logger.Info("resolver: incoming references resolved in pages",
		zap.String("leg", leg), zap.Int("pages", pages), zap.Int("references", references),
		zap.Int("resolved", resolved), zap.Bool("write_refused", refused), zap.Duration("elapsed", time.Since(started)))
}

// finishIncomingLeg resolves what the refused incoming leg of a pass left, and
// then does what the pass puts off until its last leg. files is the frontier
// of the pass, nil for a pass over names. After a refused write the caller owes
// the whole pass again, as after one in the leg itself.
func (r *Resolver) finishIncomingLeg(stats *ResolveStats, files []string, takeOpts func() RetryTakeOpts, maxWait time.Duration) {
	overflow := stats.incomingOverflow
	stats.incomingOverflow = nil
	if overflow == nil {
		return
	}
	if overflow.compare != nil {
		defer func() { r.recordOutgoingParentBindings(*overflow.compare, stats) }()
	}
	if stats.WriteRefused {
		return
	}
	started, resolvedBefore, references := time.Now(), stats.Resolved, 0
	var ownBound []string // files of the frontier with a reference that a page bound
	pages := &incomingPages{graph: r.graph, parked: overflow.parked}
	var attempted []*graph.Edge
	finished := true
	for finished && !pages.done() {
		attempted, finished = r.resolveIncomingPage(pages, overflow.carry, stats, takeOpts, maxWait)
		stats.IncomingPages++
		references += len(attempted)
		for _, edge := range attempted {
			if !graph.IsUnresolvedTarget(edge.To) && slices.Contains(files, edge.FilePath) {
				ownBound = append(ownBound, edge.FilePath)
			}
		}
	}
	if finished {
		stats.IncomingAdmissionRefused, stats.IncomingAdmissionDropped = false, 0
	}
	r.closeIncomingLeg(stats, files, ownBound, finished)
	incomingPageLog(r.logger, "incoming", stats.IncomingPages, references, stats.Resolved-resolvedBefore, stats.WriteRefused, started)
}

// closeIncomingLeg does for the frontier what follows an incoming leg that was
// not refused. The pass ran the attribution of its files before the pages, so a
// file whose own reference a page bound gets it again.
func (r *Resolver) closeIncomingLeg(stats *ResolveStats, files, ownBound []string, finished bool) {
	if len(files) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	slices.Sort(ownBound)
	for _, path := range slices.Compact(ownBound) {
		if !stats.WriteRefused {
			r.runFileAttributionPassesForFileLocked(path)
		}
	}
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(files)
	} else if finished {
		r.restoreIncrementalTerminalStampsLocked(files)
	}
}

// resolveIncomingPage reads and resolves one page under the resolve lock. It
// returns the references it attempted, and false when the leg must stop.
func (r *Resolver) resolveIncomingPage(pages *incomingPages, carry *incomingCarry, stats *ResolveStats, takeOpts func() RetryTakeOpts, maxWait time.Duration) ([]*graph.Edge, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	prevMaxWait := r.passReindexMaxWait
	r.passReindexMaxWait = maxWait
	defer func() { r.passReindexMaxWait = prevMaxWait }()
	bridge := r.beginRetryBridgeLocked(takeOpts(), func() bool { return stats.WriteRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	stats.boundKnown = stats.boundKnown && r.nothingLeftBehindLocked()
	r.refreshGoModules()

	keys, byKey := pages.next()
	pending := pendingOn(keys, byKey, carry)
	if len(pending) == 0 {
		return nil, true
	}
	clear := r.buildPassIndexesForPending(pending)
	defer clear()
	defer r.clearLookupCache()
	if err := r.warmLookupCache(pending); err != nil {
		stats.Unresolved += len(pending)
		r.logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		return pending, false
	}
	r.incomingCarried = carry
	defer func() { r.incomingCarried = nil }()
	r.resolveIncomingStubEdgesLocked(keys, byKey, stats)
	return pending, !stats.WriteRefused
}
