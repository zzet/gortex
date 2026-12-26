package store_sqlite

import (
	"context"
	"database/sql"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.InEdgePageReader = (*Store)(nil)

// inEdgesPageSQL reads edges of one kind in the order of edges_by_to, whose
// entries of a kind are in edge id order, so a page costs its own rows however
// long the list is. Its parameters are the target, the generation, the kind, the
// id to start behind and the limit. inEdgesNextKindSQL finds the kind that
// follows: one statement over both would read a cursor's kind from its start.
const inEdgesPageSQL = `SELECT id, ` + lookupEdgeCols + ` FROM edges` + edgesByToHint +
	` WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND view_gen = ? AND kind = ? AND id > ? ORDER BY id LIMIT ?`

const inEdgesNextKindSQL = `SELECT MIN(kind) FROM edges` + edgesByToHint +
	` WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND view_gen = ? AND kind > ?`

// InEdgesPage implements graph.InEdgePageReader.
func (s *Store) InEdgesPage(nodeID string, after graph.InEdgeCursor, limit int) ([]*graph.Edge, graph.InEdgeCursor, bool, error) {
	if nodeID == "" || limit <= 0 {
		return nil, after, false, nil
	}
	var out []*graph.Edge
	for read := 0; read < limit; {
		count, err := s.inEdgesOfKind(nodeID, &after, limit-read, &out)
		if err != nil {
			panicOnFatal(err)
			return out, after, true, err
		}
		read += count
		if read >= limit {
			break
		}
		next, err := readIndexed(inEdgesNextKindSQL, func(query string) (kind sql.NullString, err error) {
			err = s.db.QueryRow(query, nodeID, s.viewGen, string(after.Kind)).Scan(&kind)
			return kind, err
		})
		if err != nil {
			panicOnFatal(err)
			return out, after, true, err
		}
		if !next.Valid {
			return out, after, false, nil
		}
		after = graph.InEdgeCursor{Kind: graph.EdgeKind(next.String)}
	}
	return out, after, true, nil
}

// restubbedSQL keeps the edges whose metadata names the restub stash. It tests
// the stored bytes, so the metadata of the other edges is not decoded.
const restubbedSQL = ` AND meta IS NOT NULL AND instr(CAST(meta AS BLOB), ?) > 0 LIMIT ?`

// RestubbedInEdges implements graph.InEdgePageReader.
func (s *Store) RestubbedInEdges(nodeIDs []string, limit int) ([]*graph.Edge, error) {
	var out []*graph.Edge
	for ids := range slices.Chunk(dedupeNonEmpty(nodeIDs), lookupChunkSize) {
		if len(out) >= limit {
			break
		}
		read := s.newEdgeReader()
		rows, err := queryEdgesOf(context.Background(), s.db, read, lookupEdgeCols, edgesOfTarget, ids, restubbedSQL,
			s.viewGen, []byte(graph.RestubStashMetaKey), limit-len(out))
		var edges []*graph.Edge
		if err == nil {
			edges, err = read.all(rows)
		}
		if err != nil {
			panicOnFatal(err)
			return out, err
		}
		for _, edge := range edges {
			if graph.HasRestubProvenance(edge) {
				out = append(out, edge)
			}
		}
	}
	return out, nil
}

// inEdgesOfKind appends the edges of the cursor's kind behind the cursor to out,
// moves the cursor to the last one, and returns how many rows it read.
func (s *Store) inEdgesOfKind(nodeID string, after *graph.InEdgeCursor, limit int, out *[]*graph.Edge) (int, error) {
	if after.Kind == "" {
		return 0, nil
	}
	read := s.newEdgeReader()
	rows, err := readIndexed(read.sql(inEdgesPageSQL), func(query string) (*sql.Rows, error) {
		return s.db.Query(query, nodeID, s.viewGen, string(after.Kind), after.Row, limit)
	})
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	row, count := analysisEdgePageScanner{rows: rows, id: after.Row}, 0
	for rows.Next() {
		edge, err := read.scan(&row)
		if err != nil {
			return count, err
		}
		count++
		after.Row = row.id
		if edge != nil {
			*out = append(*out, edge)
		}
	}
	return count, rows.Err()
}
