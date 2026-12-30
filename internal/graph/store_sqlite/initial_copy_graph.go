package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// A page of source names can have arbitrarily many links. Keep only the
// dictionary keys still to visit and the last edge of a split adjacency.
// Keys are sorted once, before publication to the caller; consuming a page
// only reslices them, so rolling back a transaction also rolls back the walk.
type initialGraphCursor struct {
	phase                  initialGraphPhase
	after                  string
	started                bool
	sources                []int64
	split                  int64
	visited                int64
	nodeInsert, edgeInsert string
}

type initialGraphPhase int

const (
	initialOwnedNodes initialGraphPhase = iota
	initialOwnedEdges
	initialSourceless
	initialSharedRoots
	initialRootEdges
	initialSharedTargets
)

func (c initialGraphCursor) operation() string {
	switch c.phase {
	case initialOwnedNodes:
		return "nodes"
	case initialOwnedEdges:
		return "edges"
	case initialSourceless:
		return "sourceless edges"
	case initialSharedRoots:
		return "shared roots"
	case initialSharedTargets:
		if len(c.sources) == 0 {
			return "shared nodes"
		}
	}
	return "shared edges"
}

func (c initialGraphCursor) step(ctx context.Context, tx *sql.Tx, to int64, repo string, limit int) (next initialGraphCursor, moved GenerationCopyCounts, done bool, err error) {
	if c.nodeInsert == "" {
		c.nodeInsert, err = generationCopyInsert(ctx, tx, "nodes", "n")
		if err != nil {
			return c, moved, false, err
		}
		c.edgeInsert, err = generationCopyInsert(ctx, tx, "edges", "e")
		if err != nil {
			return c, moved, false, err
		}
	}
	if c.phase == initialOwnedNodes {
		moved.Nodes, err = c.copyNodes(ctx, tx, to, repo, limit)
		moved.Rows = moved.Nodes
		return c, moved, false, err
	}
	if c.phase == initialOwnedEdges {
		moved.Rows, err = c.copyOwnedLinks(ctx, tx, to, limit)
		moved.Edges = moved.Rows
		return c, moved, false, err
	}
	if len(c.sources) == 0 {
		if c.phase == initialSharedTargets {
			moved.Rows, done, err = c.copyTargets(ctx, tx, to, limit)
			return c, moved, done, err
		}
		if c.phase == initialSharedRoots && !c.started {
			// Only links discovered after this point need the recursive walk.
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(id),0) FROM edges INDEXED BY edges_by_generation WHERE view_gen=?`, to).Scan(&c.visited); err != nil {
				return c, moved, false, err
			}
		}
		if err = c.readSources(ctx, tx, to, repo, limit); err != nil || len(c.sources) == 0 {
			return c, moved, false, err
		}
		if c.phase == initialSharedRoots {
			moved.Rows, err = c.copyReferencedRoots(ctx, tx, to)
			return c, moved, false, err
		}
	}
	moved.Rows, err = c.copyLinks(ctx, tx, to, repo, limit)
	return c, moved, false, err
}

func (c *initialGraphCursor) lowerBound() string {
	if c.started {
		return " > "
	}
	return " >= "
}

func (c *initialGraphCursor) advance() {
	c.phase++
	c.after, c.started = "", false
}

func (c *initialGraphCursor) copyNodes(ctx context.Context, tx *sql.Tx, to int64, repo string, limit int) (int64, error) {
	result, err := tx.ExecContext(ctx, c.nodeInsert+`
 FROM nodes n INDEXED BY nodes_by_repo
 WHERE n.repo_prefix = ?2 AND n.view_gen = 0 AND n.id`+c.lowerBound()+`?3
 ORDER BY n.id LIMIT ?4`, to, repo, c.after, limit)
	noteTableRows("nodes", result, err)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count < int64(limit) {
		c.advance()
	} else {
		// The destination contains just the prefix we have visited. One
		// reverse index seek replaces RETURNING and scanning every node ID.
		err = tx.QueryRowContext(ctx, `SELECT id FROM nodes INDEXED BY nodes_by_repo
 WHERE repo_prefix=? AND view_gen=? ORDER BY id DESC LIMIT 1`, repo, to).Scan(&c.after)
		c.started = true
	}
	return count, err
}

// Group adjacent node IDs before sorting by dictionary key. Whole-repo
// key order scatters target and file index writes; tying the group size to
// the edge budget repeatedly revisits the source indexes after short pages.
const initialSourceWindow = 6 << 10

func (c *initialGraphCursor) needsSourceWindow() bool {
	return len(c.sources) == 0 && (c.phase == initialOwnedEdges || c.phase == initialSourceless)
}

// Read outside the writer. Isolated nodes need not have dictionary keys;
// advance past those windows as well, closing each read before the next.
func (c *initialGraphCursor) prepareSourceWindow(ctx context.Context, db *sql.DB, repo string, limit int) error {
	for c.needsSourceWindow() {
		if err := c.readSources(ctx, db, 0, repo, limit); err != nil {
			return err
		}
	}
	return nil
}

// Page the driving index before filtering. Even a repository full of
// isolated nodes or dictionary entries with no eligible links yields.
func (c *initialGraphCursor) readSources(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, to int64, repo string, limit int) error {
	var rows *sql.Rows
	var err error
	if c.phase == initialSourceless {
		if !c.started {
			c.after = repo + "/"
		}
		rows, err = q.QueryContext(ctx, `
 SELECT s.text, CASE WHEN NOT EXISTS (SELECT 1 FROM nodes n WHERE n.view_gen = 0 AND n.id = s.text) THEN s.key END
 FROM symbol_ids s WHERE s.text`+c.lowerBound()+`? AND s.text < ? ORDER BY s.text LIMIT ?`, c.after, repo+"0", limit)
	} else {
		gen, owner := int64(0), repo
		if c.phase == initialSharedRoots || c.phase == initialRootEdges {
			owner = ""
		}
		if c.phase == initialRootEdges {
			gen = to
		}
		rows, err = q.QueryContext(ctx, `
 SELECT n.id, (SELECT key FROM symbol_ids WHERE text = n.id)
 FROM nodes n INDEXED BY nodes_by_repo
 WHERE n.repo_prefix = ? AND n.view_gen = ? AND n.id`+c.lowerBound()+`? ORDER BY n.id LIMIT ?`, owner, gen, c.after, limit)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	var key sql.NullInt64
	for rows.Next() {
		if err := rows.Scan(&c.after, &key); err != nil {
			return err
		}
		if key.Valid {
			c.sources = append(c.sources, key.Int64)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 0 {
		c.advance()
	} else {
		c.started = true
		slices.Sort(c.sources)
	}
	return nil
}

// The full logical key, not just line or kind, must be seekable: a single
// call site may have thousands of targets. On a split, finish just that
// source by tuple seek before resuming the batch of complete sources.
const (
	initialEdgePageFrom = ` FROM edges e INDEXED BY edges_by_from_line_kind
 WHERE e.view_gen = 0 AND e.from_key IN (SELECT value FROM json_each(?))
 ORDER BY e.from_key, e.line, e.kind, e.to_key, e.file_key LIMIT ?`
	initialEdgeTailFrom = ` FROM edges e INDEXED BY edges_by_from_line_kind
 WHERE e.view_gen = 0 AND e.from_key = ? AND (e.line, e.kind, e.to_key, e.file_key) >
 (SELECT line, kind, to_key, file_key FROM edges WHERE id = ?)
 ORDER BY e.line, e.kind, e.to_key, e.file_key LIMIT ?`
	initialEdgePageSQL = `SELECT e.id, e.from_key` + initialEdgePageFrom
	initialEdgeTailSQL = `SELECT e.id, e.from_key` + initialEdgeTailFrom
)

// Every link of an owned source belongs in the destination. Keep the
// selection and insertion together in SQLite: only a full page needs a
// cursor, and its last inserted edge carries the exact seek tuple.
func (c *initialGraphCursor) copyOwnedLinks(ctx context.Context, tx *sql.Tx, to int64, limit int) (int64, error) {
	var result sql.Result
	var err error
	n := min(len(c.sources), limit)
	if c.split != 0 {
		n = 1
		result, err = tx.ExecContext(ctx, c.edgeInsert+initialEdgeTailFrom, to, c.sources[0], c.split, limit)
	} else {
		var keys []byte
		keys, err = json.Marshal(c.sources[:n])
		if err != nil {
			return 0, err
		}
		result, err = tx.ExecContext(ctx, c.edgeInsert+initialEdgePageFrom, to, string(keys), limit)
	}
	noteTableRows("edges", result, err)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	c.split = 0
	if count == int64(limit) {
		var from int64
		c.split, err = result.LastInsertId()
		if err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT from_key FROM edges WHERE view_gen=? AND id=?`, to, c.split).Scan(&from); err != nil {
			return 0, err
		}
		n, _ = slices.BinarySearch(c.sources[:n], from)
	}
	c.sources = c.sources[n:]
	return count, nil
}

