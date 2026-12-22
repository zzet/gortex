package sqliteconn

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite "modernc.org/sqlite"
)

// TestPageCacheBytesFollowsConnections: the pinned driver builds SQLite with
// its allocator statistics off, so the page-cache counter is the one memory
// figure SQLite still keeps. Writing 8 MiB through a connection whose cache
// can hold it must raise the process-wide figure by most of that, and closing
// the connection must give it back.
func TestPageCacheBytesFollowsConnections(t *testing.T) {
	const written = 8 << 20
	before, _ := PageCacheBytes()

	db, err := Open(filepath.Join(t.TempDir(), "cache.db"))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	_, err = db.ExecContext(ctx, `PRAGMA cache_size=-16384; CREATE TABLE t(v BLOB)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2048)
		INSERT INTO t SELECT randomblob(4096) FROM n`)
	require.NoError(t, err)

	cached, peak := PageCacheBytes()
	require.GreaterOrEqual(t, cached-before, int64(written/2), "page cache before %d, after writing %d bytes %d", before, written, cached)
	require.GreaterOrEqual(t, peak, cached)

	require.NoError(t, db.Close())
	closed, _ := PageCacheBytes()
	require.LessOrEqual(t, closed, cached-written/2, "closing the only connection kept its page cache: %d -> %d", cached, closed)
}

// TestConnectionsKeepTheirOwnPages: a connection that reads a lot must neither
// take another connection's cached pages nor hold more than its own cache_size,
// and shrinking one cache must leave the others alone. With the driver's shared
// group the second reader below lost all of its pages and could not cache any.
func TestConnectionsKeepTheirOwnPages(t *testing.T) {
	require.NoError(t, separatePageCaches())
	path := filepath.Join(t.TempDir(), "cache.db")
	open := func() *sql.DB {
		db, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		_, err = db.ExecContext(t.Context(), `PRAGMA mmap_size=0; PRAGMA cache_size=100`)
		require.NoError(t, err)
		return db
	}
	busy, idle := open(), open()
	_, err := busy.ExecContext(t.Context(), `CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1000) INSERT INTO t SELECT i, randomblob(3900) FROM n`)
	require.NoError(t, err)

	read := func(db *sql.DB, rows int) {
		var n int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(substr(v, 3000, 1)) FROM t WHERE id <= ?`, rows).Scan(&n))
		require.Equal(t, rows, n)
	}
	status := func(db *sql.DB, op sqlite.DBStatusOp) (n int) {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.Raw(func(c any) (err error) {
			n, _, err = c.(sqlite.DBStatus).Status(op, true)
			return err
		}))
		return n
	}
	const page = 4096
	read(idle, 50)
	held := status(idle, sqlite.DBStatusCacheUsed)
	require.Greater(t, held, 50*page)
	read(busy, 1000)
	read(busy, 1000)
	require.Equal(t, held, status(idle, sqlite.DBStatusCacheUsed), "another connection took cached pages")
	require.Less(t, status(busy, sqlite.DBStatusCacheUsed), 110*(page+512), "a connection outgrew its own cache_size")

	status(idle, sqlite.DBStatusCacheMiss)
	read(idle, 50)
	require.Zero(t, status(idle, sqlite.DBStatusCacheMiss), "cached pages were read from the file again")

	_, err = busy.ExecContext(t.Context(), `PRAGMA shrink_memory`)
	require.NoError(t, err)
	require.Equal(t, held, status(idle, sqlite.DBStatusCacheUsed), "shrinking one cache emptied another")
}
