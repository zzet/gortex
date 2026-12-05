package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

// writerTempAutoVacuumSQL makes the writer connection's in-memory temp
// database return freed pages instead of keeping them on its freelist.
//
// Batch writers stage chunks in connection-local TEMP tables
// (edge_update_matches.go, semantic_node_stamps.go). Under temp_store(MEMORY)
// a DELETE only moves a chunk's pages, metadata overflow included, to the
// temp freelist, so the largest chunk ever staged stays allocated for the life
// of the connection. With incremental auto-vacuum, the clear that ends each
// chunk can hand those pages back.
//
// The temp database has its own auto_vacuum setting: it does not inherit the
// main database's, whatever that is. It takes effect only on a temp database
// that holds no table yet, so it is set when the connection opens. It cannot ride the DSN: modernc
// applies _pragma entries in sorted order, and temp_store(MEMORY), sorting
// after temp.auto_vacuum, resets the temp database.
const writerTempAutoVacuumSQL = `PRAGMA temp.auto_vacuum = INCREMENTAL`

// tempScratchReleaseSQL returns the temp database's free pages. It is a no-op
// when nothing was freed.
const tempScratchReleaseSQL = `PRAGMA temp.incremental_vacuum`

func openSQLiteWriterDB(dsn string) (*sql.DB, error) {
	connector, err := newSQLiteStoreConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(writerTempScratchConnector{inner: connector}), nil
}

// writerTempScratchConnector configures each physical writer connection and
// returns it unwrapped, so every optional driver interface is preserved.
type writerTempScratchConnector struct{ inner driver.Connector }

func (c writerTempScratchConnector) Driver() driver.Driver { return c.inner.Driver() }

func (c writerTempScratchConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		return nil, errors.Join(errors.New("sqlite writer connection cannot execute statements"), conn.Close())
	}
	if _, err := execer.ExecContext(ctx, writerTempAutoVacuumSQL, nil); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}

// clearTempScratch empties one staging table and returns its pages. It runs
// inside the chunk's transaction; a chunk that fails before it is rolled back,
// which discards the staged rows with everything else the chunk wrote.
func clearTempScratch(tx *sql.Tx, clearSQL string) error {
	if _, err := tx.Exec(clearSQL); err != nil {
		return err
	}
	_, err := tx.Exec(tempScratchReleaseSQL)
	return err
}
