package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

type bareOwnerRecoveryKey struct{}
type bareOwnerFence struct {
	source, target    graphview.RepositoryOwner
	readers, recovery *graphview.RepositoryDrain
	publisher         <-chan struct{}
	refs              *repositoryRefViewDrain
	lane              *repositoryMutationCoordinator
	laneDrained       <-chan struct{}
	writers           *bareOwnerWriterFence
}
type bareOwnerWriterFence struct {
	keys      []string
	remaining int
	drained   chan struct{}
}

func bareOwnerRecovery(ctx context.Context, prefix string) bool {
	return bareOwnerRecoveryDrain(ctx, prefix) != nil
}

func bareOwnerRecoveryDrain(ctx context.Context, prefix string) *graphview.RepositoryDrain {
	if ctx != nil {
		if f, ok := ctx.Value(bareOwnerRecoveryKey{}).(*bareOwnerFence); ok && f.target.RepoPrefix == prefix {
			return f.recovery
		}
	}
	return nil
}

func publicationOwner(o graphview.RepositoryOwner) store_sqlite.DedicatedBaseOwner {
	return store_sqlite.DedicatedBaseOwner{CheckoutID: o.CheckoutID, Incarnation: o.Incarnation}
}

func (l *CheckoutLifecycle) validateBareOwnerFence(ctx context.Context, source, target graphview.RepositoryOwner) (store_sqlite.BareOwnerTransition, error) {
	r, found, err := l.catalog.BareOwnerTransition(ctx, source.GraphID)
	if err == nil && (!found || r.Phase == store_sqlite.BareOwnerComplete || bareRuntimeOwner(r, r.Source) != source || bareRuntimeOwner(r, r.Target) != target) {
		err = fmt.Errorf("%w: bare-owner journal changed", store_sqlite.ErrCatalogStaleGuard)
	}
	return r, err
}

// Keep each admission closed across a partial failure. The caller holds repositoryAdmissionMu.
func (l *CheckoutLifecycle) fenceBareOwnerLocked(record store_sqlite.BareOwnerTransition) (*bareOwnerFence, error) {
	source, target := bareRuntimeOwner(record, record.Source), bareRuntimeOwner(record, record.Target)
	if l.repositoryAdmissionsClosed {
		return nil, graphview.ErrRepositoryAdmissionsStopped
	}
	if l.repositoryClosing[source.GraphID] != nil {
		return nil, graphview.ErrRepositoryAdmissionClosed
	}
	f := l.bareOwnerAdmissions[source.GraphID]
	if f == nil {
		if previous, ok := l.repositoryOwners[source.GraphID]; ok && previous != source {
			return nil, graphview.ErrRepositoryOwnerConflict
		}
		f = &bareOwnerFence{source: source, target: target}
		if l.bareOwnerAdmissions == nil {
			l.bareOwnerAdmissions = make(map[string]*bareOwnerFence)
		}
		l.bareOwnerAdmissions[source.GraphID] = f
	} else if f.source != source || f.target != target {
		return nil, graphview.ErrRepositoryOwnerConflict
	}
	if f.readers == nil {
		handle, err := l.leases.RegisterRepositoryOwnerHandle(source, nil)
		if err != nil {
			return nil, err
		}
		f.readers, err = l.leases.CloseRepositoryRegistrationForTransfer(handle)
		if err != nil {
			return nil, err
		}
		if l.repositoryOwners == nil {
			l.repositoryOwners = make(map[string]graphview.RepositoryOwner)
		}
		l.repositoryOwners[source.GraphID] = source
	}
	if f.lane == nil {
		output := outputStoreIdentity(l.mi.graph)
		keys := []string{
			legacyOutputTargetFor(output, source.RepoPrefix, "", "").OwnerKey,
			legacyOutputTargetFor(output, "", record.BareRoot, "").OwnerKey,
			legacyOutputTargetFor(output, "", record.TargetRoot, "").OwnerKey,
		}
		lane, drain, err := l.mi.fenceBareOwnerLane(f, keys)
		if err != nil {
			return nil, err
		}
		f.lane, f.laneDrained = lane, drain
	}
	if f.publisher == nil {
		r, ok := l.dedicatedBaseCleanupRuntime.(*DedicatedBaseRuntime)
		if !ok || r == nil || r.dedicatedBaseRuntime == nil {
			return nil, fmt.Errorf("bare owner transfer requires an installed publisher runtime")
		}
		drain, err := r.fenceBareOwnerPublisher(f)
		if err != nil {
			return nil, err
		}
		f.publisher = drain
	}
	if f.refs == nil {
		f.refs = l.closeRepositoryRefViews(source.RepoPrefix)
	}
	return f, nil
}

