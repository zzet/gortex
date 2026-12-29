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
// leg is refused first links what admitWaitingLocked selects, the references that
// most likely bind, and then goes on with the same keys in pages. Each page is within the
// ceiling, has its own write and takes the resolve lock for itself, so passes of
// other repositories get their turn in between. The number of pages is bounded
// too, and what is left waits in the IncomingBacklog. The entry points named
// Bounded stop at the refusal, for a caller that runs the whole graph instead.

// parkedKey is a stub key and how many references an admission found on it.
type parkedKey struct {
	key  string
	rows int
}

// incomingOverflow is what a refused incoming leg still has to resolve.
type incomingOverflow struct {
	parked []parkedKey
	// carry is the pass's declaration evidence: on the keys it names, only the
	// references that the re-parse unlinked are attempted.
	carry *incomingCarry
	// compare is the pass's frontier when its parent bindings are still to be
	// compared, which takes both legs.
	compare *incrementalFileFrontier
}

// parkedRows counts the rows of each key.
func parkedRows[T any](keys []string, rows map[string][]T) (parked []parkedKey) {
	for _, key := range keys {
		if n := len(rows[key]); n > 0 {
			parked = append(parked, parkedKey{key: key, rows: n})
		}
	}
	return parked
}

// countParked adds a reference that the pass has parked on key itself.
func (f *incrementalFileFrontier) countParked(key string) {
	if i := slices.IndexFunc(f.parkedRows, func(p parkedKey) bool { return p.key == key }); i >= 0 {
		f.parkedRows[i].rows++
		return
	}
	f.parkedRows = append(f.parkedRows, parkedKey{key: key, rows: 1})
}

// notingParked makes read note how many rows it returned for each key.
func notingParked[T any](read func([]string) map[string][]T, parked *[]parkedKey) func([]string) map[string][]T {
	return func(keys []string) map[string][]T {
		rows := read(keys)
		*parked = append(*parked, parkedRows(keys, rows)...)
		return rows
	}
}

// incomingPages reads owed references, at most graph.MaxIncomingSourceCandidateRows
// at a time.
type incomingPages struct {
	graph graph.Store
	owed  []owedKey
	// unread is the part of the last read that did not fit in its page.
	unread     []string
	unreadRows map[string][]*graph.Edge
}

func (p *incomingPages) done() bool { return len(p.owed) == 0 }

// resumable reports whether a later pass can go on with what is owed. Only a
// store that reads a key in pages has a position to go on from.
func (p *incomingPages) resumable() bool {
	_, ok := p.graph.(graph.InEdgePageReader)
	return ok
}

// next reads one page. Caller holds the resolve lock and keeps it until it has
// written what it bound and rest has returned nothing more. After an error the
// keys are owed as before.
func (p *incomingPages) next() ([]string, map[string][]*graph.Edge, error) {
	const limit = graph.MaxIncomingSourceCandidateRows
	first := &p.owed[0]
	if pager, ok := p.graph.(graph.InEdgePageReader); ok && (first.rows > limit || first.at != (graph.InEdgeCursor{}) || first.wrapped) {
		key := first.key
		edges, cursor, more, err := pager.InEdgesPage(key, first.at, limit)
		if err != nil {
			return nil, nil, err
		}
		if !first.passed(cursor, len(edges), more) {
			p.owed = p.owed[1:]
		}
		return []string{key}, map[string][]*graph.Edge{key: edges}, nil
	}
	var keys []string
	for rows := 0; len(p.owed) > 0 && (len(keys) == 0 || rows+p.owed[0].rows <= limit); p.owed = p.owed[1:] {
		keys, rows = append(keys, p.owed[0].key), rows+p.owed[0].rows
	}
	p.unread, p.unreadRows = keys, p.graph.GetInEdgesByNodeIDs(keys)
	keys, byKey := p.rest()
	return keys, byKey, nil
}

// rest cuts the next page from the part of a read that did not fit in the last:
// a store without InEdgePageReader reads a key whole, and a list can have grown
// since it was counted. Its edges are only good while the lock is held.
func (p *incomingPages) rest() (keys []string, byKey map[string][]*graph.Edge) {
	byKey = make(map[string][]*graph.Edge)
	for room := graph.MaxIncomingSourceCandidateRows; len(p.unread) > 0 && room > 0; {
		key := p.unread[0]
		edges := p.unreadRows[key]
		n := min(room, len(edges))
		if n > 0 {
			keys, byKey[key] = append(keys, key), edges[:n:n]
		}
		room -= n
		if p.unreadRows[key] = edges[n:]; n == len(edges) {
			p.unread = p.unread[1:]
		}
	}
	return keys, byKey
}

