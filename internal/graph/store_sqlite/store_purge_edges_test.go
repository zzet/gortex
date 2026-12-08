package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite "modernc.org/sqlite"
)

type purgeEdgeStatement struct {
	query        string
	args         []any
	plan         []string
	rowsAffected int64
}

// purgeEdgeConn records every edge DELETE the purge really executes, with the
// query plan SQLite chose for it on the same connection (so TEMP tables the
// purge created are still visible to EXPLAIN).
type purgeEdgeConn struct {
	driver.Conn
	statements *[]purgeEdgeStatement
}

func (c *purgeEdgeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err != nil || !strings.HasPrefix(query, "DELETE FROM edges WHERE ") {
		return result, err
	}
	statement := purgeEdgeStatement{query: query}
	for _, arg := range args {
		statement.args = append(statement.args, arg.Value)
	}
	if statement.rowsAffected, err = result.RowsAffected(); err != nil {
		return nil, err
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, `EXPLAIN QUERY PLAN `+query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // read cursor only
	values := make([]driver.Value, len(rows.Columns()))
	for {
		err := rows.Next(values)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		statement.plan = append(statement.plan, values[len(values)-1].(string))
	}
	*c.statements = append(*c.statements, statement)
	return result, nil
}

func (c *purgeEdgeConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *purgeEdgeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

type purgeEdgeConnector struct {
	driver.Connector
	statements *[]purgeEdgeStatement
}

func (c purgeEdgeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &purgeEdgeConn{Conn: conn, statements: c.statements}, nil
}

// Every edges index except the UNIQUE autoindex leads with view_gen, so a
// `to_id IN (...)` delete can only scan the table. Issued once per 900-node
// batch, purging a large repository read the whole edges table once per
// batch. The purge must never plan a full edges scan: outgoing deletes seek
// the autoindex, incoming deletes walk bounded primary-key ranges once.
func TestPurgeRepo_EdgeDeletePlansAreBounded(t *testing.T) {
	for _, count := range []int{1, 2000} {
		for _, edgeCount := range []int{3 * purgeEdgeChunkRows, 3*purgeEdgeChunkRows + 1} {
			t.Run(strconv.Itoa(count)+"/"+strconv.Itoa(edgeCount), func(t *testing.T) {
				// Given more than two 900-ID batches, edges in both directions,
				// gapped rowids, one whole chunk with no matching incoming edge,
				// and an exact or partial final chunk.
				s := openPurgeStore(t)
				tx, err := s.writerDB.Begin()
				require.NoError(t, err)
				defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op
				for i := range count {
					id := strconv.Itoa(i)
					_, err := tx.Exec(`INSERT INTO nodes (id, kind, name, file_path, repo_prefix) VALUES (?, 'function', 'A', 'a.go', 'repoA')`, id)
					require.NoError(t, err)
					_, err = tx.Exec(`INSERT INTO edges (from_id, to_id, kind) VALUES (?, 'other', 'calls')`, id)
					require.NoError(t, err)
				}
				_, err = tx.Exec(`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i+1 < ?)
INSERT INTO edges (id, from_id, to_id, kind, line)
SELECT 100000+i*3, 'other', CASE WHEN i >= ?2 AND i < 2*?2 THEN 'kept' ELSE '0' END, 'calls', i FROM n`, edgeCount, purgeEdgeChunkRows)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())

				// The checkpoint loop reads writerDB without writeMu; join it
				// before swapping in the observing writer.
				s.stopCheckpointLoop()
				var statements []purgeEdgeStatement
				base, err := sqlite.NewConnector(sqliteWriterDSN(s.Path()))
				require.NoError(t, err)
				writer := sql.OpenDB(purgeEdgeConnector{Connector: base, statements: &statements})
				writer.SetMaxOpenConns(1)
				s.writeMu.Lock()
				original := s.writerDB
				s.writerDB = writer
				s.writeMu.Unlock()
				t.Cleanup(func() {
					s.writeMu.Lock()
					s.writerDB = original
					s.writeMu.Unlock()
					require.NoError(t, writer.Close())
				})

				require.NoError(t, s.PurgeRepo("repoA"))

				fromStatements, toStatements, emptyChunks := 0, 0, 0
				// Outgoing deletes remove the per-node rows first, so the walk
				// starts just below the first fixture key.
				previousUpper := int64(100000 - 1)
				for _, statement := range statements {
					shape := statement.query[:minInt(len(statement.query), 64)]
					for _, detail := range statement.plan {
						require.NotContains(t, detail, "CORRELATED", shape)
						require.NotContains(t, detail, "SCAN edges", "full edges scan: %s", shape)
					}
					switch {
					case strings.HasPrefix(statement.query, "DELETE FROM edges WHERE from_id IN ("):
						fromStatements++
						require.NotEmpty(t, statement.args)
						require.LessOrEqual(t, len(statement.args), 900)
						require.Contains(t, strings.Join(statement.plan, "\n"), "SEARCH edges")
					case strings.HasPrefix(statement.query, "DELETE FROM edges WHERE id > ? AND id <= ? AND to_id IN ("):
						toStatements++
						require.Len(t, statement.args, 2)
						require.Equal(t, previousUpper, statement.args[0], "ranges must be contiguous")
						previousUpper = statement.args[1].(int64)
						wantUpper := int64(100000 + (minInt(toStatements*purgeEdgeChunkRows, edgeCount)-1)*3)
						require.Equal(t, wantUpper, previousUpper, "each range covers at most one chunk of rows")
						require.Contains(t, statement.plan, "SEARCH edges USING INTEGER PRIMARY KEY (rowid>? AND rowid<?)")
						if statement.rowsAffected == 0 {
							emptyChunks++
						}
					default:
						t.Fatalf("unexpected edge DELETE: %s; plan: %v", statement.query, statement.plan)
					}
				}
				// An exact multiple adds no empty tail statement, and the empty
				// middle chunk does not end the walk before later matches.
				require.Equal(t, (count+899)/900, fromStatements)
				require.Equal(t, (edgeCount+purgeEdgeChunkRows-1)/purgeEdgeChunkRows, toStatements)
				require.Equal(t, 1, emptyChunks)
				var remaining int
				require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&remaining))
				require.Equal(t, purgeEdgeChunkRows, remaining)
			})
		}
	}
}
