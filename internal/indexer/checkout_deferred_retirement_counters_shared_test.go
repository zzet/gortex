package indexer

import "github.com/zzet/gortex/internal/viewmetrics"

func counterDeltaKey(before, after viewmetrics.Snapshot, key string) int64 {
	return after.Counters[key] - before.Counters[key]
}
