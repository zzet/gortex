package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// modernc applies every _pragma entry when each physical connection opens.
// busy_timeout must be first so it is installed before the writer's one-time
// rollback-journal to WAL transition can need a lock. WAL itself is established
// only by the writer; readers inherit the persistent journal mode and never try
// to change it while other connections are active.
var sqliteBusyPragma = fmt.Sprintf("_pragma=busy_timeout(%d)", sqliteBusyTimeoutMillis)

const sqlitePerConnectionPragmasBase = "_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=cache_size(-32768)&_pragma=temp_store(MEMORY)"

// sqliteReaderCachePragma gives each reader 64 MiB; the later pragma wins.
// Page caches are separate (sqliteconn.separatePageCaches), so a lone reader
// cannot borrow the room of idle connections. At 32 MiB that made it up to 1.4x
// slower on a 3.9 GB store.
const sqliteReaderCachePragma = "&_pragma=cache_size(-65536)"

// defaultSQLiteMmapBytes is the historical 256 MiB mmap window. On a 2.2GB
// store the resolver's guard measured 41% of its CPU in pread syscalls —
// every page touch beyond this window pays a syscall even when the OS cache
// is warm — so the window is operator-tunable for measurement and large-
// workspace deployments.
const defaultSQLiteMmapBytes = 268435456

// sqliteMmapBytes resolves the per-connection mmap window: GORTEX_SQLITE_MMAP_MB
// overrides the 256 MiB default (0 disables mmap entirely — a legitimate
// SQLite mode); unparseable or negative input fails open to the default.
// Read once per store open via the DSN builders, so every physical
// connection — writer, each reader, and the bulk connection drawn from the
// writer pool — carries the same window.
func sqliteMmapBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("GORTEX_SQLITE_MMAP_MB"))
	if raw == "" {
		return defaultSQLiteMmapBytes
	}
	mb, err := strconv.Atoi(raw)
	if err != nil || mb < 0 {
		return defaultSQLiteMmapBytes
	}
	// Saturate absurd requests at 4 TiB so the shift cannot wrap negative;
	// SQLite additionally clamps to its compile-time maximum.
	if mb > 1<<22 {
		mb = 1 << 22
	}
	return int64(mb) << 20
}

func sqlitePerConnectionPragmas() string {
	return fmt.Sprintf("%s&_pragma=mmap_size(%d)", sqlitePerConnectionPragmasBase, sqliteMmapBytes())
}

// defaultSQLiteWALAutoCheckpointPages is the application-owned WAL pressure
// line: 8k 4-KiB pages is about 32 MiB. SQLite's commit hook is deliberately
// disabled on every writer connection because it charges an unbounded WAL copy
// to whichever graph or catalog transaction happens to cross the line. The
// checkpoint loop polls the WAL file cheaply and runs the existing bounded
// PASSIVE attempt in the background once this line is exceeded; generation
// finalization additionally schedules its bounded TRUNCATE drain.
//
// Wider spacing is not free: WAL-resident pages bypass the main-file mmap and
// make the eventual drain larger. The historical three-phase seeded benchmark
// found 8k pages kept the write-side win (~12%) with flat read-back, while 100k
// pages regressed read-back by 46%. journal_size_limit still truncates the file
// after a successful checkpoint.
const defaultSQLiteWALAutoCheckpointPages = 8000

