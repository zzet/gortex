package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Which generation a retirement burst serves.
//
// A generation is fenced (retiring) on its first quantum and removed only on
// its last. The bursts used to rotate the lifecycle cursor to a different
// generation every time, so in a measured run about a hundred generations sat
// fenced and part-swept at once, each getting one burst per lap, and they
// finished in lock-step many minutes later; a parent cannot even be fenced
// until every child's row is gone, so the parents waited on the slowest
// child. The rows deleted per second were the same either way. What changed
// was how many generations those rows ever finished.
//
// A burst now finishes what it started:
//
//  1. the generation the previous burst left fenced with progress, while it
//     has held that priority for less than deferredRetirementActiveCap;
//  2. any other fenced (retiring) generation;
//  3. a leaf — nothing is built on it, so it cannot be refused as "based" —
//     smallest recorded payload first, newest first among equals;
//  4. the lifecycle cursor.
//
// One choice in four first offers a fenced last child with no counted graph
// rows a chance to release its parent. The ordinary quantum must still prove
// every population empty. The active cap and cursor always take precedence.
// Every deferredRetirementCursorTurn-th choice, and the first choice after a
// generation used up its cap, is the cursor's instead, so neither one large
// generation nor a stream of small new ones can starve the rest.

const (
	deferredRetirementActiveCap  = 30 * time.Second
	deferredRetirementCursorTurn = 16
	deferredRetirementFinishTurn = 4
	// retirementCompanionBytes is the largest generation retired as another
	// one's companion; a save of one file is well below it.
	retirementCompanionBytes = 4 << 20
)

// retirementShapes reads the candidates' shapes for one burst; nil when the
// catalog cannot answer, which leaves the cursor to choose.
func (l *CheckoutLifecycle) retirementShapes(ctx context.Context, ordered []int64) map[int64]store_sqlite.RetirementCandidateShape {
	if l.catalog == nil || len(ordered) == 0 {
		return nil
	}
	// Between last-child choices an active generation already has priority.
	// Reuse its immutable ranking hints for an unchanged queue, never its
	// admission: every burst still takes the full retirement fence.
	l.coordMu.Lock()
	prior := l.deferredRetirementShapes
	refresh := l.deferredRetirementActive == 0 || l.deferredRetirementPicks%deferredRetirementFinishTurn == 0
	l.coordMu.Unlock()
	if !refresh && len(prior) == len(ordered) {
		same := true
		for _, id := range ordered {
			if _, ok := prior[id]; !ok {
				same = false
				break
			}
		}
		if same {
			return prior
		}
	}
	shapes, err := l.catalog.RetirementCandidateShapes(ctx, ordered)
	if err != nil {
		return nil
	}
	l.coordMu.Lock()
	l.deferredRetirementShapes = shapes
	l.coordMu.Unlock()
	return shapes
}

// pickDeferredRetirement chooses the generation a burst serves next from the
// newest-first candidates.
func (l *CheckoutLifecycle) pickDeferredRetirement(
	ordered []int64, shapes map[int64]store_sqlite.RetirementCandidateShape, now time.Time,
) int64 {
	if len(ordered) == 0 {
		return 0
	}
	l.coordMu.Lock()
	l.deferredRetirementPicks++
	turn := l.deferredRetirementPicks%deferredRetirementCursorTurn == 0
	finish := l.deferredRetirementPicks%deferredRetirementFinishTurn == 1
	active, since := l.deferredRetirementActive, l.deferredRetirementActiveSince
	capped := int64(0)
	if active != 0 && now.Sub(since) >= deferredRetirementActiveCap {
		capped, active = active, 0
		l.deferredRetirementActive = 0
		turn = true
	}
	l.coordMu.Unlock()
	if turn {
		candidates := ordered
		if capped != 0 && len(ordered) > 1 {
			candidates = withoutGeneration(ordered, capped)
		}
		return l.nextDeferredRetirement(candidates)
	}
	if finish {
		for _, id := range ordered {
			if shapes[id].FinishLastChild {
				return id
			}
		}
	}
	if active != 0 && containsGeneration(ordered, active) {
		return active
	}
	var leaf, smallest int64
	for _, id := range ordered {
		shape, ok := shapes[id]
		if !ok {
			continue
		}
		if shape.State == store_sqlite.ViewGenerationRetiring {
			return id
		}
		if !shape.HasChildren && (leaf == 0 || shape.StorageBytes < smallest) {
			leaf, smallest = id, shape.StorageBytes
		}
	}
	if leaf != 0 {
		return leaf
	}
	return l.nextDeferredRetirement(ordered)
}

// noteDeferredRetirementServed records how the burst left a generation: one
// left fenced with progress keeps the next burst's priority; one removed,
// refused or not advanced gives it up.
func (l *CheckoutLifecycle) noteDeferredRetirementServed(generationID int64, progressed, removed bool, now time.Time) {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if progressed && !removed {
		if l.deferredRetirementActive != generationID {
			l.deferredRetirementActive, l.deferredRetirementActiveSince = generationID, now
		}
		return
	}
	l.deferredRetirementShapes = nil
	if l.deferredRetirementActive == generationID {
		l.deferredRetirementActive = 0
	}
}

func containsGeneration(ids []int64, id int64) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func withoutGeneration(ids []int64, id int64) []int64 {
	out := make([]int64, 0, len(ids))
	for _, candidate := range ids {
		if candidate != id {
			out = append(out, candidate)
		}
	}
	return out
}

// retirementCompanions lists the generations a wide quantum may retire in the
// same transaction as generationID: small ones nothing is built on, in queue
// order. A large one keeps its own quanta, so fencing it early buys nothing.
func retirementCompanions(ordered []int64, shapes map[int64]store_sqlite.RetirementCandidateShape, generationID int64) []int64 {
	var out []int64
	for _, id := range ordered {
		if len(out) == store_sqlite.RetirementCompanionLimit {
			break
		}
		shape, ok := shapes[id]
		if ok && id != generationID && !shape.HasChildren && shape.StorageBytes <= retirementCompanionBytes {
			out = append(out, id)
		}
	}
	return out
}
