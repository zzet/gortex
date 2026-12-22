package store_sqlite

import "database/sql"

// createDedicatedBasePublicationsTable is the additive v22 catalog migration.
// It shares its idempotent DDL with cold initialization and performs no payload
// scan, authority installation, generation allocation, or active-pointer write.
func createDedicatedBasePublicationsTable(tx *sql.Tx) error {
	_, err := tx.Exec(dedicatedBasePublicationsSchemaSQL)
	return err
}

// Earlier migrations may already have created the table with the current DDL.
func addDedicatedBaseReleaseColumns(tx *sql.Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"release_epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"released_head_tree", "TEXT NOT NULL DEFAULT ''"},
		{"released_head_epoch", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_xinfo('dedicated_base_publications') WHERE name=?)`, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(`ALTER TABLE dedicated_base_publications ADD COLUMN ` + column.name + ` ` + column.definition); err != nil {
				return err
			}
		}
	}
	return nil
}