// sqliteWALAutoCheckpointPages resolves the application pressure line.
// GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES overrides the 8,000-page default;
// zero disables pressure-triggered attempts while leaving the ordinary
// periodic/final checkpoints intact. Unparseable or negative input fails open
// to the default. The historical name and environment variable are retained
// so existing measurements keep selecting the same boundary.
func sqliteWALAutoCheckpointPages() int {
	raw := strings.TrimSpace(os.Getenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES"))
	if raw == "" {
		return defaultSQLiteWALAutoCheckpointPages
	}
	pages, err := strconv.Atoi(raw)
	if err != nil || pages < 0 {
		return defaultSQLiteWALAutoCheckpointPages
	}
	return pages
}

func sqliteWriterDSN(path string) string {
	// IMMEDIATE reserves the single SQLite writer at BEGIN. It avoids the
	// un-retryable DEFERRED read-to-write promotion/BUSY_SNAPSHOT class.
	// wal_autocheckpoint stays off on every replacement physical connection;
	// the bounded checkpoint loop owns WAL copying outside commit latency.
	params := sqliteBusyPragma + "&_pragma=journal_mode(WAL)&" +
		sqlitePerConnectionPragmas() + "&_pragma=journal_size_limit(67108864)" +
		"&_pragma=wal_autocheckpoint(0)&_txlock=immediate"
	return sqliteDSN(path, params)
}

// stampNewStoreAutoVacuum gives a brand-new file-backed store
// auto_vacuum=INCREMENTAL, so PRAGMA incremental_vacuum can later return its
// freelist to the filesystem in bounded slices (store_incremental_vacuum.go).
//
// It runs once, before the writer pool opens, and only when the file does not
// exist yet or is empty: page 1 fixes the mode, and switching to WAL writes
// page 1, so the pragma has to come first on a connection of its own. It is
// deliberately not a writer DSN pragma: PRAGMA auto_vacuum=INCREMENTAL opens a
// write transaction on every connection that runs it and rewrites page 1 on a
// store already in that mode, so every writer connection would append a WAL
// frame. An existing auto_vacuum=NONE store is left alone and upgrades at its
// next VACUUM (Store.vacuum). URI and in-memory opens keep SQLite's default.
func stampNewStoreAutoVacuum(path string) error {
	if isMemoryPath(path) || strings.HasPrefix(path, "file:") {
		return nil
	}
	if info, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			return nil // let the ordinary open report it
		}
	} else if info.Size() > 0 {
		return nil
	}
	db, err := openSQLiteStoreDB(sqliteDSN(path, sqliteBusyPragma+"&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)"))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	// The connector applies both pragmas as the connection opens.
	return errors.Join(db.Ping(), db.Close())
}

type sqliteWALFileState struct {
	size         int64
	modTimeNanos int64
}

func readSQLiteWALFileState(path string) (sqliteWALFileState, bool, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return sqliteWALFileState{}, false, nil
	}
	if err != nil {
		return sqliteWALFileState{}, false, err
	}
	return sqliteWALFileState{size: info.Size(), modTimeNanos: info.ModTime().UnixNano()}, true, nil
}

// sqliteWALFallbackPath converts a supported explicit file: URI into the path
// os.Stat needs when SQLite cannot answer PRAGMA database_list inside the
// bounded startup budget. A successful probe remains authoritative. Invalid or
// remote-authority URIs are returned unchanged; Open would reject those before
// the checkpoint loop starts.
func sqliteWALFallbackPath(path string) string {
	if !strings.HasPrefix(path, "file:") {
		return path
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.Scheme != "file" || (parsed.Host != "" && parsed.Host != "localhost") {
		return path
	}
	candidate := parsed.Path // url.Parse already decodes an ordinary URI path.
	if candidate == "" && parsed.Opaque != "" {
		candidate, err = url.PathUnescape(parsed.Opaque)
		if err != nil {
			return path
		}
	}
	if candidate == "" {
		return path
	}
	candidate = filepath.FromSlash(candidate)
	if os.PathSeparator == '\\' && len(candidate) >= 3 &&
		(candidate[0] == '\\' || candidate[0] == '/') && candidate[2] == ':' {
		candidate = candidate[1:]
	}
	return candidate
}

// MainDatabasePath returns the file backing SQLite's main database. A memory
// database has an empty filename. The driver's filename also resolves URI
// opens, for which the raw argument returned by Path may be unusable.
func (s *Store) MainDatabasePath(ctx context.Context) (string, error) {
	if s.coreless() {
		return "", sql.ErrConnDone
	}
	ctx, cancel := context.WithTimeout(ctx, walPassiveCheckpointTimeout)
	defer cancel()
	return sqliteMainDatabasePath(ctx, s.db)
}

func sqliteMainDatabasePath(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return "", errors.Join(err, rows.Close())
		}
		if name == "main" {
			return file, errors.Join(rows.Err(), rows.Close())
		}
	}
	return "", errors.Join(sql.ErrNoRows, rows.Err(), rows.Close())
}

