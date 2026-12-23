package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// The texts of the edges table.
//
// Two node ids and a path are most of what an edge says, and every index that
// leads with one of them repeats it. edges therefore stores integer keys, and
// each text is kept once: node ids and unresolved targets in symbol_ids, the
// recording files in edge_paths.
//
//   - A key is never changed and never used again (AUTOINCREMENT), so a key that
//     was read stays readable: a text that was forgotten and is written again
//     gets a new key.
//   - Keys are given out in order of first use. Edges written together then get
//     neighbouring keys, and land on few pages of each index.
//   - Key 0 is the empty text in both tables. It always exists.
//   - A writer resolves its texts inside the transaction that writes the rows.
//     A key taken from another transaction may have been rolled back or swept.
//
// A read finds its rows by key, and turns keys back into text in its result
// list:
//
//	from_key = (SELECT key FROM symbol_ids WHERE text = ?)
//	(SELECT text FROM symbol_ids WHERE key = from_key)
//
// A text that is not in the dictionary has no key and no rows: the comparison is
// NULL. Exclusions therefore use IS NOT, or NOT IN a list of keys that exist.
const (
	symbolIDsTableBody = ` (
    key  INTEGER PRIMARY KEY AUTOINCREMENT,
    text TEXT NOT NULL UNIQUE,
    ` + symbolRepoColumnDDL + `,
    ` + symbolUnresolvedRepoColumnDDL + `,
    ` + symbolReceiverColumnDDL + `,
    ` + symbolReceiverDirColumnDDL + `
)`
	edgePathsTableBody = ` (
    key  INTEGER PRIMARY KEY AUTOINCREMENT,
    text TEXT NOT NULL UNIQUE
)`

	// emptyTextKey is the key of the empty text.
	emptyTextKey = 0
)

// edgeDictionaryTables are the two dictionaries.
var edgeDictionaryTables = []struct{ name, body string }{
	{"symbol_ids", symbolIDsTableBody},
	{"edge_paths", edgePathsTableBody},
}

// edgeDictionarySchemaSQL creates both dictionaries with their empty text, and
// the record of the last sweep over them.
var edgeDictionarySchemaSQL = func() string {
	ddl := "\n" + edgeKeySweepTableSQL
	for _, table := range edgeDictionaryTables {
		ddl += `CREATE TABLE IF NOT EXISTS ` + table.name + table.body + `;
INSERT INTO ` + table.name + `(key, text) SELECT 0, '' WHERE NOT EXISTS (SELECT 1 FROM ` + table.name + ` WHERE key = 0);
`
	}
	return ddl
}()

// edgeIdentityMatchSQL selects one edge: it binds from, to, kind, path, line and
// generation, in that order.
const edgeIdentityMatchSQL = `from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND kind = ? AND file_key = (SELECT key FROM edge_paths WHERE text = ?) AND line = ? AND view_gen = ?`

// The texts of an edge row, for the result list of a query whose only table with
// these columns is edges, and of one that calls it e. A key without a text, which
// only a damaged store has, reads as the empty text.
const (
	edgeFromText = `ifnull((SELECT text FROM symbol_ids WHERE key = from_key), '')`
	edgeToText   = `ifnull((SELECT text FROM symbol_ids WHERE key = to_key), '')`
	edgeFileText = `ifnull((SELECT text FROM edge_paths WHERE key = file_key), '')`

	qualifiedFromText = `ifnull((SELECT text FROM symbol_ids WHERE key = e.from_key), '')`
	qualifiedToText   = `ifnull((SELECT text FROM symbol_ids WHERE key = e.to_key), '')`
	qualifiedFileText = `ifnull((SELECT text FROM edge_paths WHERE key = e.file_key), '')`

	edgeIdentityTexts = edgeFromText + `, ` + edgeToText + `, kind, ` + edgeFileText + `, line`
)

// symbolKeysSQL is a parenthesised set of the keys of count bound node ids. An id
// without a key has no edges.
func symbolKeysSQL(count int) string {
	return `(SELECT key FROM symbol_ids WHERE text IN (` + inPlaceholders(count) + `))`
}

