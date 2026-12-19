package indexer

import (
	"slices"
	"sync"
	"testing"
)

// editDeltaCompareDependentsWithTheWalk holds, for the rest of t, every
// dependents plan a delta reads from the pass's rows to the closure walk's
// plan for the same change, and fails t on a difference or a failed walk. The
// walk runs only to be compared; the delta still plans and reports from the
// rows.
//
// The delta property corpus (TestEditDeltaDirtyEquivalenceProperty), the
// invalidation classes (TestEditDeltaInvalidationClasses) and the
// introduced-name edits above run under it, so the plan is held to the walk on
// every change they build, in the same pass as their own oracle.
func editDeltaCompareDependentsWithTheWalk(t *testing.T) *dependentsWalkComparison {
	t.Helper()
	c := &dependentsWalkComparison{}
	editDeltaDependentsCheck = func(rows, walked []string, err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.checked++
		if err != nil {
			t.Errorf("closure walk failed: %v", err)
			return
		}
		if !slices.Equal(rows, walked) {
			c.differ++
			t.Errorf("dependents from rows %v, closure walk %v", rows, walked)
		}
	}
	t.Cleanup(func() {
		editDeltaDependentsCheck = nil
		c.mu.Lock()
		defer c.mu.Unlock()
		t.Logf("%d dependents plans compared with the closure walk, %d differ", c.checked, c.differ)
	})
	return c
}

// dependentsWalkComparison counts the plans editDeltaCompareDependentsWithTheWalk
// compared.
type dependentsWalkComparison struct {
	mu              sync.Mutex
	checked, differ int
}

// requireCompared fails t when no delta planned its dependents from rows, so
// the comparison was vacuous. A test calls it once all its cases ran: a -run
// filter may pick a single case whose change deletes a file, which the walk
// plans itself.
func (c *dependentsWalkComparison) requireCompared(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked == 0 {
		t.Error("no delta planned its dependents from rows")
	}
}
