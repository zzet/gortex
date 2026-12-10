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

type awaitedToolPublicationKey struct{}

// WithAwaitedToolPublication lets a full-ACK point tool write share an executor
// with other writes. An unmarked tool admission keeps the ordinary point path.
func WithAwaitedToolPublication(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitedToolPublicationKey{}, true)
}

type queuedToolPublication struct {
	path        string
	generation  uint64
	observation *canonicalPointTimer
}

func (p queuedToolPublication) backgroundUnavailable(reason string) {
	if p.observation != nil && p.observation.background != nil {
		p.observation.background.invalidate(reason)
		p.observation.background.publishUnavailable()
	}
}

// Guarded by Watcher.mu. At most one cohort drain waits on the lane. Running
// counts publication work, not callbacks: a subscriber can submit and wait
// for another edit after the lane is released.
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
	if record := w.mutationWaiters[point.path][point.generation].publication; record != nil {
		record.Mark(PublicationToolCohortQueued)
	}
	w.startToolPublicationDrainLocked()
	return false, true
}

func (w *Watcher) startToolPublicationDrainLocked() {
	q := &w.toolPublications
	if w.stopping || q.scheduled || len(q.waiting) == 0 {
		return
	}
	if len(q.waiting) == 1 {
		if q.running != 0 {
			return // A second waiting edit can still turn this into a cohort.
		}
		point := q.waiting[0]
		q.waiting = nil
		q.running++
		w.asyncWork.Add(1)
		go func() {
			defer w.asyncWork.Done()
			w.runTimedPointMutation(point.path, ChangeModified, point.generation, 0, point.observation, true)
		}()
		return
	}
	q.scheduled = true
	q.running++
	w.asyncWork.Add(1)
	go w.drainToolPublications()
}

// The active flag is owned by one executor. Releasing it before callbacks
// lets a queued singleton use the point lane once, even during reentrant edits.
func (w *Watcher) finishToolPublication(active *bool) {
	if active == nil || !*active {
		return
	}
	*active = false
	w.mu.Lock()
	w.toolPublications.running--
	w.startToolPublicationDrainLocked()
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
	landed    map[string]uint64 // graph writes, not accepted receipts
	members   []toolPublicationMember
	result    *IndexResult
	fanout    DerivedFanoutCompleteness
}

func (w *Watcher) drainToolPublications() {
	defer w.asyncWork.Done()
	active := true
	defer w.finishToolPublication(&active)
	ctx, cancel := w.mutationLaneContext()
	defer cancel()
	w.publishQueuedToolPublications(ctx, &active)
}

// The queue stays open until the repository lane becomes available. Check
// that it can batch before opening an output mutation, without using this
// read-only check as a substitute for the protected executor's checks.
type toolPublicationPreparation struct {
	watcher *Watcher
	points  []queuedToolPublication
	indexer *Indexer
	taken   bool
}

func (p *toolPublicationPreparation) prepare() (bool, error) {
	p.taken = true
	p.points = p.watcher.takeToolPublications()
	if len(p.points) < 2 {
		return false, nil
	}
	p.indexer = p.watcher.currentMutationIndexer()
	if p.indexer == nil {
		return false, errWatcherIndexerMissing
	}
	var first string
	for _, point := range p.points {
		path, eligible := p.watcher.toolPublicationCandidate(p.indexer, point)
		if !eligible {
			continue
		}
		if first != "" && path != first {
			return true, nil
		}
		first = path
	}
	return false, nil
}

func (w *Watcher) toolPublicationCandidate(idx *Indexer, point queuedToolPublication) (string, bool) {
	if !w.generationCurrent(point.path, point.generation) || w.reconcileKindWithDisk(point.path, ChangeModified) != ChangeModified {
		return "", false
	}
	if !idx.hasPendingResolutionRetry() && idx.fileMtimeMatches(point.path) {
		return "", false // The point executor owns checked duplicate/unchanged-source proof.
	}
	return idx.prefixPath(idx.relKey(point.path)), true
}