// The parts of a symbol text that queries filter or join on.
const (
	// symbolRepoColumnDDL mirrors graph.RepoPrefixOfID exactly: the substring
	// before the first '/' when that slash is past position 1, else '' (bare
	// unresolved sentinels and single-repo-mode ids). Parity is asserted against
	// the Go helper by TestEdgeScopeColumnsMirrorGoHelpers.
	symbolRepoColumnDDL = `repo TEXT GENERATED ALWAYS AS (
        CASE WHEN instr(text, '/') > 1 THEN substr(text, 1, instr(text, '/') - 1) ELSE '' END
    ) VIRTUAL`

	// symbolUnresolvedRepoColumnDDL mirrors graph.UnresolvedRepoPrefix exactly for
	// unresolved targets: '' for the bare 'unresolved::' prefix form, the leading
	// '<repo>' for the '<repo>::unresolved::' infix form, NULL for anything else.
	// NULL is deliberately fail-open: a consumer predicate must treat it as "load
	// the row and let the Go filter decide".
	symbolUnresolvedRepoColumnDDL = `unresolved_repo TEXT GENERATED ALWAYS AS (
        CASE WHEN text >= 'unresolved::' AND text < 'unresolved:;' THEN ''
             WHEN instr(text, '::unresolved::') > 1 THEN substr(text, 1, instr(text, '::unresolved::') - 1)
             ELSE NULL END
    ) VIRTUAL`

	// receiver and receiver_dir are the final '<file>::<type>' segments a Go
	// member_of edge target carries. rtrim(X, replace(X, ':', '')) stops at X's
	// final colon, which gives the final '::' delimiter without a reverse() user
	// function. All graph IDs use colons only as '::' separators, so the two
	// substrings exactly mirror strings.LastIndex(to, "::") in the resolver
	// fallback.
	symbolReceiverPrefixExpr = `rtrim(text, replace(text, ':', ''))`
	symbolReceiverFileExpr   = `substr(text, 1, length(` + symbolReceiverPrefixExpr + `) - 2)`
	symbolReceiverNameExpr   = `substr(text, length(` + symbolReceiverPrefixExpr + `) + 1)`

	symbolReceiverColumnDDL = `receiver TEXT GENERATED ALWAYS AS (
        CASE WHEN instr(text, '::') > 1 AND ` + symbolReceiverNameExpr + ` <> ''
             THEN ` + symbolReceiverNameExpr + ` ELSE NULL END
    ) VIRTUAL`

	// filepath.Dir for normalized graph paths, expressed with built-in SQLite
	// string functions. The file segment is separator-normalized like
	// fileDirColumnDDL so the rebind join's two sides agree on native-separator
	// stores; changing the expression needs a schemaMigrations entry, like
	// file_dir.
	symbolReceiverNormFileExpr = `replace(` + symbolReceiverFileExpr + `, '\', '/')`

	symbolReceiverDirColumnDDL = `receiver_dir TEXT GENERATED ALWAYS AS (
        CASE WHEN instr(text, '::') <= 1 OR ` + symbolReceiverNameExpr + ` = '' THEN NULL
             WHEN instr(` + symbolReceiverNormFileExpr + `, '/') = 0 THEN '.'
             WHEN rtrim(rtrim(` + symbolReceiverNormFileExpr + `,
                             replace(` + symbolReceiverNormFileExpr + `, '/', '')), '/') = '' THEN '/'
             ELSE rtrim(rtrim(` + symbolReceiverNormFileExpr + `,
                             replace(` + symbolReceiverNormFileExpr + `, '/', '')), '/') END
    ) VIRTUAL`
)

// The symbols two synthesizers start from. Each finds its few targets here and
// their edges through edges_by_to.
const (
	symbolFnValueIndexName  = "symbol_ids_fnvalue"
	symbolFnValuePredicate  = `text LIKE '%::unresolved::fnvalue::%'`
	symbolFnValueIndexDDL   = `CREATE INDEX IF NOT EXISTS symbol_ids_fnvalue ON symbol_ids(key) WHERE ` + symbolFnValuePredicate
	symbolExternalIndexName = "symbol_ids_external"
	// symbolExternalPredicate matches the external-call terminals. The index and
	// the query share it: SQLite only uses a partial index when the query's WHERE
	// matches the index's.
	symbolExternalPredicate = `(text GLOB 'dep::*' OR text GLOB 'external::*' OR text GLOB 'stdlib::*' OR text GLOB '*::stdlib::*' OR text GLOB 'external-call::*')`
	symbolExternalIndexDDL  = `CREATE INDEX IF NOT EXISTS symbol_ids_external ON symbol_ids(key) WHERE ` + symbolExternalPredicate
)

