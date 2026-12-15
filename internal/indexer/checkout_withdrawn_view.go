package indexer

import "github.com/zzet/gortex/internal/graph/store_sqlite"

// WithdrawnWorkingTree is the working-tree generation a checkout mutation took
// off the route, with the route the withdrawal left behind.
//
// While the edit's build runs, the route is pending: it names the commit
// generation and no working tree. The withdrawn generation is still the last
// working tree the route published, and it is retained rather than retired
// (holdWithdrawnDirty), so a reader can compose it over the commit generation
// instead of falling back to the primary checkout.
//
// The record is only good for the route it names. Any later flip moves the
// route epoch, and readers compare the whole route, so a stale record matches
// nothing and needs no clearing.
type WithdrawnWorkingTree struct {
	CheckoutID  string
	Incarnation string
	// Route is the route after the withdrawal: pending, with the commit
	// generation and an empty working-tree slot.
	Route store_sqlite.CheckoutRoute
	// DirtyGenerationID is the working-tree generation that was withdrawn.
	DirtyGenerationID int64
}

// recordWithdrawnWorkingTree keeps the withdrawal Prepare just made. It does
// not take cycleMu: the mutation lease that calls it already holds it.
func (c *CheckoutCoordinator) recordWithdrawnWorkingTree(record WithdrawnWorkingTree) {
	if c == nil || record.DirtyGenerationID <= 0 || record.Route.CommitGenerationID <= 0 {
		return
	}
	c.withdrawn.Store(&record)
}

// withdrawnWorkingTree returns the last recorded withdrawal, if any.
func (c *CheckoutCoordinator) withdrawnWorkingTree() (WithdrawnWorkingTree, bool) {
	if c == nil {
		return WithdrawnWorkingTree{}, false
	}
	record := c.withdrawn.Load()
	if record == nil {
		return WithdrawnWorkingTree{}, false
	}
	return *record, true
}

// WithdrawnWorkingTree reports the working tree the last mutation of a live
// checkout withdrew. found is false when the checkout has no live coordinator
// or nothing was withdrawn. The caller must compare Route with the route it
// read; a record for an older route describes nothing current.
func (l *CheckoutLifecycle) WithdrawnWorkingTree(checkoutID string) (WithdrawnWorkingTree, bool) {
	if l == nil || checkoutID == "" {
		return WithdrawnWorkingTree{}, false
	}
	l.coordMu.Lock()
	coordinator := l.coordinators[checkoutID]
	l.coordMu.Unlock()
	record, found := coordinator.withdrawnWorkingTree()
	if !found || record.CheckoutID != checkoutID {
		return WithdrawnWorkingTree{}, false
	}
	return record, true
}