// sqliteWALPressureTarget resolves the real main-database filename (including
// URI opens) and converts a frame count into the exact WAL byte boundary for
// the database's actual page size. Both PRAGMA probes share one bounded startup
// budget so an exhausted read pool cannot keep Store.Close waiting forever.
// Failed probes retain a conservative 4-KiB page fallback; a stat failure later
// causes more checkpointing, never less.
func sqliteWALPressureTarget(db *sql.DB, fallbackPath string, pages int) (string, int64) {
	path := sqliteWALFallbackPath(fallbackPath)
	var ctx context.Context
	var cancel context.CancelFunc
	if db != nil {
		ctx, cancel = context.WithTimeout(context.Background(), walPassiveCheckpointTimeout)
		defer cancel()
		if mainFile, err := sqliteMainDatabasePath(ctx, db); err == nil && mainFile != "" {
			path = mainFile
		}
	}
	// SQLite's Windows VFS may preserve a drive path's 8.3 spelling in
	// database_list. Resolve the existing parent so WAL pressure/reclaim use
	// the same physical path as an ordinary long-name open of that database.
	if runtime.GOOS == "windows" {
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			path = filepath.Join(dir, filepath.Base(path))
		}
	}
	if pages <= 0 {
		return path + "-wal", 0
	}
	pageSize := int64(4096)
	if db != nil {
		var observed int64
		if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&observed); err == nil && observed > 0 {
			pageSize = observed
		}
	}
	const walHeaderBytes int64 = 32
	frameBytes := pageSize + 24
	maxInt64 := int64(^uint64(0) >> 1)
	if int64(pages) > (maxInt64-walHeaderBytes)/frameBytes {
		return path + "-wal", maxInt64
	}
	return path + "-wal", walHeaderBytes + int64(pages)*frameBytes
}

func sqliteReaderDSN(path string) string {
	// mode=ro is a SQLite URI parameter, so sqliteDSN must emit a real file:
	// URI rather than a plain filename followed by a query string. TEMP remains
	// writable, while the persistent main database is physically read-only.
	return sqliteDSN(path, "mode=ro&"+sqliteBusyPragma+"&"+sqlitePerConnectionPragmas()+sqliteReaderCachePragma)
}

func sqliteDSN(path, rawQuery string) string {
	// Preserve explicit URI and in-memory callers. Their existing query string
	// may carry cache=shared/mode=memory, so append rather than replace it.
	if path == ":memory:" || strings.HasPrefix(path, "file:") {
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		return path + separator + rawQuery
	}

	// Turn a filesystem path into an absolute escaped SQLite URI. This prevents
	// spaces, '#', and '?' in valid filenames from being interpreted as URI
	// syntax and makes SQLite honor mode=ro on the reader connection.
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		// A Windows drive-letter path ("C:/...") must become the URI path
		// "/C:/..." so url.URL renders file:///C:/... — without the leading
		// slash it renders file:C:/... and SQLite reads "C:" as a URI
		// authority ("invalid uri authority: C:"), so the daemon cannot open
		// a fresh store on Windows at all.
		slashed = "/" + slashed
	}
	escaped := &url.URL{Scheme: "file", Path: slashed, RawQuery: rawQuery}
	return escaped.String()
}

func configureWriterPool(db *sql.DB) {
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
}

// openSQLiteReadPool opens the bounded read pool. When gate is non-nil every
// physical connection is wrapped so the start of each read passes through it
// (see sqliteReadGate); the WAL reclaim closes that gate for a bounded moment
// so a TRUNCATE checkpoint can reset a log no pool reader is holding.
func openSQLiteReadPool(path string, gate *sqliteReadGate, maxOpen int) (*sql.DB, error) {
	connector, err := newSQLiteStoreConnector(sqliteReaderDSN(path))
	if err != nil {
		return nil, err
	}
	if gate != nil {
		connector = gatedConnector{inner: connector, gate: gate}
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxOpen)
	db.SetConnMaxIdleTime(sqliteReaderMaxIdleTime)
	// Force one physical connection now to catch per-connection pragma errors
	// before the store publishes the pool to any callers.
	if err := db.Ping(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func closeSQLitePools(pools ...*sql.DB) error {
	var err error
	for i, pool := range pools {
		if pool != nil && !slices.Contains(pools[:i], pool) {
			err = errors.Join(err, pool.Close())
		}
	}
	return err
}
