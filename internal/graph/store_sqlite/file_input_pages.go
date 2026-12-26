package store_sqlite

import "context"

const (
	fileOwnEdgeRowsSQL = `WITH own AS MATERIALIZED (
SELECT id, from_key, to_key, kind, file_key, line FROM edges INDEXED BY edges_by_file
WHERE view_gen = ?2 AND file_key = (SELECT key FROM edge_paths WHERE text = ?1) LIMIT ?3)
`
	fileOwnEdgesSQL = fileOwnEdgeRowsSQL + `SELECT count(*) FROM own CROSS JOIN edges AS hit `
	// fileOwnTargetsSQL looks up each target's key by its text, as a write does.
	fileOwnTargetsSQL = fileOwnEdgeRowsSQL + `SELECT count(*) FROM own CROSS JOIN symbol_ids AS target ON target.key = own.to_key
CROSS JOIN symbol_ids AS hit ON hit.text = target.text`
	fileEnteringEdgesSQL = `WITH own AS MATERIALIZED (
SELECT from_key, to_key, kind, file_key, line FROM edges INDEXED BY edges_by_to
WHERE view_gen = ?2 AND to_key IN (SELECT known.key FROM nodes AS n INDEXED BY nodes_by_file CROSS JOIN symbol_ids AS known ON known.text = n.id
 WHERE n.file_path = ?1 AND n.view_gen = ?2) LIMIT ?3)
SELECT count(*) FROM own CROSS JOIN edges AS hit `
	fileOwnNodesSQL = `WITH own AS MATERIALIZED (
SELECT id, name, repo_prefix, language FROM nodes INDEXED BY nodes_by_file
WHERE file_path = ?1 AND view_gen = ?2 AND name <> '' LIMIT ?3)
SELECT count(*) FROM own CROSS JOIN nodes AS hit `
	sameEdgeIdentity = `INDEXED BY edges_by_from_line_kind ON hit.view_gen = ?2 AND hit.from_key = own.from_key AND hit.line = own.line
AND hit.kind = own.kind AND hit.to_key = own.to_key AND hit.file_key = own.file_key`
)

// fileInputPageReads seek the index entries a rewrite of a file changes or
// checks, one index each. The index is named so that no plan reads another.
// Left out are the indexes that keep a file's entries on a few pages.
var fileInputPageReads = []string{
	fileOwnEdgesSQL + sameEdgeIdentity,
	fileOwnEdgesSQL + `INDEXED BY edges_by_from_to ON hit.view_gen = ?2 AND hit.from_key = own.from_key AND hit.to_key = own.to_key AND hit.id = own.id`,
	fileOwnEdgesSQL + `INDEXED BY edges_by_to ON hit.view_gen = ?2 AND hit.to_key = own.to_key AND hit.kind = own.kind AND hit.id = own.id`,
	fileOwnEdgesSQL + `INDEXED BY edges_by_kind ON hit.view_gen = ?2 AND hit.kind = own.kind AND hit.id = own.id`,
	fileOwnTargetsSQL,
	// The rewrite states the kept incoming edges again, which looks up each.
	fileEnteringEdgesSQL + sameEdgeIdentity,
	fileOwnNodesSQL + `INDEXED BY nodes_by_name ON hit.name = own.name AND hit.view_gen = ?2 AND hit.id = own.id`,
	fileOwnNodesSQL + `INDEXED BY nodes_by_repo_language_name ON hit.repo_prefix = own.repo_prefix AND hit.language = own.language AND hit.name = own.name AND hit.name <> '' AND hit.view_gen = ?2 AND hit.id = own.id`,
	fileOwnNodesSQL + `INDEXED BY nodes_name_candidates ON hit.view_gen = ?2 AND hit.repo_prefix = own.repo_prefix AND length(hit.name) = length(own.name) AND hit.name <> '' AND hit.id = own.id`,
	`SELECT count(length(f.tokens)) FROM (SELECT id FROM nodes INDEXED BY nodes_by_file WHERE file_path = ?1 AND view_gen = ?2 LIMIT ?3) AS own
CROSS JOIN symbol_fts_rowid AS m ON m.view_gen = ?2 AND m.node_id = own.id CROSS JOIN symbol_fts AS f ON f.rowid = m.fts_rowid`,
}

// ReadFileInputPages reads the pages that a rewrite of the file at path needs
// besides the rows themselves, for at most limit rows a query, so that the
// rewrite does not wait for the disk inside its write transaction. It returns
// nothing: a rewrite finds everything again by itself.
func (s *Store) ReadFileInputPages(ctx context.Context, path string, limit int) error {
	for _, query := range fileInputPageReads {
		var rows int
		if err := s.db.QueryRowContext(ctx, query, path, s.viewGen, limit).Scan(&rows); err != nil {
			return err
		}
	}
	return nil
}
