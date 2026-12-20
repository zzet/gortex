package indexer

import (
	"context"
	"errors"
	"strings"
)

// ErrStartupOrphanPending tells registration to retry after old rows retire.
var ErrStartupOrphanPending = errors.New("indexer: startup orphan cleanup pending")

func (mi *MultiIndexer) startupOrphanPending(prefix string) bool {
	store, ok := mi.graph.(interface{ StartupOrphanPending(string) bool })
	return ok && store.StartupOrphanPending(prefix)
}

// PurgeUnownedStartupPrefix reserves the same mutation lane used by track and
// reconcile. Discovery is advisory: current config and owners are rechecked
// after lane acquisition. The reservation spans every chunk and the final cut.
func (mi *MultiIndexer) PurgeUnownedStartupPrefix(ctx context.Context, prefix string, configured func() bool, purge func() error) error {
	if prefix == "" {
		return nil
	}
	lane := mi.repositoryMutationCoordinator(prefix)
	return lane.runExclusive(ctx, func() error {
		mi.mu.RLock()
		mi.repositoryMutationMu.Lock()
		lane.mu.Lock()
		unowned := mi.repositoryMutations[prefix] == lane && !lane.closed &&
			lane.bareOwner == nil && lane.cleanupReservation == nil && lane.untrackAdmission == nil
		folded := strings.ToLower(prefix)
		for name := range mi.repos {
			if strings.ToLower(name) == folded {
				unowned = false
				break
			}
		}
		for name := range mi.pendingRepositoryUntracks {
			if strings.ToLower(name) == folded {
				unowned = false
				break
			}
		}
		var reservation *byte
		if unowned {
			reservation = new(byte)
			lane.cleanupReservation = reservation
		}
		lane.mu.Unlock()
		mi.repositoryMutationMu.Unlock()
		mi.mu.RUnlock()
		if reservation == nil {
			return nil
		}
		defer func() {
			lane.mu.Lock()
			if lane.cleanupReservation == reservation {
				lane.cleanupReservation = nil
			}
			lane.mu.Unlock()
		}()
		if ctx.Err() != nil || configured() {
			return ctx.Err()
		}
		return purge()
	})
}