// restubbedPage reads the references on keys that the re-parse unlinked and no
// pass has attempted since, at most a page of them. An attempt removes the mark,
// so the next call returns others.
func restubbedPage(g graph.Store, keys []string) ([]string, map[string][]*graph.Edge, error) {
	const limit = graph.MaxIncomingSourceCandidateRows
	var edges []*graph.Edge
	if pager, ok := g.(graph.InEdgePageReader); ok {
		var err error
		if edges, err = pager.RestubbedInEdges(keys, limit); err != nil {
			return nil, nil, err
		}
	} else {
		in := g.GetInEdgesByNodeIDs(keys)
		for _, key := range keys {
			for _, edge := range in[key] {
				if graph.HasRestubProvenance(edge) && len(edges) < limit {
					edges = append(edges, edge)
				}
			}
		}
	}
	var found []string
	byKey := make(map[string][]*graph.Edge)
	for _, edge := range edges {
		if len(byKey[edge.To]) == 0 {
			found = append(found, edge.To)
		}
		byKey[edge.To] = append(byKey[edge.To], edge)
	}
	return found, byKey, nil
}

// pendingOn lists the unresolved references of a page.
func pendingOn(keys []string, byKey map[string][]*graph.Edge) []*graph.Edge {
	var pending []*graph.Edge
	for _, key := range keys {
		for _, edge := range byKey[key] {
			if edge != nil && graph.IsUnresolvedTarget(edge.To) {
				pending = append(pending, edge)
			}
		}
	}
	return pending
}

// owedRows is about how many references are left.
func owedRows(owed []owedKey) (rows int) {
	for _, key := range owed {
		rows += key.rows
	}
	return rows
}

// incomingPageLog reports a leg that was resolved in pages.
func incomingPageLog(logger *zap.Logger, leg string, pages, references, resolved int, owed []owedKey, refused bool, started time.Time) {
	logger.Info("resolver: incoming references resolved in pages",
		zap.String("leg", leg), zap.Int("pages", pages), zap.Int("references", references),
		zap.Int("resolved", resolved), zap.Int("left_for_a_later_pass", owedRows(owed)),
		zap.Bool("write_refused", refused), zap.Duration("elapsed", time.Since(started)))
}

// incomingPageHooks are local to one pass. A backlog drain needs neither
// a watcher stop check nor an observer of its mutex waits.
type incomingPageHooks struct {
	observe func(time.Time, time.Time)
	stop    func() bool
}

