package indexer

import "github.com/zzet/gortex/internal/viewmetrics"

// counterDelta reports how much one series moved between two snapshots. Every
// assertion here is a delta rather than an absolute so it cannot be perturbed
// by whatever else in the package touched the process registry first.
func counterDelta(before, after viewmetrics.Snapshot, key string) int64 {
	return after.Counters[key] - before.Counters[key]
}

func cycleKey(outcome string) string {
	return viewmetrics.CoordinatorCycleTotal + "{outcome=" + outcome + "}"
}
