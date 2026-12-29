package store_sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.FilteredEdgeCounter = (*Store)(nil)

// edgeCountCTEs names the asked ids by key, and the keys whose edges the filter
// hides. The returned predicate applies the filter to an edge aliased e, and
// drops the structural rows that every read drops. A read also skips an edge
// that names a text missing from the dictionary; these counts don't, but only a
// damaged store has one.
//
// A bulk load can drop the indexes that the counts name. outlineRows then runs
// the count without the hints.
//
// The set of hidden keys costs the same for every scope: 1 to 4 ms with 300 to
// 20,000 hidden nodes. A probe for each edge avoids that, but takes twice as long
// as the set from about 300 ids on.
func edgeCountCTEs(ids []string, generation int64, filter graph.OutlineEdgeFilter) (ctes string, cteArgs []any, predicate string, predicateArgs []any) {
	data, _ := json.Marshal(ids)
	ctes = `WITH asked AS MATERIALIZED (
		SELECT key, text FROM symbol_ids WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))`
	cteArgs = []any{string(data)}
	if len(filter.ExcludeNodeKinds) > 0 {
		kinds, _ := json.Marshal(filter.ExcludeNodeKinds)
		ctes += `, hidden AS MATERIALIZED (
		SELECT s.key FROM nodes AS n INDEXED BY nodes_by_kind CROSS JOIN symbol_ids AS s ON s.text = n.id
		WHERE n.view_gen = ? AND n.kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)))`
		cteArgs = append(cteArgs, generation, string(kinds))
		predicate = ` AND +e.from_key NOT IN (SELECT key FROM hidden) AND +e.to_key NOT IN (SELECT key FROM hidden)`
		filter.ExcludeNodeKinds = nil
	}
	predicate += ` AND NOT ` + structuralTargetInvalidSQL
	edgeSQL, edgeArgs := outlineEdgePredicate(filter, "", "")
	viaSQL, viaArgs := outlineViaPredicate(filter.ExcludeVia)
	return ctes, cteArgs, predicate + edgeSQL + viaSQL, append(edgeArgs, viaArgs...)
}

func (s *Store) EntryPointFanOuts(ids []string, filter graph.OutlineEdgeFilter) (map[string]int, error) {
	out := make(map[string]int)
	if len(ids) == 0 {
		return out, nil
	}
	ctes, args, predicate, predicateArgs := edgeCountCTEs(ids, s.viewGen, filter)
	// The probe for an incoming edge stops at the first one, so only the few
	// ids without any have their outgoing edges counted.
	query := ctes + `
		SELECT a.text, COUNT(*) FROM asked AS a
		CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_key = a.key AND e.view_gen = ?
		WHERE a.key IN (SELECT a.key FROM asked AS a WHERE NOT EXISTS (
			SELECT 1 FROM edges AS e INDEXED BY edges_by_to WHERE e.to_key = a.key AND e.view_gen = ?` + predicate + `))` + predicate + `
		GROUP BY a.key`
	args = append(args, s.viewGen, s.viewGen)
	args = append(args, predicateArgs...)
	args = append(args, predicateArgs...)
	err := scanOutlineQuery(s.readContext(), s.readPool(), outlineQuery{sql: query, args: args}, func(rows *sql.Rows) error {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		out[id] = n
		return nil
	})
	return out, s.endedRead(err)
}

// endedRead adds the reason why the read context ended to an error of its query,
// so a caller can tell an ended call from a failed count however the driver
// reports the interrupt.
func (s *Store) endedRead(err error) error {
	if ended := s.readContext().Err(); err != nil && ended != nil {
		return errors.Join(ended, err)
	}
	return err
}

func (s *Store) CountEdgesAmong(ids []string, filter graph.OutlineEdgeFilter) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ctes, args, predicate, predicateArgs := edgeCountCTEs(ids, s.viewGen, filter)
	// Unary + keeps the target test a lookup in the asked set, never a second
	// index seek per pair of ids.
	query := ctes + `
		SELECT COUNT(*) FROM asked AS a
		CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_key = a.key AND e.view_gen = ?
		WHERE +e.to_key IN (SELECT key FROM asked)` + predicate
	args = append(args, s.viewGen)
	args = append(args, predicateArgs...)
	total := 0
	err := scanOutlineQuery(s.readContext(), s.readPool(), outlineQuery{sql: query, args: args}, func(rows *sql.Rows) error {
		return rows.Scan(&total)
	})
	return total, s.endedRead(err)
}
