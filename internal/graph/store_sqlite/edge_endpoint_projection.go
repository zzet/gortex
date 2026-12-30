package store_sqlite

import (
	"database/sql"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertion: *Store serves the endpoint-only projections.
var _ graph.EdgeEndpointReader = (*Store)(nil)

// The endpoint projections answer the questions an affected-closure walk asks
// of the layer below — which names does this file already account for, and
// does this source have adjacency in a file the generation does not claim —
// without decoding the full rows the generic readers return. Each statement is
// the full-row reader's statement with a narrower column list, so it reads
// exactly the rows the full-row reader would on the same handle.

const edgeEndpointCols = `SELECT ` + edgeFromText + `, ` + edgeToText + `, kind, ` + edgeFileText + ` FROM edges`

// edgeEndpointsRecordedAtPrefix seeks edges_by_file (view_gen, file_key, kind),
// so a file's rows in other generations are never visited. The index is named
// because the logical edge key holds every column read here, and the planner may
// prefer walking it for the whole generation. recordedAtSuffix closes this and the
// full-row form.
const edgeEndpointsRecordedAtPrefix = edgeEndpointCols + ` INDEXED BY edges_by_file WHERE file_key IN (SELECT key FROM edge_paths WHERE text IN (`
const recordedAtSuffix = `)) AND view_gen = ?`

// edgeEndpointsFromPrefix seeks edges_by_from (view_gen, from_key, kind); with a
// kind list the whole predicate is served by the index key.
const edgeEndpointsFromPrefix = edgeEndpointCols + ` WHERE view_gen = ? AND from_key IN `

// nodeNamesByIDsPrefix probes the (view_gen, id) primary key.
const nodeNamesByIDsPrefix = `SELECT id, name FROM ` + nodesByIDSource + ` WHERE id IN (`

// structuralTargetInvalidSQL is graph.StructuralEdgeTargetInvalid spelled in
// SQL, so a projection that never materialises the target (OutEdgePathsFrom)
// still drops exactly the rows the full-row scanners drop. The kind list is
// built from the same constants; TestOutEdgePathsFromAppliesTheStructuralReadFilter
// pins the two spellings together. It reads the edge as e.
var structuralTargetInvalidSQL = `(e.kind IN ('` + strings.Join([]string{
	string(graph.EdgeImplements), string(graph.EdgeExtends), string(graph.EdgeOverrides),
	string(graph.EdgeInstantiates), string(graph.EdgeMemberOf),
}, `','`) + `') AND EXISTS (SELECT 1 FROM symbol_ids WHERE key = e.to_key AND (instr(text, '#param:') > 0 OR instr(text, '#local:') > 0)))`

var visibleEdgeSourcesSQL = `SELECT names.text, grouped.n FROM (
 SELECT e.from_key, COUNT(*) n
 FROM edges e INDEXED BY edges_by_from_line_kind
 CROSS JOIN symbol_ids t ON t.key=e.to_key
 CROSS JOIN edge_paths p ON p.key=e.file_key
 WHERE e.view_gen=? AND NOT ` + structuralTargetInvalidSQL + ` GROUP BY e.from_key
 ) grouped CROSS JOIN symbol_ids names ON names.key=grouped.from_key`

// VisitVisibleEdgeSources visits each distinct source once and returns the
// number of edges the full reader would expose. Group in adjacency order
// before decoding source IDs. Both other dictionary entries must exist even
// though the caller doesn't need their text.
func (s *Store) VisitVisibleEdgeSources(visit func(string)) (int, error) {
	rows, err := s.db.QueryContext(s.scanContext(), visibleEdgeSourcesSQL, s.viewGen)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		var source string
		var n int
		if err := rows.Scan(&source, &n); err != nil {
			return 0, err
		}
		visit(source)
		count += n
	}
	return count, rows.Err()
}

// outEdgePathsFromPrefix returns each source's distinct recording files. The
// seek is edges_by_from (view_gen, from_key); the file and the target come from
// the row. DISTINCT keeps a hub source's thousands of edges in one file to one
// row on the wire.
func outEdgePathsFromSQL(sources int) string {
	return `SELECT ` + edgeFromText + `, ` + edgeFileText + ` FROM (
SELECT DISTINCT e.from_key, e.file_key FROM edges AS e WHERE e.view_gen = ? AND NOT ` + structuralTargetInvalidSQL + `
AND e.from_key IN ` + symbolKeysSQL(sources) + `)`
}

