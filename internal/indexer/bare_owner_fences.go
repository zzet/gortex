package indexer

import (
	"context"
	"sort"
	"sync"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

type bareOwnerFences struct {
	mu      sync.RWMutex
	byGraph map[string]store_sqlite.BareOwnerTransition
}

func (l *CheckoutLifecycle) setBareOwnerTransition(record store_sqlite.BareOwnerTransition) {
	f := &l.bareOwnerFences
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setLocked(record)
}

func (l *CheckoutLifecycle) stageBareOwnerTransition(ctx context.Context, observation store_sqlite.BareOwnerObservation) (store_sqlite.BareOwnerTransition, error) {
	f := &l.bareOwnerFences
	f.mu.Lock()
	defer f.mu.Unlock()
	record, err := l.catalog.StageBareOwnerTransition(ctx, observation)
	if err == nil {
		f.setLocked(record)
	}
	return record, err
}

func (f *bareOwnerFences) setLocked(record store_sqlite.BareOwnerTransition) {
	if record.Phase == store_sqlite.BareOwnerComplete {
		delete(f.byGraph, record.Graph.GraphID)
		return
	}
	if f.byGraph == nil {
		f.byGraph = make(map[string]store_sqlite.BareOwnerTransition)
	}
	f.byGraph[record.Graph.GraphID] = record
}

func (f *bareOwnerFences) snapshotLocked() []store_sqlite.BareOwnerTransition {
	if len(f.byGraph) == 0 {
		return nil
	}
	records := make([]store_sqlite.BareOwnerTransition, 0, len(f.byGraph))
	for _, record := range f.byGraph {
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Graph.GraphID < records[j].Graph.GraphID })
	return records
}

func (l *CheckoutLifecycle) PendingBareOwnerTransitions() []store_sqlite.BareOwnerTransition {
	l.bareOwnerFences.mu.RLock()
	defer l.bareOwnerFences.mu.RUnlock()
	return l.bareOwnerFences.snapshotLocked()
}

// Capture the fence and repository lifetime together so a cutover cannot fall between them.
func (l *CheckoutLifecycle) AcquireBareOwnerReadScope(leases *graphview.LeaseManager) (*graphview.RepositoryReadLease, []store_sqlite.BareOwnerTransition) {
	l.bareOwnerFences.mu.RLock()
	defer l.bareOwnerFences.mu.RUnlock()
	return leases.AcquireServingRepositoryRead(), l.bareOwnerFences.snapshotLocked()
}
