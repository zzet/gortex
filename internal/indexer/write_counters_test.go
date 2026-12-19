//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestPatchWriteLogKeepsCapturedEnd(t *testing.T) {
	_, store := newSQLiteIndexer(t)
	before := store.WriteMark()
	mode := incrementalPathMode{traceDerivedWAL: true}
	derived := mode.runDerivedPatchLap(store, func() {
		store.AddBatch([]*graph.Node{{ID: "patch", Name: "Patch", Kind: graph.KindFunction}}, nil)
	})
	captured := *derived
	d := store.WriteMark().Since(before)
	require.Equal(t, int64(1), d.Rows.Nodes)
	core, logs := observer.New(zap.InfoLevel)
	zap.New(core).Info("graph patch complete", zap.Inline(patchWriteLog{split: d, derived: derived}))
	// observer evaluates Inline lazily through ContextMap. Both repeated
	// formatting and unrelated writes must leave the captured interval intact.
	for _, id := range []string{"later-one", "later-two"} {
		store.AddBatch([]*graph.Node{{ID: id, Name: id, Kind: graph.KindFunction}}, nil)
		fields := logs.All()[0].ContextMap()
		require.Equal(t, d.Rows.Total(), fields["rows"])
		require.Equal(t, d.WALBytes(), fields["wal_bytes"])
		require.Equal(t, d.WriterMainWriteBytes+d.OtherMainWriteBytes, fields["main_bytes"])
		require.Equal(t, d.Transactions, fields["txns"])
		if captured.unavailable == "" {
			require.Equal(t, captured.owned, fields["derived_writer_wal_bytes"])
			require.Equal(t, captured.interval, fields["derived_interval_wal_bytes"])
		} else {
			require.Equal(t, captured.unavailable, fields["derived_writer_wal_unavailable"])
		}
	}
}

func TestReindexWriteFieldsThresholdAndFallback(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	logger.Info("small", writeCounterFields("phase_", store_sqlite.VFSIOSplit{Reindex: store_sqlite.ReindexWriteCounts{Updated: 99, FastPath: 1}})...)
	require.NotContains(t, logs.All()[0].ContextMap(), "phase_reindex_updated")
	logger.Info("large", writeCounterFields("phase_", store_sqlite.VFSIOSplit{Reindex: store_sqlite.ReindexWriteCounts{Updated: 100, Deleted: 2, Inserted: 2, FastPath: 1, ReceiptFallback: 1}})...)
	fields := logs.All()[1].ContextMap()
	require.Equal(t, int64(100), fields["phase_reindex_updated"])
	require.Equal(t, int64(2), fields["phase_reindex_deleted"])
	require.Equal(t, int64(2), fields["phase_reindex_inserted"])
	require.Equal(t, false, fields["phase_reindex_fast_path"])
	require.Equal(t, "receipt_reverse_conversion", fields["phase_reindex_fallback"])
	require.Len(t, logs.All(), 2, "detail remains inline; no extra info events")
}

func TestDeltaWriterWriteCounterSource(t *testing.T) {
	// The builder supplies its store handle's sampler separately from the
	// composed graph. DeltaWriter need not expose a store/VFS capability.
	want := store_sqlite.VFSIOMark{Available: true, Rows: store_sqlite.RowWriteCounts{Nodes: 123}, Transactions: 7}
	calls := 0
	idx := &Indexer{
		graph: graph.NewDeltaWriter(graph.New(), nil),
		writeCounters: func() store_sqlite.VFSIOMark {
			calls++
			return want
		},
	}
	require.Equal(t, want, idx.writeCounterMark())
	require.Equal(t, 1, calls, "sample the injected underlying store exactly once")
}

