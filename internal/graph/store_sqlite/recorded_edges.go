package store_sqlite

import "github.com/zzet/gortex/internal/graph"

// Compile-time assertion: *Store serves full edge rows by recording file.
var _ graph.RecordedEdgeReader = (*Store)(nil)

// recordedEdgesAtPrefix seeks edges_by_file (view_gen, file_key, kind). The
// column list is the full-row readers' own (lookupEdgeCols), scanned by the
// same cursor scanner, so a row carries what GetOutEdgesByNodeIDs returns for
// it and the structural read filter applies identically.
const recordedEdgesAtPrefix = `SELECT ` + lookupEdgeCols + ` FROM edges INDEXED BY edges_by_file WHERE file_key IN (SELECT key FROM edge_paths WHERE text IN (`

// RecordedEdgesAt returns every edge recorded in one of paths on this
// handle's generation, full rows. The empty path names the edges recorded at
// no file (a stub's module membership, say).
func (s *Store) RecordedEdgesAt(paths []string) []*graph.Edge {
	uniq := graph.UniqueRecordingPaths(paths)
	if len(uniq) == 0 {
		return nil
	}
	w := s.effectiveWithdrawn()
	var out []*graph.Edge
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		args := append(toAnyArgs(chunk), s.viewGen)
		q := recordedEdgesAtPrefix + inPlaceholders(len(chunk)) + recordedAtSuffix
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			q += ` AND ` + edgePred
			args = append(args, wArgs...)
		}
		out = append(out, s.queryEdgesSQL(q, args...)...)
	}
	return out
}
