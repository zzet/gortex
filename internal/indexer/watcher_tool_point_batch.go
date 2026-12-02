package indexer

import (
	"container/heap"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

const toolPointBatchLimit = 16

type pointTimerWork struct {
	path        string
	kind        ChangeKind
	generation  uint64
	retry       int
	observation *canonicalPointTimer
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

// runPointTimer parks ready tool edits behind an active watcher callback. The
// owner keeps its existing lifetime token through the handoff so parked paths
// take no mutation slot and Stop can join the eventual drain.
func (w *Watcher) runPointTimer(work pointTimerWork) {
	w.mu.Lock()
	tool := !w.stopping && work.retry == 0 && w.pendingGeneration[work.path] == work.generation &&
		w.mutationWaiters[work.path][work.generation].tool && !dependencyManifestPath(filepath.ToSlash(work.path))
	if tool && w.pointDrainOwners > 0 {
		observation := work.observation
		work.observation = nil // a shared executor cannot inherit a point callback's timing
		w.readyToolPoints.add(work)
		w.mu.Unlock()
		if observation != nil && observation.background != nil {
			observation.background.invalidate("coalesced_tool_point")
			observation.background.publishUnavailable()
		}
		return
	}
	w.pointDrainOwners++
	w.mu.Unlock()

	defer w.finishPointDrainOwner()
	w.runPointTimerWork(work)
}

func (w *Watcher) finishPointDrainOwner() {
	for {
		ready := w.takeReadyToolPoints()
		switch len(ready) {
		case 0:
			return
		case 1:
			w.runPointTimerWork(ready[0])
		default:
			w.runToolPointBatch(ready)
		}
	}
}

func (w *Watcher) runPointTimerWork(work pointTimerWork) {
	publication := w.runPointMutationObserved(work.path, work.kind, work.generation, work.retry, work.observation)
	observation := work.observation
	if observation == nil {
		return
	}
	if publication != nil {
		// Completion and cohort release already ran. This reports the original
		// callback without changing the boundary at which its ticket settles.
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

func (w *Watcher) takeReadyToolPoints() []pointTimerWork {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pointDrainOwners--
	if w.pointDrainOwners > 0 {
		return nil // the last owner will take the next set
	}
	if w.stopping || w.readyToolPoints.Len() == 0 {
		w.readyToolPoints = readyToolPointQueue{}
		return nil
	}
	ready := make([]pointTimerWork, min(w.readyToolPoints.Len(), toolPointBatchLimit))
	for i := range ready {
		ready[i] = heap.Pop(&w.readyToolPoints).(*readyToolPoint).pointTimerWork
	}
	w.pointDrainOwners++
	return ready
}

func (w *Watcher) runToolPointBatch(ready []pointTimerWork) {
	paths := make([]string, 0, len(ready))
	frontier := make(map[string]uint64, len(ready))
	for _, work := range ready {
		paths = append(paths, work.path)
		frontier[work.path] = work.generation
	}
	start := time.Now()
	publication := w.beginMutationSetPublication(frontier, start, 0)
	var stamps *PublicationStamps
	if publication != nil {
		stamps = publication.stamps
	}
	var observation pointBatchObservation
	result, fanout, err := w.executeToolPointBatch(paths, frontier, stamps, &observation)
	if w.logger != nil {
		w.logger.Debug("watcher: coalesced tool point mutations", zap.Int("paths", len(frontier)), zap.Int("duplicates", len(observation.duplicates)), zap.Duration("elapsed", time.Since(start)), zap.Error(err))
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
			w.runPointTimerWork(work)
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

func (w *Watcher) executeToolPointBatch(paths []string, frontier map[string]uint64, stamps *PublicationStamps, observation *pointBatchObservation) (result *IndexResult, fanout DerivedFanoutCompleteness, err error) {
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
		result, fanout, err = w.reindexMutationPathsObserved(paths, true, frontier, stamps, observation)
	})
	return result, fanout, err
}
