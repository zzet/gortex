package store_sqlite

import (
	"database/sql"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// errPreviewRankClosed reports a preview build against a closed store.
var errPreviewRankClosed = errors.New("store_sqlite: preview ranking connection is closed")

// previewRankPool is the store's graph-preview ranking pool. Ranking sorts the
// corpus's edge endpoints, so its temp store is on disk (temp_store=FILE)
// instead of in the shared pool's memory. It is opened on the first build,
// admitted through the same read gate as the pool (so a WAL reclaim's closed
// admission also holds it off), closes its physical connection after each build
// (SetMaxIdleConns(0)) so temp freelist pages are released and sqlite_stat1
// refreshes are picked up, and is closed with the store.
type previewRankPool struct {
	mu     sync.Mutex
	db     *sql.DB
	closed bool
}

// isMemoryPreviewPath reports whether path names an in-process SQLite database
// that cannot be reopened on a separate read-only file connection.
func isMemoryPreviewPath(path string) bool {
	if path == "" || isMemoryPath(path) {
		return true
	}
	if !strings.HasPrefix(path, "file:") {
		return false
	}
	parsed, err := url.Parse(path)
	if err != nil {
		return false
	}
	return slices.Contains(parsed.Query()["mode"], "memory")
}

func sqlitePreviewRankDSN(path string) string {
	return strings.Replace(sqliteReaderDSN(path), "temp_store(MEMORY)", "temp_store(FILE)", 1)
}

// previewRankDB returns the ranking pool and whether it uses disk-backed temp
// storage. An in-memory or single-pool store has no second connection to the
// same database, so it ranks on s.db.
func (s *Store) previewRankDB() (*sql.DB, bool, error) {
	if s.coreless() || s.closed.Load() {
		return nil, false, errPreviewRankClosed
	}
	if isMemoryPreviewPath(s.dbPath) || s.db == s.writerDB {
		return s.db, false, nil
	}
	p := &s.previewRank
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || s.closed.Load() {
		return nil, false, errPreviewRankClosed
	}
	if p.db == nil {
		// Reuse the reader DSN (mode=ro, busy_timeout, cache_size, mmap_size)
		// with temp_store swapped from MEMORY to FILE so corpus-sized sorts
		// spill to disk while keeping the shared reader cache and mmap window.
		connector, err := newSQLiteStoreConnector(sqlitePreviewRankDSN(s.dbPath))
		if err != nil {
			return nil, false, err
		}
		if s.readGate != nil {
			connector = gatedConnector{inner: connector, gate: s.readGate}
		}
		db := sql.OpenDB(connector)
		db.SetMaxOpenConns(1)
		// Preview builds are infrequent and throttled; zero idle connections
		// releases the temp database file and lets the next build load any
		// updated sqlite_stat1 statistics.
		db.SetMaxIdleConns(0)
		p.db = db
	}
	return p.db, true, nil
}

func (p *previewRankPool) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.db == nil {
		return nil
	}
	err := p.db.Close()
	p.db = nil
	return err
}
