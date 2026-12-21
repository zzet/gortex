package indexer

import (
	"fmt"
	"testing"
	"time"
)

// idleRetirementLifecycle is the daemon's gated shape over a backlog of
// failed generations, with no foreground work at all.
func idleRetirementLifecycle(t *testing.T, generations, nodes int) (*CheckoutLifecycle, *ViewBuildGate, []int64) {
	t.Helper()
	fixture := newSparseBuildFlightFixture(t)
	template := payloadRequestForBuild(fixture.request)
	l := newGenerationRetirementLifecycle(fixture.store, time.Now())
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	var ids []int64
	for i := 0; i < generations; i++ {
		id := seedRetirementPayload(t, fixture.store, template, fmt.Sprintf("idle-%d", i), nodes, 0)
		ids = append(ids, id)
		l.owed[id] = struct{}{}
	}
	return l, gate, ids
}