func (c *initialGraphCursor) edgeIDs(ctx context.Context, tx *sql.Tx, limit int) ([]int64, error) {
	var rows *sql.Rows
	var err error
	n := min(len(c.sources), limit)
	if c.split != 0 {
		n = 1
		rows, err = tx.QueryContext(ctx, initialEdgeTailSQL, c.sources[0], c.split, limit+1)
	} else {
		var keys []byte
		keys, err = json.Marshal(c.sources[:n])
		if err != nil {
			return nil, err
		}
		rows, err = tx.QueryContext(ctx, initialEdgePageSQL, string(keys), limit+1)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]int64, 0, limit)
	var last int64
	c.split = 0
	for rows.Next() {
		var id, source int64
		if err := rows.Scan(&id, &source); err != nil {
			return nil, err
		}
		if len(ids) == limit {
			n, _ = slices.BinarySearch(c.sources[:n], source)
			if last == source {
				c.split = ids[len(ids)-1]
			}
			break
		}
		ids = append(ids, id)
		last = source
	}
	if n == len(c.sources) {
		c.sources = nil
	} else {
		c.sources = c.sources[n:]
	}
	return ids, rows.Err()
}

const initialLinkInRepo = `EXISTS (
 SELECT 1 FROM edge_paths p CROSS JOIN nodes f ON f.id = p.text AND f.view_gen = ?2
 WHERE p.key = e.file_key AND f.repo_prefix = ?3)`

