package indexer

import (
	"context"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	toolPublicationCohortSize = 8
	toolPublicationQueueLimit = 64
)

type queuedToolPublication struct {
	path       string
	generation uint64
}

// Guarded by Watcher.mu. At most one drain is waiting to take the queue at
// lane admission. A running publication does not own the queue while calling
// out to subscribers: a callback can itself submit and wait for an edit.
type toolPublicationQueue struct {
	waiting   []queuedToolPublication
	running   int
	scheduled bool
}

func (w *Watcher) admitToolPublication(point queuedToolPublication) (leader, queued bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	q := &w.toolPublications
	if w.stopping || w.pendingGeneration[point.path] != point.generation {
		return false, false
	}
	if q.running == 0 {
		q.running++
		return true, false // Leave an idle publication on the ordinary point path.
	}
	if len(q.waiting) == toolPublicationQueueLimit {
		return false, false // Preserve the existing point admission under overflow.
	}
	q.waiting = append(q.waiting, point)
	w.startToolPublicationDrainLocked()
	return false, true
}

func (w *Watcher) startToolPublicationDrainLocked() {
	q := &w.toolPublications
	if w.stopping || q.scheduled || len(q.waiting) == 0 {
		return
	}
	q.scheduled = true
	q.running++
	w.asyncWork.Add(1)
	go w.drainToolPublications()
}

func (w *Watcher) finishToolPublication() {
	w.mu.Lock()
	w.toolPublications.running--
	w.mu.Unlock()
}

func (w *Watcher) takeToolPublications() []queuedToolPublication {
	w.mu.Lock()
	defer w.mu.Unlock()
	q := &w.toolPublications
	q.scheduled = false
	if w.stopping {
		return nil // Stop owns all pending receipts.
	}
	n := min(len(q.waiting), toolPublicationCohortSize)
	items := q.waiting[:n:n]
	q.waiting = q.waiting[n:]
	if len(q.waiting) == 0 {
		q.waiting = nil
	}
	w.startToolPublicationDrainLocked()
	return items
}

type toolPublicationMember struct {
	before       pointFileBefore
	point        queuedToolPublication
	event        GraphChangeEvent
	notification symbolChangeNotification
}

type toolPublicationResult struct {
	attempted map[string]uint64
	completed map[string]uint64
	members   []toolPublicationMember
	result    *IndexResult
	fanout    DerivedFanoutCompleteness
}

func (w *Watcher) drainToolPublications() {
	defer w.asyncWork.Done()
	defer w.finishToolPublication()
	ctx, cancel := w.mutationLaneContext()
	defer cancel()
	w.publishQueuedToolPublications(ctx)
}

func (w *Watcher) publishQueuedToolPublications(ctx context.Context) {
	attempt := newMutationSetPublicationAttempt(time.Now(), 0)
	ctx = context.WithValue(ctx, publicationStampsKey{}, attempt.stamps)

	var points []queuedToolPublication
	var result toolPublicationResult
	entered := false
	err := w.indexer.coordinateRepositoryMutationPreparedSource(ctx, OutputEntryWatcherPatchGraph, nil, func(_ func(*OutputSourceContent)) error {
		entered = true
		points = w.takeToolPublications()
		if len(points) < 2 {
			return nil
		}
		idx := w.currentMutationIndexer()
		if idx == nil {
			return errWatcherIndexerMissing
		}
		var err error
		result, err = w.reindexToolPublicationCohort(ctx, idx, points, attempt)
		if err == nil {
			// The history and event channel follow graph commit order. Only
			// the nonblocking announcement belongs under the repository lane.
			for i := range result.members {
				w.publishGraphChange(result.members[i].event)
			}
		}
		return err
	})
	if !entered {
		points = w.takeToolPublications()
		retry := retryableMutationError(err)
		for _, point := range points {
			if retry {
				// No executor ran. If the rearm loses ownership, the
				// successor generation or Stop owns this receipt.
				w.schedulePointMutationRetry(point.path, ChangeModified, point.generation, 1)
			} else {
				w.completeMutationWaitersIfCurrent(point.path, point.generation, err)
			}
		}
		clear(points)
		return
	}
	defer clear(points)
	if len(result.completed) != 0 {
		w.finishMutationSetPublication(attempt, result.result, nil, time.Now())
	}
	if len(result.members) != 0 {
		if callbacks := w.dispatchToolPublicationMembers(result); callbacks != nil {
			// Keep the drain's asyncWork token until its callbacks return,
			// without making any other member wait for them.
			defer callbacks.Wait()
		}
	}
	fallbacks := points[:0]
	for _, point := range points {
		if (err == nil && result.completed[point.path] == point.generation) || !w.generationCurrent(point.path, point.generation) {
			continue
		}
		if result.attempted[point.path] == point.generation && retryableMutationError(err) {
			if !w.schedulePointMutationRetry(point.path, ChangeModified, point.generation, 1) {
				w.completeMutationWaitersIfCurrent(point.path, point.generation, err)
			}
			continue
		}
		fallbacks = append(fallbacks, point)
	}
	if len(fallbacks) == 0 {
		return
	}
	// Keep the singleton inline. Each sibling goes through the point
	// executor's bounded admission, without waiting for another's callback.
	if len(fallbacks) > 1 {
		var work sync.WaitGroup
		work.Add(len(fallbacks) - 1)
		for _, point := range fallbacks[1:] {
			go func() {
				defer work.Done()
				w.runPointMutation(point.path, ChangeModified, point.generation, 0)
			}()
		}
		defer work.Wait()
	}
	point := fallbacks[0]
	w.runPointMutation(point.path, ChangeModified, point.generation, 0)
}

