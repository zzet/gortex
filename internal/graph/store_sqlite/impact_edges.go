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
	if resumable {
		cols = `id, ` + cols
	}
	var afterID int64
	var afterKind graph.EdgeKind
	w := s.effectiveWithdrawn()
	var (
		edgePred string
		edgeArgs []any
	)
	chunkSize := lookupChunkSize
	if w != nil {
		edgePred, edgeArgs = w.edgeNotWithdrawnSQL("from_id", "to_id", "0")
		if avail := s.edgeIdentityVariableLimit() - 3*len(edgeArgs) - 16; avail < chunkSize {
			chunkSize = max(1, avail)
		}
	}
	return q.Collect(ctx, func(remaining int, yield func(*graph.Edge) bool) (bool, error) {
		if len(ids) == 0 {
			return false, nil
		}
		chunk := ids[:min(len(ids), chunkSize)]
		var sql strings.Builder
		args := make([]any, 0, len(chunk)+9+3*len(edgeArgs))
		// Resume the first bucket with two disjoint index seeks. OFFSET or
		// re-reading a larger prefix would charge the same rows repeatedly.
		if afterID != 0 {
			prefix := `SELECT ` + cols + ` FROM edges INDEXED BY ` + index + ` WHERE view_gen = ? AND ` + column + ` = ? AND kind `
			if w != nil {
				sql.WriteString(prefix + `= ? AND id > ? AND ` + edgePred + ` UNION ALL ` + prefix + `> ? AND ` + edgePred)
				args = append(args, s.viewGen, chunk[0], afterKind, afterID)
				args = append(args, edgeArgs...)
				args = append(args, s.viewGen, chunk[0], afterKind)
				args = append(args, edgeArgs...)
			} else {
				sql.WriteString(prefix + `= ? AND id > ? UNION ALL ` + prefix + `> ?`)
				args = append(args, s.viewGen, chunk[0], afterKind, afterID, s.viewGen, chunk[0], afterKind)
			}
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
			if w != nil {
				sql.WriteString(` WHERE ` + edgePred)
				args = append(args, edgeArgs...)
			}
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
		ids = ids[min(len(ids), chunkSize):]
		afterID = 0
		return len(ids) != 0, rows.Close()
	})
}

// ImpactSitesInRepoContext settles out-of-prefix recording paths for a
// repository-scoped base reader. The site must exist and every node there
// must carry that repository, matching the ordinary reader's decision.
func (s *Store) ImpactSitesInRepoContext(ctx context.Context, paths []string, repo string) (map[string]bool, error) {
	local := make(map[string]bool)
	w := s.effectiveWithdrawn()
	if w != nil && w.has(repo) {
		return local, ctx.Err()
	}
	var (
		notInSQL  string
		notInArgs []any
	)
	chunkSize := lookupChunkSize
	if w != nil {
		notInSQL, notInArgs = w.notInSQL("repo_prefix")
		if avail := s.edgeIdentityVariableLimit() - len(notInArgs) - 8; avail < chunkSize {
			chunkSize = max(1, avail)
		}
	}
	for chunk := range slices.Chunk(paths, chunkSize) {
		query := `SELECT file_path FROM nodes INDEXED BY nodes_by_file WHERE file_path IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		args := append(toAnyArgs(chunk), s.viewGen)
		if w != nil {
			query += ` AND ` + notInSQL
			args = append(args, notInArgs...)
		}
		query += ` GROUP BY file_path HAVING MIN(repo_prefix = ?) = 1`
		args = append(args, repo)
		rows, err := s.readPool().QueryContext(ctx, query, args...)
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
