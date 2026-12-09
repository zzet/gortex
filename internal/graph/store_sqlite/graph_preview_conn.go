package store_sqlite

import (
	"database/sql"
	"errors"
	"sync"
)

// errPreviewRankClosed reports a preview build against a closed store.
var errPreviewRankClosed = errors.New("store_sqlite: preview ranking connection is closed")

// previewRankPool is the store's one long-lived graph-preview ranking
// connection. Ranking sorts the corpus's edge endpoints, so its temp store is
// on disk (temp_store=FILE) instead of in the shared pool's memory. It is
// opened on the first build, admitted through the same read gate as the pool
// (so a WAL reclaim's closed admission also holds it off), and closed with the
// store.
type previewRankPool struct {
	mu     sync.Mutex
	db     *sql.DB
	closed bool
}

// previewRankDB returns the ranking connection. An in-memory store has no
// second connection to the same database, so it ranks on its single pool.
func (s *Store) previewRankDB() (*sql.DB, error) {
	if s.dbPath == "" || s.dbPath == ":memory:" {
		return s.db, nil
	}
	p := &s.previewRank
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errPreviewRankClosed
	}
	if p.db == nil {
		// mode=ro keeps the main file read-only while TEMP stays writable;
		// temp_store(1) is FILE.
		connector, err := newSQLiteStoreConnector(sqliteDSN(s.dbPath, "mode=ro&"+sqliteBusyPragma+"&_pragma=temp_store(1)"))
		if err != nil {
			return nil, err
		}
		if s.readGate != nil {
			connector = gatedConnector{inner: connector, gate: s.readGate}
		}
		db := sql.OpenDB(connector)
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		p.db = db
	}
	return p.db, nil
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
