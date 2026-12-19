package indexer

import "github.com/zzet/gortex/internal/viewmetrics"

func contractCounter(key string) int64 {
	return viewmetrics.Default().Snapshot().Counters[key]
}