// edgesTextViewDDL is edges with its texts, for reads that filter on neither
// endpoint nor file. Every text costs a lookup per row, and a condition on one
// cannot use an index: find rows by key instead.
const edgesTextViewDDL = `CREATE VIEW IF NOT EXISTS edges_text AS
SELECT id, view_gen,
       (SELECT text FROM symbol_ids WHERE key = from_key) AS from_id,
       (SELECT text FROM symbol_ids WHERE key = to_key) AS to_id,
       kind,
       (SELECT text FROM edge_paths WHERE key = file_key) AS file_path,
       line, confidence, confidence_label, origin, tier, cross_repo,
       is_unresolved, resolve_terminal, resolve_terminal_reason, semantic_source, meta,
       from_key, to_key, file_key
FROM edges`

// edgeTextTx is the transaction a writer resolves its texts in.
type edgeTextTx interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// edgeKeys holds the keys of the texts one transaction writes.
type edgeKeys struct {
	symbols, paths textKeys
}

// textKeys holds the key of every text a writer collected.
type textKeys map[string]int64

// unknownTextKey stands for the key of a text until it is read.
const unknownTextKey = -1

// of returns the key of text. Key 0 for a text that was not collected would store
// an edge with an empty name.
func (k textKeys) of(text string) (int64, error) {
	key, collected := k[text]
	if !collected || key == unknownTextKey {
		return 0, fmt.Errorf("edge text %q has no key", text)
	}
	return key, nil
}

// edgeIdentityKeys is the stored form of a sqliteEdgeIdentity.
type edgeIdentityKeys struct {
	from, to, file int64
	kind           graph.EdgeKind
	line           int
}

// internEdgeTexts returns the keys of every text edges name, and adds the texts
// the dictionaries do not have yet. The keys are valid in tx only.
//
// jsonText is for the writer that sends rows as JSON. JSON replaces a byte that
// is not UTF-8, in the node ids it writes too, and an edge has to name its node.
func internEdgeTexts(ctx context.Context, tx edgeTextTx, edges []*graph.Edge, jsonText bool) (edgeKeys, error) {
	texts := newEdgeTexts()
	for _, edge := range edges {
		if edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) {
			continue
		}
		texts.add(edge.From, edge.To, edge.FilePath)
	}
	return texts.intern(ctx, tx, jsonText)
}

func (k edgeKeys) of(e *graph.Edge) (keys edgeIdentityKeys, err error) {
	keys.kind, keys.line = e.Kind, e.Line
	keys.from, keys.to, keys.file, err = k.ofTexts(e.From, e.To, e.FilePath)
	return keys, err
}

func (k edgeKeys) ofTexts(from, to, path string) (fromKey, toKey, fileKey int64, err error) {
	if fromKey, err = k.symbols.of(from); err != nil {
		return 0, 0, 0, err
	}
	if toKey, err = k.symbols.of(to); err != nil {
		return 0, 0, 0, err
	}
	fileKey, err = k.paths.of(path)
	return fromKey, toKey, fileKey, err
}

// insertedEdges says which edges of a batch became rows. Several edges of a batch
// may be one row: they are equal, or differ in bytes that JSON replaces.
type insertedEdges struct {
	keys edgeKeys
	rows map[edgeIdentityKeys]struct{}
}

func (i insertedEdges) add(rows *sql.Rows) error {
	var key edgeIdentityKeys
	if err := rows.Scan(&key.from, &key.to, &key.kind, &key.file, &key.line); err != nil {
		return err
	}
	i.rows[key] = struct{}{}
	return nil
}

// take reports whether e became a row, once for each row.
func (i insertedEdges) take(e *graph.Edge) (bool, error) {
	key, err := i.keys.of(e)
	if err != nil {
		return false, err
	}
	_, inserted := i.rows[key]
	delete(i.rows, key)
	return inserted, nil
}

// edgeTexts collects the texts of the edges a writer is about to store.
type edgeTexts struct {
	symbols, paths *edgeTextSet
}

func newEdgeTexts() edgeTexts { return edgeTexts{newEdgeTextSet(), newEdgeTextSet()} }