func (c *initialGraphCursor) copyLinks(ctx context.Context, tx *sql.Tx, to int64, repo string, limit int) (int64, error) {
	ids, err := c.edgeIDs(ctx, tx, limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	page, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	const links = ` FROM json_each(?4) page CROSS JOIN edges e ON e.id = page.value AND e.view_gen = ?2`
	const source = ` CROSS JOIN symbol_ids s ON s.key = e.from_key`
	var query string
	table := "edges"
	switch c.phase {
	case initialSourceless:
		query = c.edgeInsert + links + source + ` WHERE (s.text >= ?3 || '/` + graph.UnresolvedMarker + `' AND s.text < ?3 || '/unresolved:;') OR ` + initialLinkInRepo
	case initialSharedRoots:
		// A link recorded in a repository file also seeds its shared source.
		table = "nodes"
		query = c.nodeInsert + links + source + `
 CROSS JOIN nodes n ON n.id = s.text AND n.view_gen = ?2 WHERE ` + initialLinkInRepo + `
 ON CONFLICT(view_gen, id) DO NOTHING`
	case initialRootEdges, initialSharedTargets:
		query = c.edgeInsert + links + source + ` CROSS JOIN nodes o ON o.id = s.text AND o.view_gen = ?1 WHERE ` + generationCopySharedLinkSQL
	}
	result, err := tx.ExecContext(ctx, query, to, baseViewGeneration, repo, string(page))
	noteTableRows(table, result, err)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// The graph phase already walks every shared source looking for links
// recorded in this repository. Probe its incoming index at the same time,
// rather than scanning every copied edge again to find shared targets.
func (c *initialGraphCursor) copyReferencedRoots(ctx context.Context, tx *sql.Tx, to int64) (int64, error) {
	keys, err := json.Marshal(c.sources)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, c.nodeInsert+`
 FROM json_each(?2) k CROSS JOIN symbol_ids s ON s.key=k.value
 CROSS JOIN nodes n ON n.view_gen=0 AND n.id=s.text
 WHERE EXISTS (SELECT 1 FROM edges e INDEXED BY edges_by_to
   WHERE e.view_gen=?1 AND e.to_key=k.value)`, to, string(keys))
	noteTableRows("nodes", result, err)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Destination edges are an append-only work queue. After the root links,
// each page discovers only as-yet unseen shared targets; their outgoing
// links append more work. The node primary key breaks cycles. Drain the
// current frontier before reading another page; no scratch tables survive
// cancellation and even a deep chain needs no recursive writer statement.
func (c *initialGraphCursor) copyTargets(ctx context.Context, tx *sql.Tx, to int64, limit int) (int64, bool, error) {
	var end sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(id) FROM (
 SELECT id FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? ORDER BY id LIMIT ?
 )`, to, c.visited, limit).Scan(&end); err != nil || !end.Valid {
		return 0, err == nil, err
	}
	rows, err := tx.QueryContext(ctx, c.nodeInsert+`
 FROM edges e INDEXED BY edges_by_generation
 CROSS JOIN symbol_ids s ON s.key = e.to_key
 CROSS JOIN nodes n ON n.id = s.text AND n.view_gen = 0
 WHERE e.view_gen = ?1 AND e.id > ?2 AND e.id <= ?3 AND n.repo_prefix = ''
 ON CONFLICT(view_gen, id) DO NOTHING
 RETURNING (SELECT key FROM symbol_ids WHERE text = nodes.id)`, to, c.visited, end.Int64)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return 0, false, err
		}
		c.sources = append(c.sources, key)
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	c.visited = end.Int64
	slices.Sort(c.sources)
	count := int64(len(c.sources))
	nodeRowsWritten.Add(count)
	return count, false, nil
}
