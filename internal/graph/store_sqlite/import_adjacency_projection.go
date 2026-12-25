package store_sqlite

import (
	"encoding/json"
	gopath "path"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
)

// importAdjacencyProjectionSQL has a hot branch and two sentinel branches. The
// hot path: edges_by_file selects only import rows for requested caller files
// and the node lookup excludes orphan/misattributed edges, matching Store
// adjacency semantics. The sentinels emit a row only when an import owned by a
// requested file has mismatched or blank edge provenance; the resolver then
// falls back to the ordinary node/adjacency path.
//
// Import edges leave the file node, whose ID is the file's path, so the
// mismatch sentinel probes edges_by_from for that one source. Probing it for
// every node of the file read the index entries of all the file's edges: for
// the 700 callers of a hub file, 80% of the pages of the whole query, and
// seconds when they were not in memory. The blank sentinel covers any source.
//
// Every branch pins its join order with CROSS JOIN (an inner join SQLite never
// reorders). Left to the planner, the mismatch sentinel once drove from
// edges_by_from on the view_gen prefix alone, every edge of the generation once
// per requested file, which on a ~900k-edge repository cost ~0.2–3 s per caller
// file.
//
// The hot branch is pinned the same way, for the same kind of reason: the
// requested paths drive, each one is an edges_by_file probe, and each import
// row's source node is a primary-key lookup on (view_gen, id). Unpinned and
// without sqlite_stat1 rows — which is the state of a store the resolver runs
// against straight after a cold direct-to-disk load — the planner read
// `source.view_gen = ?` as a selective equality and drove the branch from
// nodes_by_generation(view_gen=?), i.e. every node of the generation, with
// json_each scanned innermost. On a 629k-node store that cost ~4 s per call
// (3.7 ms pinned) and ~16 s per resolver page (#1746).
const importAdjacencyProjectionSQL = `
WITH requested(file_path) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT r.file_path, ` + qualifiedToText + `, 0 AS malformed
FROM requested AS r
CROSS JOIN edges AS e INDEXED BY edges_by_file
  ON e.file_key = (SELECT key FROM edge_paths WHERE text = r.file_path) AND e.kind = ? AND e.view_gen = ?
CROSS JOIN nodes AS source
  ON source.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND source.view_gen = e.view_gen AND source.file_path = r.file_path
UNION ALL
SELECT r.file_path, '', 1 AS malformed
FROM requested AS r
WHERE EXISTS (
    SELECT 1
    FROM edges AS e INDEXED BY edges_by_from
    CROSS JOIN nodes AS source
      ON source.id = r.file_path AND source.view_gen = e.view_gen AND source.file_path = r.file_path
    WHERE e.from_key = (SELECT key FROM symbol_ids WHERE text = r.file_path) AND e.kind = ? AND e.view_gen = ?
      AND e.file_key IS NOT (SELECT key FROM edge_paths WHERE text = r.file_path)
)
UNION ALL
SELECT source.file_path, '', 1 AS malformed
FROM edges AS e INDEXED BY edges_by_file
CROSS JOIN nodes AS source
  ON source.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND source.view_gen = e.view_gen
WHERE e.file_key = (SELECT key FROM edge_paths WHERE text = '') AND e.kind = ? AND e.view_gen = ?
  AND source.file_path IN (SELECT file_path FROM requested)`

var _ graph.ImportAdjacencyProjector = (*Store)(nil)

// ProjectImportAdjacency projects only direct import targets for a bounded
// caller-file frontier. It never decodes Node or Edge payloads. complete=false
// is an explicit request for the caller to use normal Store adjacency when a
// path or persisted import provenance is not canonical.
func (s *Store) ProjectImportAdjacency(filePaths []string) (map[string][]string, bool) {
	if len(filePaths) == 0 {
		return nil, true
	}
	if s.effectiveWithdrawn() != nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(filePaths))
	paths := make([]string, 0, len(filePaths))
	for _, path := range filePaths {
		if path == "" || path == "." {
			return nil, false
		}
		// Canonicality is judged in slash space, not OS space: a graph
		// path is a stored identity, not a filesystem path, so only a
		// structural violation (traversal, duplicate separators, a
		// trailing "/." segment) may reject the request. filepath.Clean
		// cannot make that call on Windows — it rewrites separators on
		// every stored path, and prepends ".\" to any relative path whose
		// first segment carries a colon, so a perfectly canonical
		// "repo::pkg/a.go" would be refused there and nowhere else.
		if norm := graphpath.Norm(path); gopath.Clean(norm) != norm {
			return nil, false
		}
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil, true
	}

	out := make(map[string][]string, len(paths))
	for start := 0; start < len(paths); start += lookupChunkSize {
		end := minInt(start+lookupChunkSize, len(paths))
		payload, err := json.Marshal(paths[start:end])
		if err != nil {
			return nil, false
		}
		rows, err := s.db.Query(importAdjacencyProjectionSQL,
			string(payload), string(graph.EdgeImports), s.viewGen,
			string(graph.EdgeImports), s.viewGen,
			string(graph.EdgeImports), s.viewGen)
		if err != nil {
			return nil, false
		}
		complete := true
		for rows.Next() {
			var filePath, targetID string
			var malformed int
			if err := rows.Scan(&filePath, &targetID, &malformed); err != nil {
				complete = false
				break
			}
			if malformed != 0 {
				complete = false
				break
			}
			out[filePath] = append(out[filePath], targetID)
		}
		if err := rows.Err(); err != nil {
			complete = false
		}
		_ = rows.Close()
		if !complete {
			return nil, false
		}
	}
	return out, true
}
