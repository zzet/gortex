package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the native scenario's eventual selector tied to the existing real
// migration matrix. Labels are roles; three roles may name fewer actual steps. The
// graph conversion to edgeTextsOnceSchemaVersion also does the work of the one
// before it.
func TestUpgradePhaseSelectionUsesActualPendingSteps(t *testing.T) {
	const v = currentSchemaVersion
	for _, tc := range []struct {
		name   string
		stored int
		steps  []int
	}{
		{"eight_pending", 45, []int{46, 50, edgeTextsOnceSchemaVersion}},
		{"six_pending", 47, []int{48, 51, edgeTextsOnceSchemaVersion}},
		{"five_pending", 48, []int{49, 51, edgeTextsOnceSchemaVersion}},
		{"four_pending", 49, []int{50, 52, edgeTextsOnceSchemaVersion}},
		{"three_pending", 50, []int{51, 52, edgeTextsOnceSchemaVersion}},
		{"two_pending", 51, []int{52, edgeTextsOnceSchemaVersion}},
		{"one_pending", 52, []int{edgeTextsOnceSchemaVersion}},
		{"conversion_pending", generationRowsTogetherSchemaVersion, []int{edgeTextsOnceSchemaVersion}},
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
