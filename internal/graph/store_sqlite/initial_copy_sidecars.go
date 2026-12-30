package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// Only the ownership masks and input manifests refuse generation zero. The
// same registries also contain contracts and derivation stamps, which can be
// present there. Index state is the caller's final step, and the FTS maps
// must travel with their documents under newly allocated docids.
var initialSidecarTables = slices.DeleteFunc(payloadSweepTables(), func(table string) bool {
	switch table {
	case "repo_index_state",
		"generation_file_masks", "generation_node_tombstones", "generation_edge_sources", "generation_producer_completeness",
		"generation_input_manifest", "generation_input_manifest_meta":
		return true
	}
	return slices.ContainsFunc(generationFTSDocidMaps, func(m ftsDocidMap) bool { return m.ids == table })
})

// The cursor owns no live statement. A step may share its immutable SQL with
// the previous cursor, but never writes into that cursor's key slice.
type initialSidecarCursor struct {
	table   int
	page    *initialSidecarPage
	after   []any
	docids  []int64
	byOwner bool
}

func (c initialSidecarCursor) operation() string {
	if c.table < len(initialSidecarTables) {
		return initialSidecarTables[c.table]
	}
	if i := c.table - len(initialSidecarTables); i < len(generationFTSDocidMaps) {
		return generationFTSDocidMaps[i].fts
	}
	return ""
}

func (c initialSidecarCursor) step(ctx context.Context, tx *sql.Tx, to int64, repo string, limit int) (next initialSidecarCursor, moved GenerationCopyCounts, done bool, err error) {
	if limit <= 0 {
		return c, moved, false, fmt.Errorf("%w: initial sidecar page limit must be positive", ErrCatalogInvalidValue)
	}
	next = c
	switch {
	case c.table < len(initialSidecarTables):
		if next.page == nil {
			next.page, err = describeInitialSidecar(ctx, tx, initialSidecarTables[c.table])
			if err != nil {
				return c, moved, false, err
			}
		}
		moved.Rows, next.after, err = next.page.copy(ctx, tx, to, repo, c.after, limit)
	case c.table < len(initialSidecarTables)+len(generationFTSDocidMaps):
		m := generationFTSDocidMaps[c.table-len(initialSidecarTables)]
		moved.Rows, err = next.copyFTSPage(ctx, tx, m, to, repo, limit)
	default:
		return c, moved, true, nil
	}
	if err != nil {
		return c, GenerationCopyCounts{}, false, fmt.Errorf("store_sqlite: copy initial %s page: %w", c.operation(), err)
	}
	if next.after == nil && len(next.docids) == 0 {
		next = initialSidecarCursor{table: c.table + 1}
	}
	return next, moved, next.table == len(initialSidecarTables)+len(generationFTSDocidMaps), nil
}

type initialSidecarPage struct {
	first, resume, last string
	keyCount            int
	scoped              bool
}

