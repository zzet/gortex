package mcp

import "github.com/zzet/gortex/internal/viewmetrics"

func servedDelta(before, after viewmetrics.Snapshot, kind string) int64 {
	key := viewmetrics.RequestServedTotal + "{kind=" + kind + "}"
	return after.Counters[key] - before.Counters[key]
}

func fallbackDelta(before, after viewmetrics.Snapshot, reason string) int64 {
	key := viewmetrics.RequestFallbackTotal + "{reason=" + reason + "}"
	return after.Counters[key] - before.Counters[key]
}
