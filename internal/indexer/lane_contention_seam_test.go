//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func laneContentionFixture() (*MultiIndexer, *repositoryMutationCoordinator) {
	coordinator := newRepositoryMutationCoordinator(nil)
	return &MultiIndexer{
		repositoryMutations: map[string]*repositoryMutationCoordinator{"repo": coordinator},
	}, coordinator
}

// The seam is a benchmark's forcing knob. Unset, or set to anything it cannot
// parse, it must start nothing: no goroutine (synctest reports one left
// behind), no tenure on any lane.
func TestLaneContentionSeamInertWhenUnset(t *testing.T) {
	t.Setenv(LaneContentionEnv, "")
	require.NoError(t, os.Unsetenv(LaneContentionEnv))
	synctest.Test(t, func(t *testing.T) {
		mi, coordinator := laneContentionFixture()
		stop := StartLaneContentionSeam(mi, zap.NewNop())
		require.NotNil(t, stop)
		time.Sleep(time.Second)
		status := coordinator.laneStatus("repo", time.Now())
		require.Nil(t, status.Holder)
		require.Empty(t, status.ByKind)
		stop()
	})

	for _, value := range []string{"", "2", "x100", "0x100", "17x100", "2x0", "2x60001", "ax100", "2xb"} {
		_, err := parseLaneContention(value)
		require.Error(t, err, "value %q", value)
		t.Setenv(LaneContentionEnv, value)
		synctest.Test(t, func(t *testing.T) {
			mi, coordinator := laneContentionFixture()
			stop := StartLaneContentionSeam(mi, zap.NewNop())
			time.Sleep(time.Second)
			require.Empty(t, coordinator.laneStatus("repo", time.Now()).ByKind, "value %q", value)
			stop()
		})
	}
}

// Set, the seam keeps a background contender queued behind the one holding
// the lane, under its own holder kind, and stop joins every contender.
func TestLaneContentionSeamKeepsBackgroundQueued(t *testing.T) {
	spec, err := parseLaneContention("2x100")
	require.NoError(t, err)
	require.Equal(t, laneContentionSpec{contenders: 2, hold: 100 * time.Millisecond}, spec)

	t.Setenv(LaneContentionEnv, "2x100")
	synctest.Test(t, func(t *testing.T) {
		mi, coordinator := laneContentionFixture()
		stop := StartLaneContentionSeam(mi, zap.NewNop())
		time.Sleep(time.Second + 50*time.Millisecond)
		synctest.Wait()
		status := coordinator.laneStatus("repo", time.Now())
		require.NotNil(t, status.Holder)
		require.Equal(t, string(OutputEntryLaneContentionSeam), status.Holder.Kind)
		require.Equal(t, 1, status.LaneWaiting, "the second contender waits while the first holds")
		require.Len(t, status.ByKind, 1)
		require.Equal(t, string(OutputEntryLaneContentionSeam), status.ByKind[0].Kind)
		require.GreaterOrEqual(t, status.ByKind[0].Tenures, uint64(8))

		stop()
		synctest.Wait()
		status = coordinator.laneStatus("repo", time.Now())
		require.Nil(t, status.Holder)
		require.Zero(t, status.LaneWaiting)
		require.Zero(t, status.BatchAdmissionWaiting)
	})
}
