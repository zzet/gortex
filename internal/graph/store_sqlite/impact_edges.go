package store_sqlite

import (
	"context"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ReadImpactEdges visits the caller's anchors in order, and each anchor's
// adjacency in the generation index's (kind, rowid) order. A visibility mask
// may need another SQLite query, so the cursor closes between candidate pages.
func (s *Store) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if err := ctx.Err(); err != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, err
	}
	ids = dedupeNonEmpty(ids)
	column, index := "to_key", "edges_by_to"
	if q.Outgoing {
		column, index = "from_key", "edges_by_from"
	}
	read := s.newEdgeReader()
	cols, scan := edgeColsLight, read.scanLight
	if q.WithMeta {
		cols, scan = lookupEdgeCols, read.scan
	}
	// A reach scan whose candidate budget covers every physical row cannot
	// pause mid-chunk. Avoid projecting and decoding an unused cursor per row.
	resumable := q.Limit < q.ScanLimit
	if resumable {
		cols = `id, ` + cols
	}
	var afterID int64
	var afterKind graph.EdgeKind
	return q.Collect(ctx, func(remaining int, yield func(*graph.Edge) bool) (bool, error) {
		if len(ids) == 0 {
			return false, nil
		}
		chunk := ids[:min(len(ids), lookupChunkSize)]
		var sql strings.Builder
		args := make([]any, 0, len(chunk)+9)
		// Resume the first bucket with two disjoint index seeks. OFFSET or
		// re-reading a larger prefix would charge the same rows repeatedly.
		if afterID != 0 {
			prefix := `SELECT ` + cols + ` FROM edges INDEXED BY ` + index + ` WHERE view_gen = ? AND ` + column + ` = (SELECT key FROM symbol_ids WHERE text = ?) AND kind `
			sql.WriteString(read.sql(prefix + `= ? AND id > ? UNION ALL ` + prefix + `> ?`))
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
			sql.WriteString(read.sql(`SELECT `+cols+` FROM (VALUES `+edgeCandidatesValues(len(chunk), "(?)")+`) AS wanted CROSS JOIN edges INDEXED BY `+index+` ON view_gen = ? AND `+column+` = (SELECT key FROM symbol_ids WHERE text = wanted.column1)`,
				column, "wanted.column1"))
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
		if resumable {
			cursor = &analysisEdgePageScanner{rows: rows}
			scanner = cursor
		}
		for rows.Next() {
			edge, scanErr := scan(scanner)
			if scanErr != nil {
				yield(nil) // even a corrupt physical row spent a slot
				_ = rows.Close()
				return false, scanErr
			}
			if !yield(edge) {
				if cursor != nil && edge != nil {
					anchor := edge.To
					if q.Outgoing {
						anchor = edge.From
					}
					ids = ids[slices.Index(ids, anchor):]
					afterKind, afterID = edge.Kind, cursor.id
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
		ids = ids[min(len(ids), lookupChunkSize):]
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