func (w *Watcher) dispatchToolPublicationMembers(result toolPublicationResult) *sync.WaitGroup {
	complete := len(result.completed) != 0
	callbackCount := 0
	for i := range result.members {
		if result.members[i].notification.callback != nil {
			callbackCount++
		}
	}
	if callbackCount == 0 {
		w.completeStormMutationWaiters(result.completed, result.result, nil, result.fanout)
		return nil
	}
	if readyCount := len(result.members) - callbackCount; complete && readyCount > 0 {
		ready := make(map[string]uint64, readyCount)
		for i := range result.members {
			member := &result.members[i]
			if member.notification.callback == nil {
				ready[member.point.path] = member.point.generation
			}
		}
		w.completeStormMutationWaiters(ready, result.result, nil, result.fanout)
	}

	var callbacks sync.WaitGroup
	callbacks.Add(callbackCount)
	fanout := result.fanout
	for i := range result.members {
		member := &result.members[i]
		if member.notification.callback == nil {
			continue
		}
		go func(point queuedToolPublication, notification symbolChangeNotification) {
			defer callbacks.Done()
			notification.dispatch()
			if complete && !w.completeMutationWaitersGuarded(point.path, point.generation, nil, fanout, true) {
				// A successor can be admitted during the callback. Cover
				// the landed generation without consuming its successor.
				w.noteMutationSuperseded()
				w.completeMutationWaitersGuarded(point.path, point.generation, nil, fanout, false)
			}
		}(member.point, member.notification)
	}
	return &callbacks
}

// Called under the repository lane. Snapshot real before-images, run one
// graph executor, then copy individual callback payloads before releasing it.
func (w *Watcher) reindexToolPublicationCohort(ctx context.Context, idx *Indexer, points []queuedToolPublication, attempt *mutationSetPublicationAttempt) (toolPublicationResult, error) {
	attempt.stamps.switchAttemptControl(patchInspection)
	paths := make([]string, 0, len(points))
	members := make([]toolPublicationMember, 0, len(points))
	changes := make(map[string]watcherFileChange, len(points))
	for _, point := range points {
		if !w.generationCurrent(point.path, point.generation) || w.reconcileKindWithDisk(point.path, ChangeModified) != ChangeModified {
			continue
		}
		graphPath := idx.prefixPath(idx.relKey(point.path))
		if _, present := changes[graphPath]; present {
			continue // Different filesystem spellings of one graph file are not independent.
		}
		if !idx.hasPendingResolutionRetry() && idx.fileMtimeMatches(point.path) {
			continue // The point executor owns checked duplicate/unchanged-source proof.
		}
		changes[graphPath] = watcherFileUnchanged
		paths = append(paths, point.path)
		members = append(members, toolPublicationMember{point: point, before: capturePointFileBefore(idx, point.path, ChangeModified)})
	}
	if len(paths) < 2 {
		return toolPublicationResult{}, nil
	}
	sort.Strings(paths)
	frontier := make(map[string]uint64, len(members))
	for _, member := range members {
		frontier[member.point.path] = member.point.generation
	}
	result, fanout, err := w.reindexMutationPathsRawObserved(ctx, idx, paths, true, frontier, attempt.stamps, changes)
	out := toolPublicationResult{attempted: frontier, result: result, fanout: fanout}
	if result == nil || (err != nil && !result.ResolutionWriteRefused) {
		return out, err
	}
	failed := make(map[string]bool, len(result.FailedFiles))
	for _, path := range result.FailedFiles {
		failed[filepath.Clean(path)] = true
	}
	if err == nil {
		out.completed = make(map[string]uint64, len(members))
	}
	out.members = members[:0]
	for _, member := range members {
		path := member.point.path
		change := changes[member.before.graphKey]
		if failed[path] || change == watcherFileUnchanged {
			continue
		}
		if err != nil {
			// The rebind failed after these declarations landed. Send
			// the original symbol delta, but leave the receipt to retry.
			if change == watcherFileReparsed {
				w.captureSymbolChange(&member.notification, member.before.callbackPath, member.before.symbols, callbackSymbols(idx.graph.GetFileNodes(member.before.graphKey)))
				if member.notification.callback != nil {
					out.members = append(out.members, member)
				}
			}
			continue
		}
		plan := DerivedInvalidationPlan{}
		switch change {
		case watcherFileInert:
			plan.InertFiles = 1
		case watcherFileMetadata:
			plan.MetadataOnlyFiles = 1
		}
		member.event = w.capturePointFileChange(idx, path, ChangeModified, member.before, plan, attempt.entered, &member.notification)
		out.completed[path] = member.point.generation
		out.members = append(out.members, member)
	}
	if err == nil {
		attempt.members = w.mutationSetPublicationMembers(out.completed)
		attempt.executorFiles = len(paths)
	}
	return out, err
}

type watcherFileChange uint8

const (
	watcherFileUnchanged watcherFileChange = iota
	watcherFileInert
	watcherFileMetadata
	watcherFileReparsed
)

// The cohort supplies only its own graph paths. Do not copy classifications
// for unrelated dependency work, and do not erase an actual reparse on retry.
func (b *reparsePendingEnrichmentBatch) noteWatcherFileChange(path string, change watcherFileChange) {
	if b != nil {
		if before, tracked := b.watcherFileChanges[path]; tracked && change > before {
			b.watcherFileChanges[path] = change
		}
	}
}
