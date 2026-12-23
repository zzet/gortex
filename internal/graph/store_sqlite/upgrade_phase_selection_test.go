package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the native scenario's eventual selector tied to the existing real
// migration matrix. Labels are roles; three roles may name fewer actual steps.
func TestUpgradePhaseSelectionUsesActualPendingSteps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored int
		steps  []int
	}{
		{"eight_pending", 45, []int{46, 50, 53}},
		{"six_pending", 47, []int{48, 51, 53}},
		{"five_pending", 48, []int{49, 51, 53}},
		{"four_pending", 49, []int{50, 52, 53}},
		{"three_pending", 50, []int{51, 52, 53}},
		{"two_pending", 51, []int{52, 53}},
		{"one_pending", 52, []int{53}},
		{"current", currentSchemaVersion, nil},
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
