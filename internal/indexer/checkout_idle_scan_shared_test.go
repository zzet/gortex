package indexer

import (
	"database/sql"
	"testing"
	"time"
)

// idleRestartedLifecycle is a lifecycle over f that started at started and
// reads the wall clock, with no coordinator: a daemon restarted at started.
func idleRestartedLifecycle(f *coordinatorFixture, started time.Time) *CheckoutLifecycle {
	l := newGenerationRetirementLifecycle(f.store, started)
	l.leases = f.leases
	l.now = time.Now
	return l
}

// backdateCheckoutGenerations moves the creation time of every generation of
// the fixture's checkout, as if it had been built at.
func backdateCheckoutGenerations(t *testing.T, f *coordinatorFixture, at time.Time) {
	t.Helper()
	db, err := sql.Open("sqlite", f.storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE view_generations SET created_at = ? WHERE checkout_id = ?`, at.Unix(), f.checkoutID); err != nil {
		t.Fatalf("backdate generations: %v", err)
	}
}
