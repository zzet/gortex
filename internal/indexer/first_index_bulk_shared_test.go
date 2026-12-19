package indexer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// markInterruptedFirstIndex leaves store as a direct first index cut before
// its publish does: no freshness row, and the first_index re-track record the
// index wrote before its first destructive write.
func markInterruptedFirstIndex(t *testing.T, store *store_sqlite.Store, prefix string) {
	t.Helper()
	db, err := sql.Open("sqlite", store.Path()+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM repo_index_state WHERE repo_prefix = ?`, prefix)
	require.NoError(t, db.Close())
	require.NoError(t, err)
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: prefix, Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseFirstIndex}))
}

// newFirstIndexStore opens a fresh on-disk store for the shadow route with a
// read-only pool beside it for schema probes.
func newFirstIndexStore(t *testing.T) (*store_sqlite.Store, *sql.DB) {
	t.Helper()
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	path := filepath.Join(t.TempDir(), "store.sqlite")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=synchronous(NORMAL)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return store, db
}

// firstIndexWriterSynchronous reads PRAGMA synchronous off the store's writer
// connection. It takes the write gate under a deadline, so it also fails,
// rather than hangs, when a failure path leaked the gate.
func firstIndexWriterSynchronous(t *testing.T, store *store_sqlite.Store) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sync, err := store.WriterPragmaForTest(ctx, "synchronous")
	require.NoError(t, err, "the store's write gate is still held")
	return sync
}

func firstIndexFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "app.py"), "def fetch(url):\n    return url\n")
	return dir
}

func newFirstIndexBulkIndexer(t *testing.T, store graph.Store, prefix string) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	cfg := config.Default().Index
	cfg.Workers = 1
	idx := New(store, reg, cfg, zap.NewNop())
	idx.SetRepoPrefix(prefix)
	t.Cleanup(idx.Close)
	return idx
}

func firstIndexBulkActive(t *testing.T, store *store_sqlite.Store) bool {
	t.Helper()
	health, err := store.PlannerStatsHealth(context.Background())
	require.NoError(t, err)
	return health.Reason == "bulk_window_active"
}

func firstIndexSchemaIndexes(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type='index' ORDER BY name")
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

// sqliteFullError provokes a genuine SQLITE_FULL from the driver on a
// throwaway in-memory database capped at a few pages, so a test can hand a
// store the exact error a full volume produces without filling a disk.
func sqliteFullError(t *testing.T) error {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA max_page_count = 2`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE filler(v BLOB)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO filler VALUES (randomblob(65536))`)
	require.Error(t, err)
	return err
}

type firstIndexCancelReporter struct{ cancel context.CancelFunc }

func (r firstIndexCancelReporter) Report(stage string, _, _ int) {
	if stage == "parsing" {
		r.cancel()
	}
}

func assertFirstIndexRestored(t *testing.T, store *store_sqlite.Store, db *sql.DB, indexes []string) {
	t.Helper()
	require.False(t, firstIndexBulkActive(t, store), "standalone window must be closed before restoration probes")
	assert.Equal(t, indexes, firstIndexSchemaIndexes(t, db))
	// PRAGMA synchronous is connection-local, so this read-only pool cannot
	// check writer restoration; firstIndexWriterSynchronous reads the writer.
}

func assertFirstIndexReceipts(t *testing.T, store *store_sqlite.Store, result *IndexResult) {
	t.Helper()
	state, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, result.NodeCount, state.NodeCount)
	assert.Equal(t, result.EdgeCount, state.EdgeCount)
	assert.NotEmpty(t, store.LoadFileMtimes("repo"))
}

// firstIndexDrainFTSTrigger makes every symbol FTS append on store fail, the
// way a storage error inside the drain's FTS writes would.
func firstIndexDrainFTSTrigger(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	writer, err := sql.Open("sqlite", "file:"+filepath.ToSlash(store.Path()))
	require.NoError(t, err)
	_, err = writer.Exec(`CREATE TRIGGER fail_first_index_fts BEFORE INSERT ON symbol_fts_rowid
BEGIN SELECT RAISE(ABORT, 'injected drain FTS error'); END`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
}
