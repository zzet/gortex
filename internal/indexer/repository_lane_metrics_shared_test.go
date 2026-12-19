package indexer

import "github.com/zzet/gortex/internal/viewmetrics"

// The repository lane's wait and hold histograms are split by the class a
// tenant was admitted at: a point patch an edit waits on is interactive,
// every other tenant (external file events, coalesced reconciles, deferred
// passes, topology, enrichment, janitors) is background. The keys are spelled
// out because they are what the status payload carries.
const (
	laneWaitInteractive = "views_repository_lane_wait_seconds{class=interactive}"
	laneWaitBackground  = "views_repository_lane_wait_seconds{class=background}"
	laneHoldInteractive = "views_repository_lane_hold_seconds{class=interactive}"
	laneHoldBackground  = "views_repository_lane_hold_seconds{class=background}"
)

func laneDurationDelta(before, after viewmetrics.Snapshot, key string) int64 {
	return after.Durations[key].Count - before.Durations[key].Count
}
