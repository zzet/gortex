package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func diskBulkRepo(t *testing.T, count int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range count {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("file%04d.py", i)), fmt.Sprintf("def fetch%d(url):\n    return url\n", i))
	}
	return dir
}

func TestFirstIndexDiskTargetEngagesBulk(t *testing.T) {
	for _, route := range []string{"direct", "multi", "bytes", "budget"} {
		t.Run(route, func(t *testing.T) {
			store, db := newFirstIndexStore(t)
			if route == "bytes" {
				t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1")
			} else {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			}
			before := firstIndexSchemaIndexes(t, db)
			writerSync := firstIndexWriterSynchronous(t, store)
			var writes atomic.Int32
			t.Cleanup(store.SetBatchWriteHookForTest(func(int, int) error {
				writes.Add(1)
				assert.True(t, firstIndexBulkActive(t, store))
				assert.NotEqual(t, before, firstIndexSchemaIndexes(t, db))
				return nil
			}))
			t.Cleanup(store.SetBulkSealHookForTest(func(string) error {
				_, found, err := store.GetRepoIndexState("repo")
				assert.NoError(t, err)
				assert.False(t, found)
				var n int
				assert.NoError(t, db.QueryRow("SELECT count(*) FROM symbol_fts_rowid").Scan(&n))
				assert.Zero(t, n, "FTS must follow sealing")
				return nil
			}))
			var result *IndexResult
			var err error
			if route == "multi" {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, "main.go"), "package app\nfunc Fetch() {}\n")
				mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				result, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: dir})
			} else {
				idx := newFirstIndexBulkIndexer(t, store, "repo")
				if route == "budget" {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
					idx.shadowAdmission = newShadowAdmissionBudget(1, 1)
				}
				result, err = idx.IndexCtx(t.Context(), diskBulkRepo(t, 3))
			}
			require.NoError(t, err)
			require.Positive(t, writes.Load())
			assertFirstIndexReceipts(t, store, result)
			assertFirstIndexRestored(t, store, db, before)
			assert.Equal(t, writerSync, firstIndexWriterSynchronous(t, store))
			var fts int
			require.NoError(t, db.QueryRow("SELECT count(*) FROM symbol_fts_rowid").Scan(&fts))
			require.Positive(t, fts)
		})
	}
}

func TestFirstIndexDiskTargetWarmRefusal(t *testing.T) {
	for _, residue := range []string{"nodes", "edges", "mtimes", "state"} {
		t.Run(residue, func(t *testing.T) {
			store, _ := newFirstIndexStore(t)
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			switch residue {
			case "nodes":
				store.AddBatch([]*graph.Node{{ID: "other::n", Name: "n", Kind: graph.KindFunction, RepoPrefix: "other"}}, nil)
			case "edges":
				store.AddBatch(nil, []*graph.Edge{{From: "other::a", To: "unresolved::b", Kind: graph.EdgeCalls}})
				require.Zero(t, store.NodeCount(), "edge-only residue must contain no materialized nodes")
				require.Positive(t, store.EdgeCount())
			case "mtimes":
				require.NoError(t, store.BulkSetFileMtimes("other", map[string]int64{"old.py": 1}))
			case "state":
				require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "other"}))
			}
			var writes atomic.Int32
			t.Cleanup(store.SetBatchWriteHookForTest(func(int, int) error {
				writes.Add(1)
				assert.False(t, firstIndexBulkActive(t, store))
				return nil
			}))
			_, err := newFirstIndexBulkIndexer(t, store, "repo").IndexCtx(t.Context(), firstIndexFixtureRepo(t))
			require.NoError(t, err)
			require.Positive(t, writes.Load())
		})
	}
}

func TestFirstIndexDiskTargetFailures(t *testing.T) {
	for _, mode := range []string{"worker panic", "worker full", "tail panic", "seal panic", "double panic", "seal error", "FTS error", "cancel parse", "cancel seal"} {
		t.Run(mode, func(t *testing.T) {
			store, db := newFirstIndexStore(t)
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			indexes := firstIndexSchemaIndexes(t, db)
			writerSync := firstIndexWriterSynchronous(t, store)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var batches, seals atomic.Int32
			full := sqliteFullError(t)
			t.Cleanup(store.SetBatchWriteHookForTest(func(int, int) error {
				batches.Add(1)
				switch mode {
				case "worker panic", "tail panic", "double panic":
					panic("batch panic")
				case "worker full":
					return full
				}
				return nil
			}))
			t.Cleanup(store.SetBulkSealHookForTest(func(index string) error {
				n := seals.Add(1)
				if (mode == "seal panic" || mode == "double panic") && n == 1 {
					panic("seal panic")
				}
				if mode == "seal error" && index == "nodes_by_kind" {
					return errors.New("seal failure")
				}
				if mode == "cancel seal" {
					cancel()
				}
				return nil
			}))
			if mode == "FTS error" {
				firstIndexDrainFTSTrigger(t, store)
			}
			if mode == "cancel parse" {
				ctx = progress.WithReporter(ctx, firstIndexCancelReporter{cancel: cancel})
			}
			count := 1
			if mode == "worker panic" || mode == "worker full" || mode == "double panic" {
				count = parseGraphBatchFiles * 3
			}
			dir := diskBulkRepo(t, count)
			idx := newFirstIndexBulkIndexer(t, store, "repo")
			idx.config.Workers = 4
			budget := newParseAdmissionBudget(1024 * 1024)
			idx.parseAdmission.Store(budget)
			idx.indexMemoryAdmission = newIndexMemoryAdmissionBudget(defaultIndexMemoryAdmissionBytes)
			switch mode {
			case "worker panic", "tail panic", "double panic":
				require.PanicsWithValue(t, "batch panic", func() { _, _ = idx.IndexCtx(ctx, dir) })
			case "seal panic":
				require.PanicsWithValue(t, "seal panic", func() { _, _ = idx.IndexCtx(ctx, dir) })
			default:
				_, err := idx.IndexCtx(ctx, dir)
				require.Error(t, err)
				if mode == "worker full" {
					var storageErr *store_sqlite.StorageError
					require.ErrorAs(t, err, &storageErr)
				}
			}
			if mode == "worker panic" || mode == "worker full" || mode == "double panic" {
				assert.EqualValues(t, 1, batches.Load(), "failed pending batch must never retry")
			}
			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			assert.False(t, found, "failed finalization cannot certify success")
			assert.False(t, firstIndexBulkActive(t, store))
			budget.mu.Lock()
			assert.Zero(t, budget.used, "worker raw-byte leases must be released before return")
			assert.Empty(t, budget.waiters)
			budget.mu.Unlock()
			assert.Zero(t, idx.indexMemoryAdmission.snapshot().used)
			assert.Equal(t, writerSync, firstIndexWriterSynchronous(t, store))
			if mode != "seal error" {
				assertFirstIndexRestored(t, store, db, indexes)
			}
			if mode == "seal panic" || mode == "double panic" {
				assert.Greater(t, seals.Load(), int32(1))
			}
		})
	}
}

func TestFirstIndexDiskTargetOuterCoordinated(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	require.True(t, store.BeginCoordinatedBulkLoad())
	t.Cleanup(func() { require.NoError(t, store.EndCoordinatedBulkLoad()) })
	_, err := newFirstIndexBulkIndexer(t, store, "repo").IndexCtx(t.Context(), firstIndexFixtureRepo(t))
	require.NoError(t, err)
	assert.Equal(t, "coordinated_noop", store.BulkLoadWindow())
}