func (w *Watcher) publishQueuedToolPublications(ctx context.Context, active *bool) {
	attempt := newMutationSetPublicationAttempt(time.Now(), 0)
	ctx = context.WithValue(ctx, publicationStampsKey{}, attempt.stamps)

	preparation := toolPublicationPreparation{watcher: w}
	var result toolPublicationResult
	executed := false
	err := w.indexer.coordinateToolPublicationCohort(ctx, &preparation, func() error {
		executed = true
		var err error
		result, err = w.reindexToolPublicationCohort(ctx, preparation.indexer, preparation.points, attempt)
		// These graph changes landed under this lane even when relation
		// rebinding or the later output acceptance does not succeed.
		for i := range result.members {
			w.publishGraphChange(result.members[i].event)
		}
		return err
	})
	points := preparation.points
	if !executed && err != nil && !preparation.taken {
		points = w.takeToolPublications()
	}
	defer clear(points)
	w.finishToolPublication(active)
	if !executed && err != nil {
		retry := retryableMutationError(err)
		for _, point := range points {
			if retry {
				// No executor ran. If the rearm loses ownership, the
				// successor generation or Stop owns this receipt.
				if !w.schedulePointMutationRetry(point.path, ChangeModified, point.generation, 1) {
					point.backgroundUnavailable("serving_attempt_unavailable")
				}
			} else {
				point.backgroundUnavailable("serving_attempt_unavailable")
				w.completeMutationWaitersIfCurrent(point.path, point.generation, err)
			}
		}
		return
	}
	for _, member := range result.members {
		member.point.backgroundUnavailable("coalesced_tool_publication")
	}
	if err == nil && len(result.landed) != 0 {
		w.finishMutationSetPublication(attempt, result.result, nil, time.Now())
	}
	if len(result.members) != 0 {
		if callbacks := w.dispatchToolPublicationMembers(result, err); callbacks != nil {
			// Keep the drain's asyncWork token until its callbacks return,
			// without making any other member wait for them.
			defer callbacks.Wait()
		}
	}
	fallbacks := points[:0]
	for _, point := range points {
		if result.landed[point.path] == point.generation {
			continue // Landed members have their own completion or retry above.
		}
		if !w.generationCurrent(point.path, point.generation) {
			point.backgroundUnavailable("serving_attempt_unavailable")
			continue
		}
		if result.attempted[point.path] == point.generation && retryableMutationError(err) {
			if !w.schedulePointMutationRetry(point.path, ChangeModified, point.generation, 1) {
				point.backgroundUnavailable("serving_attempt_unavailable")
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
				w.runTimedPointMutation(point.path, ChangeModified, point.generation, 0, point.observation, false)
			}()
		}
		defer work.Wait()
	}
	point := fallbacks[0]
	w.runTimedPointMutation(point.path, ChangeModified, point.generation, 0, point.observation, false)
}

func (w *Watcher) dispatchToolPublicationMembers(result toolPublicationResult, err error) *sync.WaitGroup {
	callbackCount := 0
	for i := range result.members {
		if result.members[i].notification.callback != nil {
			callbackCount++
		}
	}
	if err == nil {
		if callbackCount == 0 {
			w.completeStormMutationWaiters(result.landed, result.result, nil, result.fanout)
			return nil
		}
		if readyCount := len(result.members) - callbackCount; readyCount > 0 {
			ready := make(map[string]uint64, readyCount)
			for i := range result.members {
				member := &result.members[i]
				if member.notification.callback == nil {
					ready[member.point.path] = member.point.generation
				}
			}
			w.completeStormMutationWaiters(ready, result.result, nil, result.fanout)
		}
	} else {
		for i := range result.members {
			member := &result.members[i]
			if member.notification.callback == nil {
				w.finishLandedToolPublication(member.point, result.fanout, err)
			}
		}
		if callbackCount == 0 {
			return nil
		}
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
			w.finishLandedToolPublication(point, fanout, err)
		}(member.point, member.notification)
	}
	return &callbacks
}

func (w *Watcher) finishLandedToolPublication(point queuedToolPublication, fanout DerivedFanoutCompleteness, err error) {
	if err != nil {
		if retryableMutationError(err) {
			// Rearm this member only after its own callback returns. The
			// point retry must not complete while that callback is pending.
			w.schedulePointMutationRetry(point.path, ChangeModified, point.generation, 1)
		} else {
			w.completeMutationWaitersIfCurrent(point.path, point.generation, err)
		}
		return
	}
	if !w.completeMutationWaitersGuarded(point.path, point.generation, nil, fanout, true) {
		// A successor can be admitted during the callback. Cover the
		// landed generation without consuming its successor.
		w.noteMutationSuperseded()
		w.completeMutationWaitersGuarded(point.path, point.generation, nil, fanout, false)
	}
}

// Called under the repository lane. Snapshot real before-images, run one
// graph executor, then copy individual callback payloads before releasing it.
func (w *Watcher) reindexToolPublicationCohort(ctx context.Context, idx *Indexer, points []queuedToolPublication, attempt *mutationSetPublicationAttempt) (toolPublicationResult, error) {
	attempt.stamps.switchAttemptControl(patchInspection)
	paths := make([]string, 0, len(points))
	members := make([]toolPublicationMember, 0, len(points))
	changes := make(map[string]watcherFileChange, len(points))
	for _, point := range points {
		graphPath, eligible := w.toolPublicationCandidate(idx, point)
		if !eligible {
			continue
		}
		if _, present := changes[graphPath]; present {
			continue // Different filesystem spellings of one graph file are not independent.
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
	out.landed = make(map[string]uint64, len(members))
	out.members = members[:0]
	for _, member := range members {
		path := member.point.path
		change := changes[member.before.graphKey]
		if failed[path] || change == watcherFileUnchanged {
			continue
		}
		if err != nil && change != watcherFileReparsed {
			continue // Keep the partial-rebind announcement scoped to landed declarations.
		}
		plan := DerivedInvalidationPlan{}
		switch change {
		case watcherFileInert:
			plan.InertFiles = 1
		case watcherFileMetadata:
			plan.MetadataOnlyFiles = 1
		}
		member.event = w.captureCommittedFileChange(idx, path, ChangeModified, member.before, plan, attempt.entered, &member.notification, err == nil)
		out.landed[path] = member.point.generation
		out.members = append(out.members, member)
	}
	if err == nil {
		attempt.members = w.mutationSetPublicationMembers(out.landed)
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
