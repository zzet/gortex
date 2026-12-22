package indexer

import "github.com/zzet/gortex/internal/viewmetrics"

// installDaemonBuildLaneBusy gives the store the daemon's build-lane predicate
// (cmd/gortex installBuildLaneBusy): the lane counts as busy while an edit's
// mutation cycle holds it. The store's editing marks key on it; a fixture
// without it never counts as editing.
func installDaemonBuildLaneBusy(f *coordinatorFixture, c *CheckoutCoordinator) {
	f.store.SetBuildLaneBusy(func() bool {
		st := c.gate.Stats()
		if !st.Active || st.Holder == nil {
			return false
		}
		switch st.Holder.Kind {
		case "checkout_mutation":
			return true
		case "checkout_cycle":
			return st.Holder.Priority == viewmetrics.BuildPriorityInteractive
		}
		return false
	})
	t := f.t
	if tt, ok := t.(interface{ Cleanup(func()) }); ok {
		tt.Cleanup(func() { f.store.SetBuildLaneBusy(nil) })
	}
}