// The primary key is the paging order except where repo_prefix does not
// follow view_gen. Seek those tables through their repository indexes, using
// the trailing primary key of a WITHOUT ROWID index to break ties.
func describeInitialSidecar(ctx context.Context, tx *sql.Tx, table string) (*initialSidecarPage, error) {
	columns, err := generationCopyColumns(ctx, tx, table)
	if err != nil {
		return nil, err
	}
	gen := slices.Index(columns, viewGenColumnName)
	if gen < 0 {
		return nil, fmt.Errorf("store_sqlite: %s is not generation-keyed", table)
	}
	p := &initialSidecarPage{scoped: slices.Contains(columns, "repo_prefix")}
	from := " FROM " + table
	var keys []string
	switch table {
	case "clone_shingles", "vectors", "churn_enrichment", "coverage_enrichment", "release_enrichment", "blame_enrichment":
		from += " INDEXED BY " + strings.TrimSuffix(table, "_enrichment") + "_by_repo"
		keys = []string{"node_id"}
	case "constant_values":
		from += " INDEXED BY constant_values_by_file"
		keys = []string{"file_path", "node_id"}
	case "generation_contract_work":
		from += " INDEXED BY generation_contract_work_scope"
		keys = []string{"checkout_id", "token"}
	case "generation_contract_boundary_keys":
		from += " INDEXED BY contract_boundary_keys_file"
		keys = []string{"checkout_id", "file_path", "key_kind", "lookup_key"}
	default:
		keys, err = chainFoldKeys(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		if keys[0] == "repo_prefix" {
			keys = keys[1:]
		}
	}
	scope := ""
	if p.scoped {
		// The enrichment indexes are partial. Initial copies always name a
		// nonempty repository; make that explicit to SQLite's planner.
		scope = " AND repo_prefix = ? AND repo_prefix <> ''"
	}
	insert := "INSERT INTO " + table + " (" + strings.Join(columns, ", ") + ") SELECT "
	columns[gen] = "?"
	insert += strings.Join(columns, ", ") + from + " WHERE view_gen = 0" + scope
	if len(keys) == 0 { // at most one row per (generation, repository)
		p.first = insert + " LIMIT ?"
		return p, nil
	}
	p.keyCount = len(keys)
	key := strings.Join(keys, ", ")
	order := " ORDER BY " + key + " LIMIT ?"
	p.first = insert + order
	p.resume = insert + " AND (" + key + ") > (" + inPlaceholders(len(keys)) + ")" + order
	p.last = "SELECT " + key + from + " WHERE view_gen = ?" + scope + " ORDER BY " + strings.Join(keys, " DESC, ") + " DESC LIMIT 1"
	return p, nil
}

func (p *initialSidecarPage) copy(ctx context.Context, tx *sql.Tx, to int64, repo string, after []any, limit int) (int64, []any, error) {
	args := make([]any, 1, 3+len(after))
	args[0] = to
	if p.scoped {
		args = append(args, repo)
	}
	scope := args
	query := p.first
	if after != nil {
		query = p.resume
		args = append(args, after...)
	}
	result, err := tx.ExecContext(ctx, query, append(args, limit)...)
	if err != nil {
		return 0, nil, err
	}
	moved, err := result.RowsAffected()
	if err != nil || moved < int64(limit) || p.keyCount == 0 {
		return moved, nil, err
	}
	// The empty, exclusively held destination now contains a prefix of this
	// index. Its last key is a single reverse seek, not another source walk.
	last := make([]any, p.keyCount)
	targets := make([]any, p.keyCount)
	for i := range last {
		targets[i] = &last[i]
	}
	if err := tx.QueryRowContext(ctx, p.last, scope...).Scan(targets...); err != nil {
		return 0, nil, err
	}
	return moved, last, nil
}

// Read up to 64K docids at a time. The source index orders documents by
// docid but the destination ownership map is keyed by node ID. Visiting a
// window in owner order avoids dirtying the same map pages at every commit.
const initialSymbolWindow = 64 << 10

func (c initialSidecarCursor) needsSymbolWindow() bool {
	return len(c.docids) == 0 && c.operation() == "symbol_fts"
}

// Prefer the map's primary key for a dense repository spanning several
// windows. These bounded probes on the repository index never count the
// entire workspace: require more than a window of owned documents and at
// most half a window of foreign rows on either side. Membership is still
// checked per row, including when another repository writes between reads.
func denseSymbolMap(ctx context.Context, db *sql.DB, repo string, limit int) (bool, error) {
	var dense bool
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(
 SELECT 1 FROM symbol_fts_rowid INDEXED BY symbol_fts_rowid_by_repo
 WHERE view_gen=0 AND repo_prefix=?1 LIMIT 1 OFFSET ?2)
 THEN NOT EXISTS(SELECT 1 FROM symbol_fts_rowid INDEXED BY symbol_fts_rowid_by_repo
 WHERE view_gen=0 AND repo_prefix<?1 LIMIT 1 OFFSET ?3)
 AND NOT EXISTS(SELECT 1 FROM symbol_fts_rowid INDEXED BY symbol_fts_rowid_by_repo
 WHERE view_gen=0 AND repo_prefix>?1 LIMIT 1 OFFSET ?3)
 ELSE 0 END`, repo, limit, limit/2).Scan(&dense)
	return dense, err
}

// Bound the raw key range before filtering, even if an entire window is
// foreign. The continuation key is the last key examined, not the last hit.
func (c *initialSidecarCursor) loadOwnerWindow(ctx context.Context, db *sql.DB, repo string, limit int) error {
	query := `SELECT node_id, CASE WHEN repo_prefix=? THEN fts_rowid END
 FROM symbol_fts_rowid NOT INDEXED WHERE view_gen=0`
	args := []any{repo}
	if c.after != nil {
		query += " AND node_id>?"
		args = append(args, c.after[0])
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY node_id LIMIT ?", append(args, limit)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var last string
	var id sql.NullInt64
	var seen int
	ids := make([]int64, 0, limit)
	for rows.Next() {
		if err := rows.Scan(&last, &id); err != nil {
			return err
		}
		if id.Valid {
			ids = append(ids, id.Int64)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.docids, c.after = ids, nil
	if seen == limit {
		c.after = []any{last}
	}
	return nil
}

// Read a bounded range off the writer, sorting only for the scoped walk.
// A source mutation before the write invalidates the page's normal witness.
// The window is immutable: rollback must not consume any of its docids.
func (c *initialSidecarCursor) loadSymbolWindow(ctx context.Context, db *sql.DB, repo string, limit int) error {
	if c.after == nil {
		dense, err := denseSymbolMap(ctx, db, repo, limit)
		if err != nil {
			return err
		}
		c.byOwner = dense
	}
	if c.byOwner {
		return c.loadOwnerWindow(ctx, db, repo, limit)
	}
	query := `SELECT fts_rowid FROM (
 SELECT node_id,fts_rowid FROM symbol_fts_rowid INDEXED BY symbol_fts_rowid_by_repo
 WHERE view_gen=0 AND repo_prefix=?`
	args := []any{repo}
	if c.after != nil {
		query += " AND fts_rowid>?"
		args = append(args, c.after[0])
	}
	ids, err := readDocids(ctx, db, query+" ORDER BY fts_rowid LIMIT ?) ORDER BY node_id", append(args, limit)...)
	if err != nil {
		return fmt.Errorf("store_sqlite: read initial symbol window: %w", err)
	}
	c.docids, c.after = ids, nil
	if len(ids) == limit {
		// The final owner in the sorted window need not have the largest docid.
		c.after = []any{slices.Max(ids)}
	}
	return nil
}

func (c *initialSidecarCursor) copyFTSPage(ctx context.Context, tx *sql.Tx, m ftsDocidMap, to int64, repo string, limit int) (int64, error) {
	if m.fts == "symbol_fts" {
		n := min(limit, len(c.docids))
		moved, err := copyFTSDocidsTx(ctx, tx, m, to, c.docids[:n])
		c.docids = c.docids[n:]
		return moved, err
	}
	// Content can have many docids per file. Save the map key even if a
	// corresponding document is missing, before restoring source docid order.
	query := `SELECT fts_rowid FROM content_fts_rowid INDEXED BY content_fts_rowid_by_repo_file
 WHERE view_gen=0 AND repo_prefix=?`
	args := []any{repo}
	if c.after != nil {
		query += " AND (file_path,fts_rowid)>(?,?)"
		args = append(args, c.after...)
	}
	docids, err := readDocids(ctx, tx, query+" ORDER BY file_path,fts_rowid LIMIT ?", append(args, limit)...)
	if err != nil {
		return 0, err
	}
	c.after = nil
	if len(docids) == limit {
		id := docids[len(docids)-1]
		var path string
		if err := tx.QueryRowContext(ctx, "SELECT file_path FROM content_fts_rowid WHERE fts_rowid = ?", id).Scan(&path); err != nil {
			return 0, err
		}
		c.after = []any{path, id}
	}
	for ids := range slices.Chunk(docids, generationCopyFTSChunk) {
		slices.Sort(ids)
	}
	return copyFTSDocidsTx(ctx, tx, m, to, docids)
}
