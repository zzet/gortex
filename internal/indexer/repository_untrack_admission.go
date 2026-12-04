package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var errRepositoryUntrackInProgress = errors.New("indexer: repository untrack admission is already reserved")

// holdRepositoryRegistration counts publication by an exact live owner as
// admitted work, including a same-root TrackRepo deduplication. No lock is
// held while that owner records its catalog identity, watcher or config.
func (mi *MultiIndexer) holdRepositoryRegistration(expected prefixOwnerWitness) (func(), error) {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	if mi.repos[expected.prefix] != expected.meta || expected.meta == nil {
		return nil, errPrefixOwnerChanged
	}
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	if mi.lifecycleClosed {
		return nil, errMultiIndexerClosed
	}
	c := mi.repositoryMutations[expected.prefix]
	if c == nil {
		return nil, errPrefixOwnerChanged
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bareOwner != nil || c.untrackAdmission != nil {
		return nil, errRepositoryUntrackInProgress
	}
	if c.closed {
		return nil, errRepositoryMutationCoordinatorClosed
	}
	c.workCount++
	return sync.OnceFunc(c.finishWork), nil
}

// fenceLegacyRepositoryUntrack runs before legacy watcher detachment. An
// already-admitted reversible cleanup keeps its live watcher until it commits.
// If the legacy path wins, its existing permanent drain remains authoritative.
func (mi *MultiIndexer) fenceLegacyRepositoryUntrack(prefix string) error {
	for {
		c := mi.repositoryMutationCoordinator(prefix)
		mi.repositoryMutationMu.Lock()
		if mi.lifecycleClosed {
			mi.repositoryMutationMu.Unlock()
			return errMultiIndexerClosed
		}
		if mi.repositoryMutations[prefix] != c {
			mi.repositoryMutationMu.Unlock()
			continue
		}
		c.mu.Lock()
		if c.bareOwner != nil || c.untrackAdmission != nil {
			c.mu.Unlock()
			mi.repositoryMutationMu.Unlock()
			return errRepositoryUntrackInProgress
		}
		c.closeAndDrainLocked()
		c.mu.Unlock()
		mi.repositoryMutationMu.Unlock()
		return nil
	}
}

// repositoryUntrackAdmission fences one exact, still-readable registration.
// Ordinary registry withdrawal and completed cleanup belong to the caller
// after the storage operation reports a durable commit.
type repositoryUntrackAdmission struct {
	owner       *MultiIndexer
	expected    prefixOwnerWitness
	indexer     *Indexer
	coordinator *repositoryMutationCoordinator
	drained     <-chan struct{}
	done        chan struct{}
	committed   bool // guarded by coordinator.mu
	finalizing  bool // guarded by coordinator.mu
}

func (mi *MultiIndexer) beginRepositoryUntrackAdmission(expected prefixOwnerWitness) (*repositoryUntrackAdmission, error) {
	if expected.prefix == "" || expected.meta == nil {
		return nil, errPrefixIdentityUnknown
	}
	mi.mu.RLock()
	idx := mi.indexers[expected.prefix]
	mi.mu.RUnlock()
	c, current := mi.repositoryMutationCoordinatorForTeardownSnapshot(expected.prefix, expected.meta, idx)
	if !current {
		return nil, errPrefixOwnerChanged
	}

	mi.mu.RLock()
	defer mi.mu.RUnlock()
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()

	if mi.lifecycleClosed {
		return nil, errMultiIndexerClosed
	}
	if err := mi.validatePrefixCleanupOwnerLocked(expected.prefix, &expected); err != nil {
		return nil, err
	}
	if mi.repos[expected.prefix] != expected.meta || mi.indexers[expected.prefix] != idx ||
		mi.repositoryMutations[expected.prefix] != c {
		return nil, errPrefixOwnerChanged
	}
	if c.closed || c.bareOwner != nil || c.cleanupReservation != nil || c.untrackAdmission != nil || mi.pendingRepositoryUntracks[expected.prefix] != nil {
		return nil, fmt.Errorf("%w for %s", errRepositoryUntrackInProgress, expected.prefix)
	}
	a := &repositoryUntrackAdmission{
		owner: mi, expected: expected, indexer: idx, coordinator: c,
		drained: c.workDrainLocked(), done: make(chan struct{}),
	}
	c.untrackAdmission = a
	return a, nil
}

// wait validates the same owner after every previously admitted mutation has
// drained. The reservation does not acquire the batch or topology gates, so
// admitted mutations can finish in their normal batch-before-lane order.
func (a *repositoryUntrackAdmission) wait(ctx context.Context) error {
	if err := waitRepositoryMutationDrain(ctx, a.drained); err != nil {
		return err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return a.verify(false)
}

// commit is called only after the actual durable transaction commits. It
// permanently closes admission while keeping the untrack reservation held.
// The caller must carry the same handle through owned finalization and release.
func (a *repositoryUntrackAdmission) commit() error {
	return a.verify(true)
}

func (a *repositoryUntrackAdmission) verify(commit bool) error {
	mi, c := a.owner, a.coordinator
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if mi.repos[a.expected.prefix] != a.expected.meta || mi.indexers[a.expected.prefix] != a.indexer ||
		mi.repositoryMutations[a.expected.prefix] != c || c.untrackAdmission != a {
		return errPrefixOwnerChanged
	}
	if c.workCount != 0 {
		return fmt.Errorf("indexer: repository mutations for %s are still draining", a.expected.prefix)
	}
	if commit {
		c.closeAndDrainLocked()
		a.committed = true
	} else if c.closed || mi.lifecycleClosed {
		return errMultiIndexerClosed
	}
	return nil
}

// claimFinalization gives exactly one caller the postcommit continuation. A
// provisional, released, foreign or already claimed reservation cannot use it.
func (a *repositoryUntrackAdmission) claimFinalization(mi *MultiIndexer) error {
	if a == nil || a.owner != mi {
		return errPrefixOwnerChanged
	}
	c := a.coordinator
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.untrackAdmission != a || !a.committed {
		return errPrefixOwnerChanged
	}
	if a.finalizing {
		return errRepositoryUntrackInProgress
	}
	if mi.repos[a.expected.prefix] != a.expected.meta || mi.indexers[a.expected.prefix] != a.indexer ||
		mi.repositoryMutations[a.expected.prefix] != c {
		return errPrefixOwnerChanged
	}
	a.finalizing = true
	return nil
}

// detachCompleted removes the continuation and the exact reservation together,
// after all owned lifecycle work. A closer either sees the held coordinator
// and joins it or observes that this cleanup is already complete.
func (a *repositoryUntrackAdmission) detachCompleted() error {
	mi, prefix := a.owner, a.expected.prefix
	mi.mu.RLock()
	state := mi.pendingRepositoryUntracks[prefix]
	mi.mu.RUnlock()
	if state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.completed {
			_, detached := mi.detachRepositoryUntrackContinuation(prefix, state, a.coordinator, nil, a)
			if detached {
				return nil
			}
		}
	}
	return fmt.Errorf("%w for %s", errRepositoryUntrackContinuationChanged, prefix)
}

// release reverses only this handle's provisional reservation. An independent
// permanent close or this handle's committed close is never reopened.
func (a *repositoryUntrackAdmission) release() {
	c := a.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.untrackAdmission == a && !a.finalizing {
		a.releaseLocked()
	}
}

func (a *repositoryUntrackAdmission) releaseAfterFinalization() {
	c := a.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.untrackAdmission == a {
		a.releaseLocked()
	}
}

func (a *repositoryUntrackAdmission) releaseLocked() {
	a.coordinator.untrackAdmission = nil
	close(a.done)
}
