//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// The lock-free admission check reads the route, then samples the working
// copy. When another session's edit withdraws the route and writes its file in
// between, that write is the edit's own motion, not a stale tree: the check
// lets admission wait for the lock. A write by anything that leaves the route
// alone is still refused as disk motion.
func TestAdmissionPrecheckToleratesAnEditCommittingDuringItsSample(t *testing.T) {
	for _, tc := range []struct {
		name     string
		edit     bool
		wantDisk bool
	}{
		{name: "edit_commits_during_sample", edit: true},
		{name: "outside_write_during_sample", wantDisk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			before := f.route()
			c.beforeAdmissionPrecheckSample = func() {
				c.beforeAdmissionPrecheckSample = nil
				if tc.edit {
					queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc ConcurrentEdit() {}\n")
					return
				}
				builderWriteFile(t, f.worktree, "outside.go", "package fixture\nfunc OutsideWrite() {}\n")
			}
			err := c.refuseStaleAdmission(context.Background(), before.RouteEpoch)
			if tc.wantDisk {
				require.ErrorIs(t, err, ErrCheckoutMutationDiskMoved)
				require.Equal(t, before, f.route(), "the outside write moved the route")
				return
			}
			// Never disk motion. If the withdrawn layer already left the
			// catalog, the check may report the moved route instead.
			require.NotErrorIs(t, err, ErrCheckoutMutationDiskMoved)
			if err != nil {
				require.ErrorIs(t, err, ErrCheckoutMutationRouteMoved)
			}
			require.NotEqual(t, before.RouteEpoch, f.route().RouteEpoch, "the concurrent edit never withdrew the route")
		})
	}
}
