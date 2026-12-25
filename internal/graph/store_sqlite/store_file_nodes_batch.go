package store_sqlite

import "github.com/zzet/gortex/internal/graph"

// GetFileNodesByPaths returns nodes for a changed-file frontier in bounded IN
// queries. The result is grouped by the promoted file_path column, so SQLite
// can satisfy the request from idx_nodes_file without decoding unrelated rows.
func (s *Store) GetFileNodesByPaths(filePaths []string) map[string][]*graph.Node {
	paths := filePaths
	if len(paths) > 1 {
		paths = dedupeNonEmpty(paths)
	}
	if len(paths) == 0 || paths[0] == "" {
		return nil
	}

	out := make(map[string][]*graph.Node, len(paths))
	for start := 0; start < len(paths); start += lookupChunkSize {
		end := minInt(start+lookupChunkSize, len(paths))
		for _, node := range s.fileNodesLookupChunk(paths[start:end]) {
			if node != nil {
				out[node.FilePath] = append(out[node.FilePath], node)
			}
		}
	}
	return out
}

func (s *Store) fileNodesLookupChunk(paths []string) []*graph.Node {
	if len(paths) == 1 {
		return s.GetFileNodes(paths[0])
	}
	query := `SELECT ` + lookupNodeCols + ` FROM nodes WHERE file_path IN (` + inPlaceholders(len(paths)) + `) AND view_gen = ?`
	args := make([]any, 0, len(paths)+1)
	for _, path := range paths {
		args = append(args, path)
	}
	args = append(args, s.viewGen)
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		query += ` AND ` + notIn
		args = append(args, wArgs...)
	}
	return s.queryNodesSQL(query, args...)
}