func (l *CheckoutLifecycle) drainBareOwner(ctx context.Context, source, target graphview.RepositoryOwner) error {
	l.repositoryAdmissionMu.Lock()
	record, err := l.validateBareOwnerFence(ctx, source, target)
	if err != nil {
		l.repositoryAdmissionMu.Unlock()
		return err
	}
	f, err := l.fenceBareOwnerLocked(record)
	l.repositoryAdmissionMu.Unlock()
	if err != nil {
		return err
	}
	if err := l.detachWatcherContext(ctx, source.RepoPrefix); err != nil && !errors.Is(err, errWatcherAbsent) {
		return err
	}
	l.closeRepositoryCoordinators(source.RepoPrefix)
	for _, ch := range []<-chan struct{}{f.publisher, f.refs.done, f.writers.drained, f.laneDrained, f.readers.Done()} {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	l.closeRepositoryCoordinators(source.RepoPrefix)
	// Detached builds can outlive the request that joined them. Historical reader leases remain valid.
	filter := store_sqlite.ViewGenerationFilter{GraphID: source.GraphID}
	for {
		rows, err := l.catalog.ListViewGenerations(ctx, filter)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]int64, len(rows))
		for i, row := range rows {
			ids[i] = row.GenerationID
		}
		if err := l.store.WaitPayloadBuildFlights(ctx, ids...); err != nil {
			return err
		}
		filter.BeforeGenerationID = ids[len(ids)-1]
	}
}

func (l *CheckoutLifecycle) replaceBareOwner(ctx context.Context, source, target graphview.RepositoryOwner) (context.Context, error) {
	l.repositoryAdmissionMu.Lock()
	defer l.repositoryAdmissionMu.Unlock()
	r, err := l.validateBareOwnerFence(ctx, source, target)
	if err != nil {
		return nil, err
	}
	if r.Phase != store_sqlite.BareOwnerRebuilding || r.OperatorRequired {
		return nil, store_sqlite.ErrCatalogStaleGuard
	}
	f := l.bareOwnerAdmissions[source.GraphID]
	if f == nil || f.source != source || f.target != target || !f.drained() {
		return nil, graphview.ErrRepositoryLeaseInUse
	}
	if f.recovery == nil {
		f.recovery, err = l.leases.ReplaceDrainedOwner(f.readers, target, true, func() error {
			return l.dedicatedBaseCleanupRuntime.(*DedicatedBaseRuntime).replaceBareOwnerPublisher(f, target, true)
		})
		if err != nil {
			return nil, err
		}
		l.repositoryOwners[target.GraphID] = target
	}
	return context.WithValue(ctx, bareOwnerRecoveryKey{}, f), nil
}

func (f *bareOwnerFence) drained() bool {
	return channelClosed(f.laneDrained) && f.writers != nil && f.refs != nil && channelClosed(f.refs.done) && channelClosed(f.writers.drained) && channelClosed(f.publisher) && channelClosed(f.readers.Done())
}

func (l *CheckoutLifecycle) openBareOwner(ctx context.Context, owner graphview.RepositoryOwner) error {
	l.repositoryAdmissionMu.Lock()
	defer l.repositoryAdmissionMu.Unlock()
	f := l.bareOwnerAdmissions[owner.GraphID]
	if f == nil {
		return graphview.ErrRepositoryOwnerUnknown
	}
	r, found, err := l.catalog.BareOwnerTransition(ctx, owner.GraphID)
	if err != nil {
		return err
	}
	allowed := !found && owner == f.source && f.recovery == nil || found && r.Phase == store_sqlite.BareOwnerComplete && owner == f.target && bareRuntimeOwner(r, r.Target) == owner
	if !allowed {
		return store_sqlite.ErrCatalogStaleGuard
	}
	graph, found, err := l.catalog.GetDedicatedGraph(ctx, owner.GraphID)
	if err != nil {
		return err
	}
	if !found || graph.OwnerCheckoutID != owner.CheckoutID || graph.RepoPrefix != owner.RepoPrefix || graph.State != store_sqlite.DedicatedGraphReady {
		return store_sqlite.ErrCatalogStaleGuard
	}
	if !f.drained() {
		return graphview.ErrRepositoryLeaseInUse
	}
	if err := l.finalizeRepositoryRefViews(f.refs); err != nil {
		return err
	}
	drain := f.readers
	if f.recovery != nil {
		drain = f.recovery
	}
	_, err = l.leases.ReplaceDrainedOwner(drain, owner, false, func() error {
		return l.dedicatedBaseCleanupRuntime.(*DedicatedBaseRuntime).replaceBareOwnerPublisher(f, owner, false)
	})
	if err != nil {
		return err
	}
	f.lane.mu.Lock()
	f.lane.bareOwner = nil
	f.lane.mu.Unlock()
	l.mi.outputGenerationAuthority().releaseBareOwnerWriters(f.writers)
	l.repositoryOwners[owner.GraphID] = owner
	delete(l.bareOwnerAdmissions, owner.GraphID)
	return nil
}

