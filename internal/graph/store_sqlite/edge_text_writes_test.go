package store_sqlite

import (
	"context"
	"database/sql"
	"testing"
)

// writeTextEdges lets a test INSERT INTO edges_text, stating an edge by its
// texts: the row goes to edges and its texts to the dictionaries. A column the
// statement leaves out takes the default it has in edges.
func writeTextEdges(tb testing.TB, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}) {
	tb.Helper()
	_, err := db.ExecContext(context.Background(), `CREATE TRIGGER IF NOT EXISTS test_edges_text_insert INSTEAD OF INSERT ON edges_text BEGIN
	INSERT INTO symbol_ids(text) SELECT NEW.from_id WHERE NOT EXISTS (SELECT 1 FROM symbol_ids WHERE text = NEW.from_id);
	INSERT INTO symbol_ids(text) SELECT NEW.to_id WHERE NOT EXISTS (SELECT 1 FROM symbol_ids WHERE text = NEW.to_id);
	INSERT INTO edge_paths(text) SELECT NEW.file_path WHERE NEW.file_path IS NOT NULL AND NOT EXISTS (SELECT 1 FROM edge_paths WHERE text = NEW.file_path);
	INSERT INTO edges(id, view_gen, from_key, to_key, is_unresolved, kind, file_key, line,
		confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source)
	VALUES (NEW.id, COALESCE(NEW.view_gen, 0),
		(SELECT key FROM symbol_ids WHERE text = NEW.from_id), (SELECT key FROM symbol_ids WHERE text = NEW.to_id),
		NEW.to_id GLOB 'unresolved::*' OR NEW.to_id GLOB '*::unresolved::*', NEW.kind,
		(SELECT key FROM edge_paths WHERE text = COALESCE(NEW.file_path, '')), COALESCE(NEW.line, 0),
		COALESCE(NEW.confidence, 1.0), COALESCE(NEW.confidence_label, ''), COALESCE(NEW.origin, ''), COALESCE(NEW.tier, ''),
		COALESCE(NEW.cross_repo, 0), NEW.meta, NEW.resolve_terminal, NEW.resolve_terminal_reason, NEW.semantic_source);
END`)
	if err != nil {
		tb.Fatalf("let edges_text take rows: %v", err)
	}
}

// edgeTextSource is what a test reads edges from to see their texts, in either
// layout.
func edgeTextSource(tb testing.TB, db schemaColumnDB) string {
	tb.Helper()
	text, err := textEdges(db)
	if err != nil {
		tb.Fatal(err)
	}
	if text {
		return "edges"
	}
	return "edges_text"
}

// useTextEdges puts edges back into the layout before edgeTextsOnceSchemaVersion,
// every row with its row id, unless they are in it. The caller stamps the
// version.
func useTextEdges(tb testing.TB, db *sql.DB) {
	tb.Helper()
	if text, err := textEdges(db); err != nil {
		tb.Fatal(err)
	} else if text {
		return
	}
	exec := func(statement string) {
		if _, err := db.Exec(statement); err != nil {
			tb.Fatalf("%s: %v", statement, err)
		}
	}
	var triggers int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = 'edges' AND name LIKE '` + rowCountsTable + `_%'`).Scan(&triggers); err != nil {
		tb.Fatal(err)
	}
	exec(edgesTextViewDDL) // a store made from schemaSQL alone has none
	exec(`CREATE TABLE text_edges` + textEdgesTableBody)
	if err := ensureEdgeColumns(db, "text_edges"); err != nil {
		tb.Fatal(err)
	}
	const columns = `id, view_gen, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, resolve_terminal, resolve_terminal_reason, semantic_source, meta`
	exec(`INSERT INTO text_edges(` + columns + `) SELECT ` + columns + ` FROM edges_text ORDER BY id`)
	exec(`INSERT INTO sqlite_sequence(name, seq) SELECT 'text_edges', 0 WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'text_edges')`)
	exec(`UPDATE sqlite_sequence SET seq = COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'edges'), 0) WHERE name = 'text_edges'`)
	exec(`DROP VIEW edges_text`)
	exec(`DROP TABLE edges`)
	for _, dictionary := range edgeDictionaryTables {
		exec(`DROP TABLE ` + dictionary.name)
	}
	exec(`DROP TABLE edge_key_sweep`)
	exec(`ALTER TABLE text_edges RENAME TO edges`)
	for _, index := range textEdgeIndexes {
		exec(index.ddl)
	}
	if triggers > 0 {
		for name, ddl := range rowCounterTriggers {
			exec(`DROP TRIGGER IF EXISTS ` + name)
			exec(ddl)
		}
	}
}
