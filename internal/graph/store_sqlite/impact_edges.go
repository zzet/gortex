package store_sqlite

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ReadImpactEdges spends both budgets on incoming anchors in ascending ID
// order, and on outgoing anchors in the caller's order. Incoming rows of one
// anchor come back in (kind, caller, file, line) order, and an anchor that a
// limit cuts keeps the first of them. That anchor is read twice, and Scanned
// counts its second read in place of the first. Outgoing rows keep the generation index's
// (kind, rowid) order. A visibility mask may need another SQLite query, so the
// cursor closes between candidate pages.
func (s *Store) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if err := ctx.Err(); err != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, err
	}
	ids = dedupeNonEmpty(ids)
	column, index := "to_key", "edges_by_to"
	if q.Outgoing {
		column, index = "from_key", "edges_by_from"
	} else {
		slices.Sort(ids)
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
	w := s.effectiveWithdrawn()
	var (
		edgePred string
		edgeArgs []any
	)
	chunkSize := lookupChunkSize
	if w != nil {
		edgePred, edgeArgs = w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		if avail := s.readVariableLimit() - 3*len(edgeArgs) - 16; avail < chunkSize {
			chunkSize = max(1, avail)
		}
	}
	var spans []impactAnchorSpan
	var yielded, lastValid int
	batch, err := q.Collect(ctx, func(remaining int, yield func(*graph.Edge) bool) (bool, error) {
		if len(ids) == 0 {
			return false, nil
		}
		chunk := ids[:min(len(ids), chunkSize)]
		var sql strings.Builder
		args := make([]any, 0, len(chunk)+9+3*len(edgeArgs))
		// Resume the first bucket with two disjoint index seeks. OFFSET or
		// re-reading a larger prefix would charge the same rows repeatedly.
		if afterID != 0 {
			prefix := `SELECT ` + cols + ` FROM edges INDEXED BY ` + index + ` WHERE view_gen = ? AND ` + column + ` = (SELECT key FROM symbol_ids WHERE text = ?) AND kind `
			if w != nil {
				sql.WriteString(read.sql(prefix + `= ? AND id > ? AND ` + edgePred + ` UNION ALL ` + prefix + `> ? AND ` + edgePred))
				args = append(args, s.viewGen, chunk[0], afterKind, afterID)
				args = append(args, edgeArgs...)
				args = append(args, s.viewGen, chunk[0], afterKind)
				args = append(args, edgeArgs...)
			} else {
				sql.WriteString(read.sql(prefix + `= ? AND id > ? UNION ALL ` + prefix + `> ?`))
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
			sql.WriteString(read.sql(`SELECT `+cols+` FROM (VALUES `+edgeCandidatesValues(len(chunk), "(?)")+`) AS wanted CROSS JOIN edges INDEXED BY `+index+` ON view_gen = ? AND `+column+` = (SELECT key FROM symbol_ids WHERE text = wanted.column1)`,
				column, "wanted.column1"))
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
			yielded++
			if !q.Outgoing && edge != nil {
				if len(spans) == 0 || spans[len(spans)-1].id != edge.To {
					spans = append(spans, impactAnchorSpan{id: edge.To, start: lastValid})
				}
				if q.Accept == nil || q.Accept(edge.Kind) {
					spans[len(spans)-1].accepted++
				}
				lastValid = yielded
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
	if err != nil || q.Outgoing {
		return batch, err
	}
	admitted, cut := 0, ""
	for id, edges := range batch.Rows {
		slices.SortFunc(edges, func(a, b *graph.Edge) int {
			if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
				return c
			}
			if c := strings.Compare(a.From, b.From); c != 0 {
				return c
			}
			return cmp.Or(cmp.Compare(a.FilePath, b.FilePath), cmp.Compare(a.Line, b.Line))
		})
		admitted, cut = admitted+len(edges), max(cut, id)
	}
	if !batch.Truncated || len(spans) == 0 {
		return batch, nil
	}
	at := len(spans) - 1
	if admitted == q.Limit {
		at, _ = slices.BinarySearchFunc(spans, cut, func(span impactAnchorSpan, id string) int {
			return strings.Compare(span.id, id)
		})
	}
	span := spans[at]
	cut = span.id
	if at < len(spans)-1 && span.accepted == len(batch.Rows[cut]) {
		// A later anchor was cut before its first row; this one is complete.
		return batch, nil
	}
	again := q
	again.Limit -= admitted - len(batch.Rows[cut])
	again.ScanLimit -= span.start
	if again.Limit < 1 {
		return batch, nil
	}
	ordered, err := s.readOrderedImpactAnchor(ctx, cut, again)
	if len(ordered.Rows[cut]) == 0 {
		delete(batch.Rows, cut)
	} else {
		if batch.Rows == nil {
			batch.Rows = make(map[string][]*graph.Edge)
		}
		batch.Rows[cut] = ordered.Rows[cut]
	}
	batch.Scanned = span.start + ordered.Scanned
	return batch, err
}

type impactAnchorSpan struct {
	id              string
	start, accepted int
}

func (s *Store) readOrderedImpactAnchor(ctx context.Context, id string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	const from = `(SELECT text FROM symbol_ids WHERE key = from_key)`
	const file = `(SELECT text FROM edge_paths WHERE key = file_key)`
	read := s.newEdgeReader()
	cols, scan := edgeColsLight, read.scanLight
	if q.WithMeta {
		cols, scan = lookupEdgeCols, read.scan
	}
	var after, last *graph.Edge
	var rest []*graph.Edge
	firstPage := q.Limit + 1
	if graph.StructuralEdgeTargetInvalid(graph.EdgeImplements, id) {
		firstPage = q.ScanLimit
	}
	var (
		edgePred string
		edgeArgs []any
	)
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, edgeArgs = w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
	}
	return q.Collect(ctx, func(remaining int, yield func(*graph.Edge) bool) (bool, error) {
		if rest == nil {
			query := read.sql(`SELECT ` + cols + ` FROM edges INDEXED BY edges_by_to WHERE view_gen = ? AND to_key = (SELECT key FROM symbol_ids WHERE text = ?)`)
			args := []any{s.viewGen, id}
			if edgePred != "" {
				query += ` AND ` + edgePred
				args = append(args, edgeArgs...)
			}
			page, seen := remaining, 0
			if after == nil {
				page = min(remaining, firstPage)
			} else {
				query += ` AND kind >= ? AND (kind, ` + from + `, ` + file + `, line) > (?, ?, ?, ?)`
				args = append(args, after.Kind, after.Kind, after.From, after.FilePath, after.Line)
			}
			rows, err := s.readPool().QueryContext(ctx, query+` ORDER BY kind, `+from+`, `+file+`, line LIMIT ?`, append(args, page)...)
			if err != nil {
				return false, err
			}
			defer func() { _ = rows.Close() }()
			if after != nil {
				rest = []*graph.Edge{}
			}
			for rows.Next() {
				edge, err := scan(rows)
				if err != nil {
					yield(nil)
					return false, err
				}
				if rest != nil {
					rest = append(rest, edge)
					continue
				}
				if edge != nil {
					last = edge
				}
				if !yield(edge) {
					after = last
					return true, rows.Close()
				}
				if seen++; seen == page && page < remaining {
					after = last
					if after == nil {
						firstPage = q.ScanLimit
					}
					return true, rows.Close()
				}
			}
			if err := rows.Err(); err != nil || rest == nil {
				return false, err
			}
		}
		for len(rest) != 0 {
			edge := rest[0]
			rest = rest[1:]
			if !yield(edge) {
				return true, nil
			}
		}
		return false, nil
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
		if avail := s.readVariableLimit() - len(notInArgs) - 8; avail < chunkSize {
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
