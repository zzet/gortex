package store_sqlite

import "github.com/zzet/gortex/internal/graph"

// Compile-time assertion: *Store serves full edge rows by recording file.
var _ graph.RecordedEdgeReader = (*Store)(nil)

// recordedEdgesAtPrefix reaches the rows through edges_by_file (file_path,
// kind), with the generation as a residual filter; the `+` keeps the planner
// from preferring the generation index, as in edgeEndpointsRecordedAt. The
// column list is the full-row readers' own (lookupEdgeCols), scanned by the
// same cursor scanner, so a row carries what GetOutEdgesByNodeIDs returns for
// it and the structural read filter applies identically.
const recordedEdgesAtPrefix = `SELECT ` + lookupEdgeCols + ` FROM edges WHERE file_path IN (`
const recordedEdgesAtSuffix = `) AND +view_gen = ?`

// recordedEdgesAtPinnedPrefix is the same read through
// edges_by_file_generation once it exists (see
// edgeEndpointsRecordedAtPinnedPrefix).
const recordedEdgesAtPinnedPrefix = `SELECT ` + lookupEdgeCols + ` FROM edges INDEXED BY ` + edgesByFileGenerationIndexName + ` WHERE file_path IN (`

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
		if w == nil {
			if rows, ok := s.queryByFileGeneration(recordedEdgesAtPinnedPrefix+inPlaceholders(len(chunk))+recordedAtPinnedSuffix, args); ok {
				out = append(out, s.scanEdgeRows(rows)...)
				continue
			}
		}
		q := recordedEdgesAtPrefix + inPlaceholders(len(chunk)) + recordedEdgesAtSuffix
		if w != nil {
			edgePred, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
			q += ` AND ` + edgePred
			args = append(args, wArgs...)
		}
		out = append(out, s.queryEdgesSQL(q, args...)...)
	}
	return out
}
