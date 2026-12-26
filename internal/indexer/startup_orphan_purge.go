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

// ErrStartupOrphanAdmissionBusy is temporary equivalent-prefix topology work.
var ErrStartupOrphanAdmissionBusy = errors.New("indexer: startup orphan admission busy")

type startupPrefixAdmission struct {
	cleanup bool
	users   int
}

// startupPrefixAdmissionLocked shares only admission identity. SQL and the
// existing repository mutation coordinators retain their exact stored keys.
func (mi *MultiIndexer) startupPrefixAdmissionLocked(prefix string) (string, *startupPrefixAdmission) {
	for name, admission := range mi.startupPrefixAdmissions {
		if strings.EqualFold(name, prefix) {
			return name, admission
		}
	}
	return prefix, nil
}

func (mi *MultiIndexer) reserveStartupPrefix(prefix string, cleanup bool) (func(), error) {
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	key, admission := mi.startupPrefixAdmissionLocked(prefix)
	if admission != nil && (admission.cleanup || cleanup) {
		if cleanup {
			return nil, ErrStartupOrphanAdmissionBusy
		}
		return nil, ErrStartupOrphanPending
	}
	if admission == nil {
		if mi.startupPrefixAdmissions == nil {
			mi.startupPrefixAdmissions = make(map[string]*startupPrefixAdmission)
		}
		admission = &startupPrefixAdmission{cleanup: cleanup}
		mi.startupPrefixAdmissions[key] = admission
	}
	admission.users++
	return func() {
		mi.repositoryMutationMu.Lock()
		defer mi.repositoryMutationMu.Unlock()
		admission.users--
		if admission.users == 0 {
			delete(mi.startupPrefixAdmissions, key)
		}
	}, nil
}

func (mi *MultiIndexer) startupOrphanOwnsPrefixLocked(prefix string) bool {
	_, admission := mi.startupPrefixAdmissionLocked(prefix)
	return (admission != nil && admission.cleanup) || mi.startupOrphanPending(prefix)
}

// PurgeUnownedStartupPrefix reserves the same mutation lane used by track and
// reconcile. Discovery is advisory: current config and owners are rechecked
// after lane acquisition. The reservation spans every chunk, the final cut,
// and completed, which runs only after the output receipt has settled.
func (mi *MultiIndexer) PurgeUnownedStartupPrefix(ctx context.Context, prefix string, configured func() bool, purge func() error, completed func()) error {
	if prefix == "" {
		return nil
	}
	lane := mi.repositoryMutationCoordinator(prefix)
	return lane.runExclusive(ctx, func() error {
		release, err := mi.reserveStartupPrefix(prefix, true)
		if err != nil {
			return err
		}
		defer release()
		mi.mu.RLock()
		mi.repositoryMutationMu.Lock()
		lane.mu.Lock()
		unowned := mi.repositoryMutations[prefix] == lane && !lane.closed &&
			lane.bareOwner == nil && lane.cleanupReservation == nil && lane.untrackAdmission == nil
		lane.mu.Unlock()
		for name := range mi.repos {
			if strings.EqualFold(name, prefix) {
				unowned = false
				break
			}
		}
		for name := range mi.pendingRepositoryUntracks {
			if strings.EqualFold(name, prefix) {
				unowned = false
				break
			}
		}
		if unowned {
			for name, alternate := range mi.repositoryMutations {
				if alternate == lane || !strings.EqualFold(name, prefix) {
					continue
				}
				alternate.mu.Lock()
				protected := alternate.closed || alternate.bareOwner != nil ||
					alternate.cleanupReservation != nil || alternate.untrackAdmission != nil
				alternate.mu.Unlock()
				if protected {
					unowned = false
					break
				}
			}
		}
		var reservation *byte
		lane.mu.Lock()
		if unowned && !lane.closed && lane.bareOwner == nil && lane.cleanupReservation == nil && lane.untrackAdmission == nil {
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
		// The prefix is unowned and the lane and cleanup reservation are
		// still held. Name its exact legacy output without inventing a root
		// or source witness. The store claims the prefix before payload writes.
		target := legacyOutputTargetFor(outputStoreIdentity(mi.graph), prefix, "", "")
		receipt, err := mi.outputGenerationAuthority().Begin(ctx, OutputEntryStartupOrphanPurge, target)
		if err != nil {
			return err
		}
		if err := runUnderOutputReceipt(receipt, purge); err != nil {
			return err
		}
		if completed != nil {
			completed()
		}
		return nil
	})
}
