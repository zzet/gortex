package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the native scenario's eventual selector tied to the existing real
// migration matrix. Labels are roles; three roles may name fewer actual steps.
func TestUpgradePhaseSelectionUsesActualPendingSteps(t *testing.T) {
	const v = currentSchemaVersion
	for _, tc := range []struct {
		name   string
		stored int
		steps  []int
	}{
		{"five_pending", v - 5, []int{v - 4, v - 2, v}},
		{"three_pending", v - 3, []int{v - 2, v - 1, v}},
		{"two_pending", v - 2, []int{v - 1, v}},
		{"one_pending", v - 1, []int{v}},
		{"current", v, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			points := upgradeKillPoints(tc.stored)
			var steps []int
			seen := make(map[upgradePoint]bool)
			for _, point := range points {
				if point.point == upgradeInStep {
					steps = append(steps, point.version)
					continue
				}
				require.False(t, seen[point.point], "non-step boundary duplicated")
				seen[point.point] = true
			}
			require.Equal(t, tc.steps, steps)
			if len(tc.steps) == 0 {
				require.Empty(t, points, "a current store cannot witness an upgrade boundary")
				return
			}
			require.Len(t, points, len(tc.steps)+3)
			require.True(t, seen[upgradeBackupCopied])
			require.True(t, seen[upgradeIndexRecreation])
			require.True(t, seen[upgradeBeforeStamp])
		})
	}
}
