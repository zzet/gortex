package indexer

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// Compare stable identities and the full FTS mapping, not merely counts.
func diskBulkSnapshot(t *testing.T, db *sql.DB) [][]string {
	t.Helper()
	var snapshot [][]string
	for _, query := range []string{
		"SELECT id || '|' || kind || '|' || name || '|' || file_path FROM nodes ORDER BY id",
		"SELECT from_id || '|' || to_id || '|' || kind || '|' || file_path || '|' || line FROM edges ORDER BY from_id,to_id,kind,file_path,line",
		"SELECT m.node_id || '|' || f.tokens FROM symbol_fts_rowid m JOIN symbol_fts f ON f.rowid=m.fts_rowid ORDER BY m.node_id",
	} {
		rows, err := db.Query(query)
		require.NoError(t, err)
		var values []string
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		snapshot = append(snapshot, values)
	}
	return snapshot
}