// EdgeEndpointsRecordedAt returns the endpoints of every edge recorded in one
// of paths on this handle's generation. It reads the rows
// GetOutEdgesByNodeIDs and GetInEdgesByNodeIDs return for the files' own
// symbols when filtered to FilePath ∈ paths, and additionally any edge
// recorded there whose endpoints both live elsewhere.
func (s *Store) EdgeEndpointsRecordedAt(paths []string) []graph.EdgeEndpointRow {
	uniq := dedupeNonEmpty(paths)
	if len(uniq) == 0 {
		return nil
	}
	var out []graph.EdgeEndpointRow
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		args := append(toAnyArgs(chunk), s.viewGen)
		q := edgeEndpointsRecordedAtPrefix + inPlaceholders(len(chunk)) + recordedAtSuffix
		out = s.appendEdgeEndpoints(out, q, args...)
	}
	return out
}

// EdgeEndpointsFrom returns the endpoints of the out-edges of ids on this
// handle's generation, restricted to kinds when kinds holds any non-empty
// kind. A kinds list of only empty kinds matches nothing.
func (s *Store) EdgeEndpointsFrom(ids []string, kinds []graph.EdgeKind) []graph.EdgeEndpointRow {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	_, kindArgs := aggDedupeEdgeKinds(kinds)
	if len(kinds) > 0 && len(kindArgs) == 0 {
		return nil
	}
	var out []graph.EdgeEndpointRow
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := edgeEndpointsFromPrefix + symbolKeysSQL(len(chunk))
		args := make([]any, 0, 1+len(chunk)+len(kindArgs))
		args = append(args, s.viewGen)
		args = append(args, toAnyArgs(chunk)...)
		if len(kindArgs) > 0 {
			q += ` AND kind IN (` + inPlaceholders(len(kindArgs)) + `)`
			args = append(args, kindArgs...)
		}
		out = s.appendEdgeEndpoints(out, q, args...)
	}
	return out
}

// NodeNamesByIDs returns id -> name for every requested id this handle's
// generation carries. A node with an empty name is present with "".
func (s *Store) NodeNamesByIDs(ids []string) map[string]string {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	out := make(map[string]string, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := nodeNamesByIDsPrefix + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		rows, err := s.db.Query(q, append(toAnyArgs(chunk), s.viewGen)...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			out[id] = name
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			panicOnFatal(err)
			return out
		}
	}
	return out
}

// OutEdgePathsFrom returns, per source id, the sorted distinct files its
// out-edges on this handle's generation are recorded in. It is the
// GetOutEdgesByNodeIDs row set reduced to (From, FilePath).
func (s *Store) OutEdgePathsFrom(ids []string) map[string][]string {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := outEdgePathsFromSQL(len(chunk))
		args := make([]any, 0, 1+len(chunk))
		args = append(args, s.viewGen)
		args = append(args, toAnyArgs(chunk)...)
		rows, err := s.db.Query(q, args...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var from, path string
			if err := rows.Scan(&from, &path); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			out[from] = append(out[from], path)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			panicOnFatal(err)
			return out
		}
	}
	for from := range out {
		sort.Strings(out[from])
	}
	return out
}

// appendEdgeEndpoints runs one endpoint projection and applies the same
// structural read filter the full-row scanners apply.
func (s *Store) appendEdgeEndpoints(out []graph.EdgeEndpointRow, q string, args ...any) []graph.EdgeEndpointRow {
	rows, err := readIndexed(q, func(q string) (*sql.Rows, error) { return s.db.Query(q, args...) })
	if err != nil {
		panicOnFatal(err)
		return out
	}
	return s.appendEdgeEndpointRows(out, rows)
}

// appendEdgeEndpointRows scans an endpoint projection's rows and closes them.
func (s *Store) appendEdgeEndpointRows(out []graph.EdgeEndpointRow, rows *sql.Rows) []graph.EdgeEndpointRow {
	defer rows.Close()
	for rows.Next() {
		var e graph.EdgeEndpointRow
		var kind string
		if err := rows.Scan(&e.From, &e.To, &kind, &e.FilePath); err != nil {
			panicOnFatal(err)
			return out
		}
		e.Kind = graph.EdgeKind(kind)
		if graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
			s.noteStructuralReadDrop(graph.StructuralPathSQLiteLightRead, &graph.Edge{
				From: e.From, To: e.To, Kind: e.Kind, FilePath: e.FilePath,
			})
			continue
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	return out
}
