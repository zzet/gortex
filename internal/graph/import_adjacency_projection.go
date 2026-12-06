package graph

// ImportAdjacencyProjector is an optional narrow read capability for stores
// that can project direct import adjacency without materialising every node in
// a caller file and every outgoing edge kind. The result maps each requested
// caller file to the direct import target IDs recorded for that file.
//
// complete is false when the store cannot prove that the projection preserves
// normal Store adjacency semantics (for example, malformed source provenance
// or a read error). Callers must then use the ordinary Store methods. Missing
// files and files with no imports may be absent from the result when complete
// is true.
type ImportAdjacencyProjector interface {
	ProjectImportAdjacency(filePaths []string) (targetsByFile map[string][]string, complete bool)
}

// ImportTargetsBySourceFile walks the file and outgoing indexes under the same
// shard lock. It includes all imports owned by a source node, even when the
// edge lacks matching recording provenance. Those source files are returned
// separately so resolver caches, which are invalidated by recording path,
// can use the current answer without retaining it. This in-memory shadow
// helper does not advertise ImportAdjacencyProjector to overlays.
func (g *Graph) ImportTargetsBySourceFile(filePaths []string) (map[string][]string, map[string]struct{}) {
	paths := make(map[string]struct{}, len(filePaths))
	for _, path := range filePaths {
		if path != "" {
			paths[path] = struct{}{}
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	out := make(map[string][]string)
	var uncacheable map[string]struct{}
	for _, s := range g.shards {
		s.mu.RLock()
		for path := range paths {
			for _, node := range s.byFile[path] {
				if node == nil || node.ID == "" {
					continue
				}
				for _, edge := range s.outEdges[node.ID] {
					if edge != nil && edge.Kind == EdgeImports {
						out[path] = append(out[path], edge.To)
						if edge.FilePath != path {
							if uncacheable == nil {
								uncacheable = make(map[string]struct{})
							}
							uncacheable[path] = struct{}{}
						}
					}
				}
			}
		}
		s.mu.RUnlock()
	}
	return out, uncacheable
}
