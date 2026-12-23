package store_sqlite

import "database/sql"

// createDedicatedBasePublicationsTable is the additive v22 catalog migration.
// It shares its idempotent DDL with cold initialization and performs no payload
// scan, authority installation, generation allocation, or active-pointer write.
func createDedicatedBasePublicationsTable(tx *sql.Tx) error {
	_, err := tx.Exec(dedicatedBasePublicationsSchemaSQL)
	return err
}

// Remember the first confirmed absence, not the age of the index. A return
// and departure between two sweeps must cancel that evidence atomically with
// registration. Nothing here runs on ref touches or unchanged checkout polls.
const dedicatedBaseIdleSchemaSQL = `
CREATE TABLE IF NOT EXISTS dedicated_base_idle (
	graph_id TEXT PRIMARY KEY REFERENCES dedicated_base_publications(graph_id) ON DELETE CASCADE,
	family_id TEXT NOT NULL,
	since INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS dedicated_base_ref_arrived AFTER INSERT ON ref_views
BEGIN DELETE FROM dedicated_base_idle WHERE graph_id=NEW.graph_id; END;
CREATE TRIGGER IF NOT EXISTS dedicated_base_ref_moved AFTER UPDATE OF graph_id ON ref_views
WHEN NEW.graph_id<>OLD.graph_id
BEGIN DELETE FROM dedicated_base_idle WHERE graph_id=NEW.graph_id; END;
CREATE TRIGGER IF NOT EXISTS dedicated_base_checkout_arrived AFTER INSERT ON checkouts
WHEN NEW.effective_mode='automatic' OR NEW.desired_mode='automatic' OR NEW.state='demoting'
BEGIN DELETE FROM dedicated_base_idle WHERE family_id=NEW.family_id; END;
CREATE TRIGGER IF NOT EXISTS dedicated_base_checkout_changed
AFTER UPDATE OF family_id,effective_mode,desired_mode,state ON checkouts
WHEN (NEW.effective_mode='automatic' OR NEW.desired_mode='automatic' OR NEW.state='demoting')
 AND (NEW.family_id<>OLD.family_id OR NEW.effective_mode<>OLD.effective_mode OR NEW.desired_mode<>OLD.desired_mode
      OR NEW.state<>OLD.state AND (NEW.state='demoting' OR OLD.state IN ('forgetting_checkout','primary_closure_retiring')))
BEGIN DELETE FROM dedicated_base_idle WHERE family_id=NEW.family_id; END;
CREATE TRIGGER IF NOT EXISTS dedicated_base_demotion_started AFTER INSERT ON intent_transitions
WHEN NEW.requested_mode='automatic'
BEGIN DELETE FROM dedicated_base_idle WHERE family_id=(SELECT family_id FROM checkouts WHERE checkout_id=NEW.checkout_id); END;
CREATE TRIGGER IF NOT EXISTS dedicated_base_attempt_changed
AFTER UPDATE OF generation_id,desired_epoch,authority_epoch ON dedicated_base_publications
BEGIN DELETE FROM dedicated_base_idle WHERE graph_id=NEW.graph_id; END;`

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
	_, err := tx.Exec(dedicatedBaseIdleSchemaSQL)
	return err
}