// finishIncomingLeg resolves what the refused incoming leg of a pass left and
// what earlier passes of the repository left in the backlog, and then does what
// the pass puts off until its last leg. It resolves IncomingBacklog.pagesPerPass
// pages and leaves the rest in the backlog. files is the frontier of the pass,
// nil for a pass over names.
//
// Each page is a write of its own, so between two pages a reader can see some
// callers of a declaration bound and others not. The caller completes its
// mutation after the last page.
//
// A pass with a maxWait serves an unrelated backlog on the side of a save. It
// resolves no pages and only notes what it owes. After a refused write the
// caller owes the whole pass again, as after one in the leg itself.
func (r *Resolver) finishIncomingLeg(stats *ResolveStats, files []string, takeOpts func() RetryTakeOpts, hooks *incomingPageHooks, maxWait time.Duration) {
	if hooks == nil {
		hooks = &incomingPageHooks{}
	}
	overflow := stats.incomingOverflow
	stats.incomingOverflow = nil
	leg := incomingLeg{repo: r.retryRepoPrefix}
	if overflow == nil && (stats.WriteRefused || maxWait > 0 || !r.OwesIncoming()) {
		return
	}
	pages := &incomingPages{graph: r.graph, owed: r.incomingBacklog.take(leg).keys}
	var unchanged []parkedKey
	if overflow != nil {
		if overflow.compare != nil {
			defer func() { r.recordOutgoingParentBindings(*overflow.compare, stats) }()
		}
		for _, key := range overflow.parked {
			if overflow.carry.carried(key.key) {
				unchanged = append(unchanged, key)
			} else {
				pages.owed = owe(pages.owed, key)
			}
		}
	}
	started, resolvedBefore, references := time.Now(), stats.Resolved, 0
	limit := r.incomingBacklog.pagesPerPass()
	defer func() {
		if pages.resumable() {
			r.incomingBacklog.put(leg, incomingDebt{keys: pages.owed})
		}
		if overflow != nil || stats.IncomingPages > 0 {
			incomingPageLog(r.logger, "incoming", stats.IncomingPages, references, stats.Resolved-resolvedBefore, pages.owed, stats.WriteRefused, started)
		}
	}()
	// oweUnchanged is for a pass that did not come to every unlinked reference on
	// the unchanged keys. A later pass has no evidence for them, and neither has
	// the cross-repository pass that follows.
	oweUnchanged := func() {
		for _, key := range unchanged {
			pages.owed = owe(pages.owed, key)
			if stats.changedKeys != nil {
				stats.changedKeys[key.key] = struct{}{}
			}
		}
	}
	if stats.WriteRefused || maxWait > 0 {
		oweUnchanged()
		return
	}

	var ownBound []string // files of the frontier with a reference that a page bound
	page := func(read func() ([]string, map[string][]*graph.Edge, error)) (attempted int, ok bool) {
		if hooks.stop != nil && hooks.stop() {
			return 0, false
		}
		before := slices.Clone(pages.owed)
		edges, ok := r.resolveIncomingPage(pages, read, stats, takeOpts, hooks.observe)
		if !ok {
			pages.owed = before
		}
		if len(edges) > 0 {
			stats.IncomingPages++
		}
		references += len(edges)
		for _, edge := range edges {
			if !graph.IsUnresolvedTarget(edge.To) && slices.Contains(files, edge.FilePath) {
				ownBound = append(ownBound, edge.FilePath)
			}
		}
		return len(edges), ok
	}
	ok := true
	if len(unchanged) > 0 {
		// These declarations are as they were, so only a reference that the
		// re-parse unlinked can bind differently now.
		keys := make([]string, len(unchanged))
		for i, key := range unchanged {
			keys[i] = key.key
		}
		for attempted := graph.MaxIncomingSourceCandidateRows; ok && attempted == graph.MaxIncomingSourceCandidateRows; {
			if stats.IncomingPages >= limit && pages.resumable() {
				oweUnchanged()
				break
			}
			if attempted, ok = page(func() ([]string, map[string][]*graph.Edge, error) { return restubbedPage(r.graph, keys) }); !ok {
				oweUnchanged()
			}
		}
	}
	for ok && !pages.done() && (stats.IncomingPages < limit || !pages.resumable()) {
		_, ok = page(pages.next)
	}
	finished := ok && pages.done()
	if finished {
		stats.IncomingAdmissionRefused, stats.IncomingAdmissionDropped = false, 0
	} else {
		stats.IncomingAdmissionRefused, stats.IncomingAdmissionDropped = true, owedRows(pages.owed)
	}
	r.closeIncomingLeg(stats, files, ownBound, finished)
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
			r.runFileAttributionPassesForFileLocked(path, stats)
		}
	}
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(files)
	} else if finished {
		r.restoreIncrementalTerminalStampsLocked(files)
	}
}

// resolveIncomingPage takes the resolve lock, reads one page and resolves it. It
// returns the references it attempted, and false when the leg must stop. For a store
// that reads a key whole (DeltaWriter, the in-memory graph), that is everything on the
// key: only the writes are cut, and the pass indexes and the lock hold cover all of it.
func (r *Resolver) resolveIncomingPage(pages *incomingPages, read func() ([]string, map[string][]*graph.Edge, error), stats *ResolveStats, takeOpts func() RetryTakeOpts, observe func(started, acquired time.Time)) ([]*graph.Edge, bool) {
	waiting := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if observe != nil {
		observe(waiting, time.Now())
	}
	bridge := r.beginRetryBridgeLocked(takeOpts(), func() bool { return stats.WriteRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	stats.boundKnown = stats.boundKnown && r.nothingLeftBehindLocked()

	keys, byKey, err := read()
	if err != nil {
		r.logger.Warn("resolver: reading parked references failed", zap.Error(err))
		return nil, false
	}
	pending := pendingOn(keys, byKey)
	for _, later := range pages.unread {
		pending = append(pending, pendingOn([]string{later}, pages.unreadRows)...)
	}
	if len(pending) == 0 {
		return nil, true
	}
	r.refreshGoModules()
	clear := r.buildPassIndexesForPending(pending)
	defer clear()
	defer r.clearLookupCache()
	if err := r.warmLookupCache(pending); err != nil {
		stats.Unresolved += len(pending)
		r.logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		return pending, false
	}
	for ; len(keys) > 0 && !stats.WriteRefused; keys, byKey = pages.rest() {
		r.resolveIncomingStubEdgesLocked(keys, byKey, stats)
	}
	// An attempt removes the mark of an unlinked reference. One that still has it
	// was not attempted, and reading on would return it for ever.
	return pending, !stats.WriteRefused && !graph.HasRestubProvenance(pending[0])
}
