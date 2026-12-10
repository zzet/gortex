package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
)

// StoredSelectorReadFault is armed only after a real checkout route has been
// admitted. It intercepts the first payload SELECT for one generation, via
// either database/sql execution path, leaving catalog and mask reads intact.
type StoredSelectorReadFault struct {
	driver.Connector
	Generation int64
	Statement  string
	Marked     bool
}

func (f *StoredSelectorReadFault) queryFault(ctx context.Context, query string, args []driver.NamedValue) error {
	if f.Generation == 0 || f.Statement != "" || !strings.Contains(query, "FROM nodes") {
		return nil
	}
	for _, arg := range args {
		if arg.Value == f.Generation {
			f.Statement = query
			f.Marked = graph.IsSymbolSearchRead(ctx)
			return &symbolReadFault{code: sqlite3.SQLITE_BUSY}
		}
	}
	return nil
}

func (f *StoredSelectorReadFault) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &storedSelectorFaultConn{Conn: conn, fault: f}, nil
}

type storedSelectorFaultConn struct {
	driver.Conn
	fault *StoredSelectorReadFault
}

func (c *storedSelectorFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.fault.queryFault(ctx, query, args); err != nil {
		return nil, err
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c *storedSelectorFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *storedSelectorFaultConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *storedSelectorFaultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &storedSelectorFaultStmt{Stmt: stmt, query: query, fault: c.fault}, nil
}

type storedSelectorFaultStmt struct {
	driver.Stmt
	query string
	fault *StoredSelectorReadFault
}

func (s *storedSelectorFaultStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.fault.queryFault(ctx, s.query, args); err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

func StoredSelectorFixtureReader(t *testing.T, writer *Store) (*Store, *StoredSelectorReadFault) {
	t.Helper()
	connector, err := newSQLiteStoreConnector(sqliteReaderDSN(writer.dbPath))
	require.NoError(t, err)
	fault := &StoredSelectorReadFault{Connector: connector}
	db := sql.OpenDB(fault)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	// The production materializer gets the control plane from the writer and
	// uses this separate reader for the same database's payload.
	reader := &Store{storeCore: &storeCore{db: db, dbPath: writer.dbPath}}
	reader.stmtGenerationAllNodes, err = db.Prepare(generationAllNodesSQL)
	require.NoError(t, err)
	reader.stmtGetNode, err = db.Prepare(
		"SELECT " + lookupNodeCols + " FROM nodes WHERE id = ? AND view_gen = ?")
	require.NoError(t, err)
	return reader, fault
}
