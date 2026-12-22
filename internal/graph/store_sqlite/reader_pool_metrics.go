package store_sqlite

import (
	"database/sql"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// AppendReaderPoolMetrics samples the physical reader pools into a caller-owned
// snapshot. Wait count and total come from database/sql's capacity queue;
// there is no per-checkout duration distribution in DBStats.
func (s *Store) AppendReaderPoolMetrics(snapshot *viewmetrics.Snapshot) {
	if s.coreless() || s.db == nil || snapshot == nil {
		return
	}
	if snapshot.Gauges == nil {
		snapshot.Gauges = make(map[string]int64, 3)
	}
	if snapshot.Durations == nil {
		snapshot.Durations = make(map[string]viewmetrics.DurationStat, 3)
	}
	sample := func(label string, db *sql.DB) {
		stats := db.Stats()
		labels := "{pool=" + label + "}"
		snapshot.Gauges["store_reader_inuse"+labels] = int64(stats.InUse)
		snapshot.Durations["store_reader_wait_seconds"+labels] = viewmetrics.DurationStat{
			Count: stats.WaitCount,
			Total: stats.WaitDuration,
		}
	}
	sample("interactive", s.db)
	// In-memory stores share the interactive handle with all other pools.
	if s.backgroundDB != nil && s.backgroundDB != s.db && s.backgroundDB != s.writerDB {
		sample("background", s.backgroundDB)
	}
	if s.catalogDB != nil && s.catalogDB != s.db && s.catalogDB != s.backgroundDB && s.catalogDB != s.writerDB {
		sample("catalog", s.catalogDB)
	}
}
