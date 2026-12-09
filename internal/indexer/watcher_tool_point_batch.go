package indexer

import (
	"container/heap"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

const (
	toolPointBatchLimit      = 64
	toolPointBatchWorkBudget = 2 * time.Second
	// The tracked single-file patch baseline for #1041 was about 600 ms.
	initialPointPatchWork = 600 * time.Millisecond
)

type pointTimerWork struct {
	path               string
	kind               ChangeKind
	generation         uint64
	retry              int
	observation        *canonicalPointTimer
	observeParkedPoint bool
}

type readyToolPoint struct {
	pointTimerWork
	index int
}

// The heap orders only ready callbacks by generation. Supersession removes
// its path immediately, so popping a bounded set never scans stale entries.
type readyToolPointQueue struct {
	items  []*readyToolPoint
	byPath map[string]*readyToolPoint
}

func (q *readyToolPointQueue) Len() int { return len(q.items) }
func (q *readyToolPointQueue) Less(i, j int) bool {
	return q.items[i].generation < q.items[j].generation
}
func (q *readyToolPointQueue) Swap(i, j int) {
	q.items[i], q.items[j] = q.items[j], q.items[i]
	q.items[i].index, q.items[j].index = i, j
}
func (q *readyToolPointQueue) Push(value any) {
	point := value.(*readyToolPoint)
	point.index = len(q.items)
	q.items = append(q.items, point)
	if q.byPath == nil {
		q.byPath = make(map[string]*readyToolPoint)
	}
	q.byPath[point.path] = point
}
func (q *readyToolPointQueue) Pop() any {
	last := len(q.items) - 1
	point := q.items[last]
	q.items[last] = nil
	q.items = q.items[:last]
	delete(q.byPath, point.path)
	return point
}

func (q *readyToolPointQueue) add(work pointTimerWork) {
	q.remove(work.path)
	heap.Push(q, &readyToolPoint{pointTimerWork: work})
}

func (q *readyToolPointQueue) remove(path string) {
	if point := q.byPath[path]; point != nil {
		heap.Remove(q, point.index)
	}
}

// runPointTimer parks ready tool edits behind a watcher callback or an occupied
// repository lane. The callback that drains keeps its existing lifetime token
// so parked paths take no mutation slot and Stop can join the drain.
func (w *Watcher) runPointTimer(work pointTimerWork) {
	w.mu.Lock()
	tool := !w.stopping && work.retry == 0 && w.pendingGeneration[work.path] == work.generation &&
		w.mutationWaiters[work.path][work.generation].tool && !dependencyManifestPath(filepath.ToSlash(work.path))
	owned := w.pointDrainOwners > 0 || w.drainingToolPoints
	var released <-chan struct{}
	if tool && !owned {
		released = w.indexer.attachedRepositoryMutationCoordinator().laneReleasedIfBusy()
	}
	if tool && (owned || released != nil) {
		observation := work.observation
		work.observeParkedPoint = observation != nil && !observation.successor
		work.observation = nil // a shared executor cannot inherit a point callback's timing
		w.readyToolPoints.add(work)
		if released != nil {
			w.drainingToolPoints = true
		}
		w.mu.Unlock()
		if observation != nil && observation.background != nil {
			observation.background.invalidate("coalesced_tool_point")
			observation.background.publishUnavailable()
		}
		if released != nil {
			w.waitForDirectToolPointDrain(released, mutationLaneTimeout)
		}
		return
	}
	w.pointDrainOwners++
	w.mu.Unlock()

	defer w.finishPointDrainOwner()
	w.runPointTimerWork(work, time.Time{})
}

func (w *Watcher) finishPointDrainOwner() {
	w.mu.Lock()
	w.pointDrainOwners--
	if w.drainingToolPoints {
		w.mu.Unlock()
		return
	}
	// Other watcher callbacks can still be active. Hand off after any owner
	// finishes so overlapping callbacks cannot keep ready edits parked.
	ready := w.takeReadyToolPointsLocked()
	w.mu.Unlock()
	w.drainReadyToolPoints(ready, time.Time{})
}

func (w *Watcher) waitForDirectToolPointDrain(released <-chan struct{}, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(time.Until(deadline))
	select {
	case <-released:
		// A release is an opportunity to enter normal admission. Another
		// waiting lane user can already have received the token.
	case <-timer.C:
	case <-w.done:
	}
	timer.Stop()
	w.mu.Lock()
	ready := w.takeReadyToolPointsLocked()
	w.mu.Unlock()
	w.drainReadyToolPoints(ready, deadline)
}

func (w *Watcher) drainReadyToolPoints(ready []pointTimerWork, deadline time.Time) {
	for len(ready) > 0 {
		switch {
		case !deadline.IsZero() && time.Until(deadline) <= 0:
			// The parked wait timed out before reading source. Retain the
			// current generations and use the normal per-path backoff.
			for _, work := range ready {
				w.schedulePointMutationRetry(work.path, work.kind, work.generation, work.retry+1)
			}
		case len(ready) == 1:
			work := ready[0]
			if work.observeParkedPoint {
				// The drain is executing a real point attempt. Only its new
				// dispatch is observed; the original background timing remains unavailable.
				work.observation = &canonicalPointTimer{entered: time.Now()}
			}
			w.runPointTimerWork(work, deadline)
		default:
			w.runToolPointBatch(ready, deadline)
		}
		w.mu.Lock()
		ready = w.takeReadyToolPointsLocked()
		w.mu.Unlock()
	}
}

func (w *Watcher) runPointTimerWork(work pointTimerWork, deadline time.Time) {
	publication := w.runPointMutationObserved(work.path, work.kind, work.generation, work.retry, work.observation, deadline)
	observation := work.observation
	if observation == nil {
		return
	}
	if publication != nil {
		// Completion and cohort release already ran. This reports the physical
		// attempt without changing the boundary at which its ticket settles.
		finished := time.Now()
		publication.finishPhysicalAttempt(observation.entered, finished, work.retry, w.logger)
		if observation.background != nil {
			observation.background.finish(publication, observation.entered, finished, work.retry)
		}
	} else if observation.background != nil {
		observation.background.invalidate("serving_attempt_unavailable")
		observation.background.publishUnavailable()
	}
}

// takeReadyToolPointsLocked keeps the drain reserved across sets and releases
// it atomically with observing an empty queue under mu.
func (w *Watcher) takeReadyToolPointsLocked() []pointTimerWork {
	if w.stopping || w.readyToolPoints.Len() == 0 {
		w.readyToolPoints = readyToolPointQueue{}
		w.drainingToolPoints = false
		return nil
	}
	w.drainingToolPoints = true
	ready := make([]pointTimerWork, min(w.readyToolPoints.Len(), w.pointBatchLimit()))
	for i := range ready {
		work := heap.Pop(&w.readyToolPoints).(*readyToolPoint).pointTimerWork
		ready[i] = work
		if waiter, ok := w.mutationWaiters[work.path][work.generation]; ok {
			waiter.parkedToolPoint = true
			w.mutationWaiters[work.path][work.generation] = waiter
		}
	}
	return ready
}

func (w *Watcher) parkedToolPointCurrent(path string, generation uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.stopping && w.pendingGeneration[path] == generation && w.mutationWaiters[path][generation].parkedToolPoint
}

func (w *Watcher) pointBatchLimit() int {
	// A single expensive file still needs to make progress.
	return max(1, min(toolPointBatchLimit, int(toolPointBatchWorkBudget/w.pointPatchWork())))
}

func (w *Watcher) pointPatchWork() time.Duration {
	if work := time.Duration(w.pointPatchWorkNS.Load()); work > 0 {
		return work
	}
	return initialPointPatchWork
}

// notePointPatchWork uses the existing patch work interval while the watcher
// holds its repository lane. The lane serializes samples. The moving average
// responds to subsequent patches without sizing the next batch from one spike.
func (w *Watcher) notePointPatchWork(elapsed time.Duration, paths int) {
	if elapsed <= 0 || paths <= 0 {
		return
	}
	perPath := max(time.Nanosecond, elapsed/time.Duration(paths))
	if previous := time.Duration(w.pointPatchWorkNS.Load()); previous > 0 {
		perPath = previous + (perPath-previous)/4
	}
	w.pointPatchWorkNS.Store(int64(perPath))
}

func (w *Watcher) runToolPointBatch(ready []pointTimerWork, deadline time.Time) {
	paths := make([]string, 0, len(ready))
	frontier := make(map[string]uint64, len(ready))
	for _, work := range ready {
		paths = append(paths, work.path)
		frontier[work.path] = work.generation
	}
	estimatedWork := w.pointPatchWork() * time.Duration(len(ready))
	start := time.Now()
	publication := w.beginMutationSetPublication(frontier, start, 0)
	var stamps *PublicationStamps
	if publication != nil {
		stamps = publication.stamps
	}
	var observation pointBatchObservation
	result, fanout, err := w.executeToolPointBatch(paths, frontier, stamps, &observation, deadline)
	if w.logger != nil {
		w.logger.Debug("watcher: coalesced tool point mutations", zap.Int("paths", len(frontier)), zap.Int("selected", len(ready)), zap.Int("duplicates", len(observation.duplicates)), zap.Duration("estimated_work", estimatedWork), zap.Duration("elapsed", time.Since(start)), zap.Error(err))
	}
	if err != nil || result == nil {
		// A failed set does not establish a verdict for every member. Fall
		// back through the normal point path without making new generations.
		for _, work := range ready {
			if !w.generationCurrent(work.path, work.generation) {
				continue
			}
			if retryableMutationError(err) && w.schedulePointMutationRetry(work.path, work.kind, work.generation, 1) {
				continue
			}
			work.retry = 1 // bypass a duplicate check after a partially written set
			w.runPointTimerWork(work, deadline)
		}
		return
	}
	w.completeStormMutationWaiters(observation.duplicates, &IndexResult{}, nil)
	if publication != nil {
		members := publication.members[:0]
		for _, member := range publication.members {
			if frontier[member.path] == member.generation {
				members = append(members, member)
			}
		}
		publication.members, publication.executorFiles = members, len(frontier)
		w.finishMutationSetPublication(publication, result, nil, time.Now())
	}
	w.completeStormMutationWaiters(frontier, result, nil, fanout)
}

func (w *Watcher) executeToolPointBatch(paths []string, frontier map[string]uint64, stamps *PublicationStamps, observation *pointBatchObservation, deadline time.Time) (result *IndexResult, fanout DerivedFanoutCompleteness, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicErr, ok := watcherStoragePanicError("coalesced tool point mutations", recovered)
			if !ok {
				panic(recovered)
			}
			w.logWatcherStorageFailure("coalesced tool point mutations", panicErr)
			err = panicErr
		}
	}()
	var writer *store_sqlite.WriterAttribution
	if stamps != nil {
		writer = stamps.openWriterAttribution()
	}
	store_sqlite.AttributeWriterWrites(writer, func() {
		result, fanout, err = w.reindexMutationPathsObserved(paths, true, frontier, stamps, observation, deadline)
	})
	return result, fanout, err
}
