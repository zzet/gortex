package store_sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

const seededRefreshCount = 50_000

// seededRefreshBatch rebinds seededRefreshCount background edges of the
// seeded template (buildSeededTemplate) by identity refresh, changing one key
// column. The edges are spread over the keyspace by a multiplier coprime with
// the background size, so every entry names a distinct stored edge, and each
// destination is fresh: every entry is isolated.
func seededRefreshBatch(column string) []graph.EdgeReindex {
	batch := make([]graph.EdgeReindex, 0, seededRefreshCount)
	for j := 0; j < seededRefreshCount; j++ {
		i := (j * 435_761) % seededBackgroundEdges
		old := graph.Edge{
			From: seededBackgroundID(i) + ".Caller", To: seededBackgroundID(i + 1),
			Kind:     graph.EdgeCalls,
			FilePath: fmt.Sprintf(`repo/area%02d/pkg%03d\file%03d.cs`, i%97, i%911, i%499),
			Line:     i%3000 + 1,
		}
		moved := old
		moved.Confidence, moved.Origin = 0.95, "refreshed"
		switch column {
		case "to_id":
			moved.To = seededBackgroundID(i) + ".Moved"
		case "from_id":
			moved.From = seededBackgroundID(i) + ".Mover"
		case "line":
			moved.Line = old.Line + 100_000
		default:
			panic("unknown column " + column)
		}
		batch = append(batch, graph.EdgeReindex{
			Edge: &moved, OldFrom: old.From, OldTo: old.To, OldKind: old.Kind,
			RefreshIdentity: true, OldFilePath: old.FilePath, OldLine: old.Line,
		})
	}
	return batch
}

// BenchmarkReindexEdgesRefreshIdentitySeeded1M prices identity refreshes on
// the 1M-edge seeded template, per changed key column, through the in-place
// rebind UPDATE ("update") and through the simulator's DELETE + INSERT
// ("generic", forced by the test-only switch). wal_bytes/op is the WAL
// written by the reindex itself; the UPDATE names only the changed key
// column, so it should rewrite fewer index entries and table pages.
func BenchmarkReindexEdgesRefreshIdentitySeeded1M(b *testing.B) {
	dir := b.TempDir()
	template := filepath.Join(dir, "template.sqlite")
	buildSeededTemplate(b, template)

	for _, column := range []string{"to_id", "from_id", "line"} {
		batch := seededRefreshBatch(column)
		for _, arm := range []string{"update", "generic"} {
			b.Run(column+"/"+arm, func(b *testing.B) {
				if arm == "generic" {
					reindexRefreshUpdateOff.Store(true)
					defer reindexRefreshUpdateOff.Store(false)
				}
				var walBytes int64
				available := true
				b.ReportAllocs()
				b.ReportMetric(seededRefreshCount, "edges/op")
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					dbPath := filepath.Join(dir, fmt.Sprintf("refresh-%s-%s-%d.sqlite", column, arm, i))
					copySeededTemplate(b, template, dbPath)
					store, err := Open(dbPath)
					if err != nil {
						b.Fatal(err)
					}
					before := WriteMark()
					b.StartTimer()

					stats, err := store.reindexEdgesSetOriented(batch)

					b.StopTimer()
					mark := WriteMark()
					available = available && mark.Available
					walBytes += mark.Since(before).WALBytes()
					if err != nil {
						_ = store.Close()
						b.Fatal(err)
					}
					wantUpdated := seededRefreshCount
					if arm == "generic" {
						wantUpdated = 0
					}
					if stats.refreshUpdatedRows != wantUpdated ||
						stats.deletedRows != seededRefreshCount-wantUpdated ||
						stats.insertedRows != seededRefreshCount-wantUpdated {
						_ = store.Close()
						b.Fatalf("unexpected %s stats: %+v", arm, stats)
					}
					if err := store.Close(); err != nil {
						b.Fatal(err)
					}
					_ = os.Remove(dbPath)
				}
				if !available {
					b.Logf("VFS write counters unavailable; wal_bytes/op is a lower bound")
				}
				b.ReportMetric(float64(walBytes)/float64(b.N), "wal_bytes/op")
			})
		}
	}
}
