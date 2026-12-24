package store_sqlite

import (
	"context"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ReadImpactEdges visits the caller's anchors in order, and each anchor's
// adjacency in a fixed order: (kind, caller, site) for incoming rows, the
// generation index's (kind, rowid) for outgoing ones. A visibility mask may
// need another SQLite query, so the cursor closes between candidate pages.
func (s *Store) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if err := ctx.Err(); err != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, err
	}
	ids = dedupeNonEmpty(ids)
	column, index := "to_id", "edges_by_to"
	if q.Outgoing {
		column, index = "from_id", "edges_by_from"
	}
	cols, scan := edgeColsLight, s.scanEdgeLight
	if q.WithMeta {
		cols = lookupEdgeCols
		scan = func(rows interface{ Scan(...any) error }) (*graph.Edge, error) { return s.scanEdgeCursor(rows) }
	}
	// A reach scan whose candidate budget covers every physical row cannot
	// pause mid-chunk. Avoid projecting and decoding an unused cursor per row.
	resumable := q.Limit < q.ScanLimit
	if resumable && q.Outgoing {
		cols = `id, ` + cols
	}
	var afterID int64
	var afterKind graph.EdgeKind
	var after *graph.Edge
	var rest []*graph.Edge
	return q.Collect(ctx, func(remaining int, yield func(*graph.Edge) bool) (bool, error) {
		if len(ids) == 0 {
			return false, nil
		}
		yieldRest := func() (bool, error) {
			for len(rest) != 0 {
				edge := rest[0]
				rest = rest[1:]
				if !yield(edge) {
					return true, nil
				}
			}
			ids = ids[1:]
			after, rest = nil, nil
			return len(ids) != 0, nil
		}
		if rest != nil {
			return yieldRest()
		}
		chunk := ids[:min(len(ids), lookupChunkSize)]
		if !q.Outgoing {
			n := 1
			for after == nil && n < len(chunk) && chunk[n-1] < chunk[n] {
				n++
			}
			chunk = chunk[:n]
		}
		read := len(chunk)
		var sql strings.Builder
		args := make([]any, 0, len(chunk)+9)
		if !q.Outgoing {
			sql.WriteString(`SELECT ` + cols + ` FROM edges INDEXED BY ` + index + ` WHERE view_gen = ? AND ` + column + ` IN (` + inPlaceholders(len(chunk)) + `)`)
			args = append(args, s.viewGen)
			for _, id := range chunk {
				args = append(args, id)
			}
			if after != nil {
				sql.WriteString(` AND kind >= ? AND (kind, from_id, file_path, line) > (?, ?, ?, ?)`)
				args = append(args, after.Kind, after.Kind, after.From, after.FilePath, after.Line)
			}
			sql.WriteString(` ORDER BY ` + column + `, kind, from_id, file_path, line`)
			chunk = nil
		} else if afterID != 0 {
			// Resume the first bucket with two disjoint index seeks. OFFSET or
			// re-reading a larger prefix would charge the same rows repeatedly.
			prefix := `SELECT ` + cols + ` FROM edges INDEXED BY ` + index + ` WHERE view_gen = ? AND ` + column + ` = ? AND kind `
			sql.WriteString(prefix + `= ? AND id > ? UNION ALL ` + prefix + `> ?`)
			args = append(args, s.viewGen, chunk[0], afterKind, afterID, s.viewGen, chunk[0], afterKind)
			chunk = chunk[1:]
			if len(chunk) != 0 {
				sql.WriteString(` UNION ALL `)
			}
		}
		if len(chunk) != 0 {
			// CROSS JOIN keeps the small, ordered VALUES table on the outside.
			// Pin the indexed probes: an unavailable bulk-load index must not
			// silently turn the row-limited query into a table scan.
			sql.WriteString(`SELECT ` + cols + ` FROM (VALUES ` + edgeCandidatesValues(len(chunk), "(?)") + `) AS wanted CROSS JOIN edges INDEXED BY ` + index + ` ON view_gen = ? AND ` + column + ` = wanted.column1`)
			for _, id := range chunk {
				args = append(args, id)
			}
			args = append(args, s.viewGen)
		}
		sql.WriteString(` LIMIT ?`)
		rows, err := s.readPool().QueryContext(ctx, sql.String(), append(args, remaining)...)
		if err != nil {
			return false, err
		}
		var scanner rowScanner = rows
		var cursor *analysisEdgePageScanner
		if resumable && q.Outgoing {
			cursor = &analysisEdgePageScanner{rows: rows}
			scanner = cursor
		}
		if after != nil {
			rest = []*graph.Edge{}
			for rows.Next() {
				edge, scanErr := scan(scanner)
				if scanErr != nil {
					yield(nil)
					_ = rows.Close()
					return false, scanErr
				}
				rest = append(rest, edge)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return false, err
			}
			if err := rows.Close(); err != nil {
				return false, err
			}
			return yieldRest()
		}
		for rows.Next() {
			edge, scanErr := scan(scanner)
			if scanErr != nil {
				yield(nil) // even a corrupt physical row spent a slot
				_ = rows.Close()
				return false, scanErr
			}
			if !yield(edge) {
				if resumable && edge != nil {
					if q.Outgoing {
						ids = ids[slices.Index(ids, edge.From):]
						afterKind, afterID = edge.Kind, cursor.id
					} else {
						ids = ids[slices.Index(ids, edge.To):]
						after = edge
					}
				}
				// At the physical cap, proving EOF would itself cost another
				// physical row. The observed prefix is still useful.
				return true, rows.Close()
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		ids = ids[read:]
		afterID = 0
		return len(ids) != 0, rows.Close()
	})
}

// ImpactSitesInRepoContext settles out-of-prefix recording paths for a
// repository-scoped base reader. The site must exist and every node there
// must carry that repository, matching the ordinary reader's decision.
func (s *Store) ImpactSitesInRepoContext(ctx context.Context, paths []string, repo string) (map[string]bool, error) {
	local := make(map[string]bool)
	for chunk := range slices.Chunk(paths, lookupChunkSize) {
		query := `SELECT file_path FROM nodes INDEXED BY nodes_by_file WHERE file_path IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ? GROUP BY file_path HAVING MIN(repo_prefix = ?) = 1`
		rows, err := s.readPool().QueryContext(ctx, query, append(toAnyArgs(chunk), s.viewGen, repo)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				_ = rows.Close()
				return nil, err
			}
			local[path] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return local, ctx.Err()
}