func TestPointPatchLogsDerivedWAL(t *testing.T) {
	store := newFTSStore(t)
	root, _, watcher := writerWriteFixture(t, store, map[string]string{"edit.go": "package p\nfunc Old() {}\n"})
	core, logs := observer.New(zap.InfoLevel)
	watcher.logger = zap.New(core)
	path := filepath.Join(root, "edit.go")
	for _, trace := range []string{"0", "1"} {
		t.Setenv("GORTEX_TRACE_PATCH_WAL", trace)
		bumpMtime(t, path, "package p\nfunc Edit"+trace+"() {}\n")
		ticket, err := watcher.EnqueueFileMutation(t.Context(), path)
		require.NoError(t, err)
		require.NoError(t, awaitMutationRetryResult(t, ticket).Err)
		entries := logs.FilterMessage("graph patch complete").All()
		require.Len(t, entries, 1)
		logs.TakeAll()
		fields := entries[len(entries)-1].ContextMap()
		if trace == "0" {
			require.NotContains(t, fields, "derived_writer_wal_bytes")
			require.NotContains(t, fields, "derived_interval_wal_bytes")
			require.NotContains(t, fields, "derived_writer_wal_unavailable")
		} else if store.WriteMark().Available {
			require.Contains(t, fields, "derived_writer_wal_bytes")
			require.GreaterOrEqual(t, fields["derived_interval_wal_bytes"].(int64), fields["derived_writer_wal_bytes"].(int64))
		} else {
			require.Equal(t, "vfs_write_hooks_unavailable", fields["derived_writer_wal_unavailable"])
		}
	}
}

func TestDerivedPatchWALExcludesConcurrentWriter(t *testing.T) {
	store := newFTSStore(t)
	if !store.WriteMark().Available {
		t.Skip("SQLite VFS write hooks unavailable")
	}
	for _, name := range []string{"native", "observed"} {
		t.Run(name, func(t *testing.T) {
			mode := incrementalPathMode{traceDerivedWAL: true}
			var attempt *store_sqlite.WriterAttribution
			if name == "observed" {
				mode.publication = &PublicationStamps{patchLaps: &canonicalPatchLaps{}}
				attempt = mode.publication.openWriterAttribution()
				attempt.BindStore(store)
			}
			add := func(id string) {
				store.AddBatch([]*graph.Node{{ID: name + id, Name: id, Kind: graph.KindFunction}}, nil)
			}
			var ownedBytes, otherBytes int64
			var result *derivedPatchWAL
			store_sqlite.AttributeWriterWrites(attempt, func() {
				add("before")
				result = mode.runDerivedPatchLap(store, func() {
					before := store.WriteMark()
					add("derived")
					ownedBytes = store.WriteMark().Since(before).WALBytes()
					before = store.WriteMark()
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						add("other")
						add("moreOther")
					}()
					<-finished
					otherBytes = store.WriteMark().Since(before).WALBytes()
				})
			})
			require.Positive(t, ownedBytes)
			require.Greater(t, otherBytes, ownedBytes)
			require.Equal(t, &derivedPatchWAL{owned: ownedBytes, interval: ownedBytes + otherBytes}, result)
			if attempt != nil {
				require.Greater(t, attempt.Snapshot().WALWriteBytes, ownedBytes)
			}
			t.Logf("derived writer %d bytes, other writer %d bytes, interval %d bytes", result.owned, otherBytes, result.interval)
		})
	}
}

func TestDerivedPatchWALReportsUnsupportedStore(t *testing.T) {
	calls := 0
	mode := incrementalPathMode{traceDerivedWAL: true}
	derived := mode.runDerivedPatchLap(graph.New(), func() { calls++ })
	require.Equal(t, 1, calls)
	core, entries := observer.New(zap.InfoLevel)
	zap.New(core).Info("patch", zap.Inline(patchWriteLog{derived: derived}))
	fields := entries.All()[0].ContextMap()
	require.Equal(t, "not_a_sqlite_store", fields["derived_writer_wal_unavailable"])
	require.NotContains(t, fields, "derived_writer_wal_bytes")
	require.NotContains(t, fields, "derived_interval_wal_bytes")
}