// bareOwnerOpened reports that owner already serves the graph and no transfer fence remains.
func (l *CheckoutLifecycle) bareOwnerOpened(owner graphview.RepositoryOwner) bool {
	l.repositoryAdmissionMu.Lock()
	defer l.repositoryAdmissionMu.Unlock()
	return l.bareOwnerAdmissions[owner.GraphID] == nil && l.repositoryOwners[owner.GraphID] == owner
}

func (a *OutputGenerationAuthority) fenceBareOwnerWriters(keys []string) (*bareOwnerWriterFence, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, ErrOutputMutationAuthorityClosed
	}
	if a.bareOwners == nil {
		a.bareOwners = make(map[string]*bareOwnerWriterFence)
	}
	gate := &bareOwnerWriterFence{keys: keys, drained: make(chan struct{})}
	for _, key := range keys {
		if a.bareOwners[key] != nil {
			return nil, graphview.ErrRepositoryOwnerConflict
		}
	}
	for _, key := range keys {
		a.bareOwners[key] = gate
	}
	for owner, s := range a.owners {
		if a.bareOwners[s.prefixKey] == gate || a.bareOwners[owner] == gate {
			gate.remaining += s.live
		}
	}
	if gate.remaining == 0 {
		close(gate.drained)
	}
	return gate, nil
}

func (r *dedicatedBaseRuntime) fenceBareOwnerPublisher(f *bareOwnerFence) (<-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.admissionClosed {
		return nil, errDedicatedBaseRuntimeClosed
	}
	owner := publicationOwner(f.source)
	slot, err := r.ownerAdmissionLocked(f.source.GraphID, owner)
	if err != nil {
		return nil, err
	}
	if slot.closing || slot.recovery != nil {
		return nil, errDedicatedBaseRuntimeClosed
	}
	slot.owner, slot.recovery, slot.closing = owner, f, true
	r.finishOwnerDrainLocked(slot)
	return slot.drained, nil
}

func (r *dedicatedBaseRuntime) replaceBareOwnerPublisher(f *bareOwnerFence, owner graphview.RepositoryOwner, private bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.admissionClosed {
		return errDedicatedBaseRuntimeClosed
	}
	slot := r.ownerAdmissions[owner.GraphID]
	if slot == nil || slot.recovery != f || slot.active != 0 {
		return errDedicatedBaseRuntimeClosed
	}
	if f.recovery == nil {
		if slot.owner != publicationOwner(f.source) || !slot.closing || slot.drained != f.publisher || !slot.drainedClosed {
			return errDedicatedBaseRuntimeClosed
		}
	} else if slot.owner != publicationOwner(f.target) || slot.closing {
		return errDedicatedBaseRuntimeClosed
	}
	next := &dedicatedBaseOwnerAdmission{owner: publicationOwner(owner), drained: make(chan struct{})}
	if private {
		next.recovery = f
	}
	r.ownerAdmissions[owner.GraphID] = next
	return nil
}

func (f *bareOwnerWriterFence) owns(target OutputMutationTarget) bool {
	return slices.Contains(f.keys, target.OwnerKey) || slices.Contains(f.keys, target.prefixKey)
}

func (mi *MultiIndexer) bareOwnerWriterFenced(prefix string) bool {
	if mi == nil {
		return false
	}
	key := legacyOutputTargetFor(outputStoreIdentity(mi.graph), prefix, "", "").OwnerKey
	a := mi.outputGenerationAuthority()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bareOwners[key] != nil
}

// Reserve the stable mutation lane before its previously admitted jobs reach an output receipt.
func (mi *MultiIndexer) fenceBareOwnerLane(f *bareOwnerFence, keys []string) (*repositoryMutationCoordinator, <-chan struct{}, error) {
	prefix := f.source.RepoPrefix
	lane := mi.repositoryMutationCoordinator(prefix)
	mi.repositoryMutationMu.Lock()
	defer mi.repositoryMutationMu.Unlock()
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if mi.lifecycleClosed || mi.startupOrphanOwnsPrefixLocked(prefix) || mi.repositoryMutations[prefix] != lane || lane.closed || lane.bareOwner != nil || lane.cleanupReservation != nil || lane.untrackAdmission != nil {
		return nil, nil, graphview.ErrRepositoryOwnerConflict
	}
	gate, err := mi.outputGenerationAuthority().fenceBareOwnerWriters(keys)
	if err != nil {
		return nil, nil, err
	}
	f.writers = gate
	lane.bareOwner = f
	return lane, lane.workDrainLocked(), nil
}

func (a *OutputGenerationAuthority) releaseBareOwnerWriters(writers *bareOwnerWriterFence) {
	if writers == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, key := range writers.keys {
		if a.bareOwners[key] == writers {
			delete(a.bareOwners, key)
		}
	}
}