func (t edgeTexts) add(from, to, path string) {
	t.symbols.add(from)
	t.symbols.add(to)
	t.paths.add(path)
}

func (t edgeTexts) intern(ctx context.Context, tx edgeTextTx, jsonText bool) (edgeKeys, error) {
	symbols, err := t.symbols.intern(ctx, tx, "symbol_ids", jsonText)
	if err != nil {
		return edgeKeys{}, err
	}
	paths, err := t.paths.intern(ctx, tx, "edge_paths", jsonText)
	return edgeKeys{symbols: symbols, paths: paths}, err
}

// edgeTextSet collects distinct texts in order of first use.
type edgeTextSet struct {
	order []string
	keys  textKeys
}

func newEdgeTextSet() *edgeTextSet {
	return &edgeTextSet{keys: textKeys{"": emptyTextKey}}
}

func (s *edgeTextSet) add(text string) {
	if _, seen := s.keys[text]; !seen {
		s.keys[text] = unknownTextKey
		s.order = append(s.order, text)
	}
}

const (
	edgeTextBatchRows  = 4096
	edgeTextBatchBytes = 1 << 20
)

// intern resolves the collected texts and returns their keys.
func (s *edgeTextSet) intern(ctx context.Context, tx edgeTextTx, table string, jsonText bool) (textKeys, error) {
	batch, size := make([]string, 0, min(len(s.order), edgeTextBatchRows)), 0
	flush := func() error {
		err := s.internBatch(ctx, tx, table, batch)
		batch, size = batch[:0], 0
		return err
	}
	for _, text := range s.order {
		if !jsonText && !utf8.ValidString(text) {
			if err := s.internText(ctx, tx, table, text); err != nil {
				return nil, err
			}
			continue
		}
		if len(batch) == edgeTextBatchRows || (len(batch) > 0 && size+len(text) > edgeTextBatchBytes) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		batch, size = append(batch, text), size+len(text)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return s.keys, nil
}

func (s *edgeTextSet) internBatch(ctx context.Context, tx edgeTextTx, table string, texts []string) error {
	missing, err := s.find(ctx, tx, table, texts)
	if err != nil || len(missing) == 0 {
		return err
	}
	payload, err := json.Marshal(missing)
	if err != nil {
		return err
	}
	// OR IGNORE: two texts that JSON changes may become the same one.
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO `+table+`(text) SELECT value FROM json_each(?)`, string(payload)); err != nil {
		return fmt.Errorf("add to %s: %w", table, err)
	}
	if missing, err = s.find(ctx, tx, table, missing); err != nil {
		return err
	}
	for _, text := range missing {
		if err := s.internText(ctx, tx, table, text); err != nil {
			return err
		}
	}
	return nil
}

// find records the key of every text that has one and returns the others.
func (s *edgeTextSet) find(ctx context.Context, tx edgeTextTx, table string, texts []string) ([]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	payload, err := json.Marshal(texts)
	if err != nil {
		return nil, err
	}
	found := make([]bool, len(texts))
	if err := queryKeys(ctx, tx, `SELECT wanted.key, known.key FROM json_each(?) AS wanted CROSS JOIN `+table+` AS known ON known.text = wanted.value`, string(payload), func(at int, key int64) {
		found[at], s.keys[texts[at]] = true, key
	}); err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	var missing []string
	for i, text := range texts {
		if !found[i] {
			missing = append(missing, text)
		}
	}
	return missing, nil
}

// internText resolves one text that JSON cannot carry unchanged.
func (s *edgeTextSet) internText(ctx context.Context, tx edgeTextTx, table, text string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(text) SELECT ?1 WHERE NOT EXISTS (SELECT 1 FROM `+table+` WHERE text = ?1)`, text); err != nil {
		return fmt.Errorf("add to %s: %w", table, err)
	}
	return queryKeys(ctx, tx, `SELECT 0, key FROM `+table+` WHERE text = ?`, text, func(_ int, key int64) { s.keys[text] = key })
}

func queryKeys(ctx context.Context, tx edgeTextTx, query, arg string, yield func(at int, key int64)) error {
	rows, err := tx.QueryContext(ctx, query, arg)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var at int
		var key int64
		if err := rows.Scan(&at, &key); err != nil {
			return err
		}
		yield(at, key)
	}
	return rows.Err()
}
