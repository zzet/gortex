package resolver

import "github.com/zzet/gortex/internal/graph"

// An exact file link is useful for navigation but does not establish that
// unrelated symbols in the target's directory are visible to Ruby callers.
func isExactFileLink(e *graph.Edge) bool {
	path, _ := e.Meta[graph.RelativeFileLinkMeta].(string)
	return path != ""
}

// fileLinkOnlyTargets returns targets that have exact file-link evidence but
// no ordinary import evidence from the same source file. Read full edges only
// for Ruby files: the narrow adjacency projections intentionally omit Meta.
func (r *Resolver) fileLinkOnlyTargets(rubyFiles []string) map[string]map[string]bool {
	var result map[string]map[string]bool
	for row := range graph.EdgesInScopeSeq(r.graph, nil, rubyFiles, graph.EdgeImports) {
		e := row.Edge
		if e == nil {
			continue
		}
		file := e.FilePath
		if row.Source != nil && row.Source.FilePath != "" {
			file = row.Source.FilePath
		}
		if result == nil {
			result = make(map[string]map[string]bool)
		}
		if result[file] == nil {
			result[file] = make(map[string]bool)
		}
		// An ordinary import wins when both forms name the same target,
		// independently of iteration order.
		if previous, exists := result[file][e.To]; !exists || previous {
			result[file][e.To] = isExactFileLink(e)
		}
	}
	return result
}

// filterFileLinkReachability preserves the normal adjacency projection and
// removes only directory-wide evidence contributed solely by exact file links.
func (r *Resolver) filterFileLinkReachability(projected map[string][]string, sources map[string]*graph.Node) {
	// Interactive preparation has already hydrated caller nodes. Reuse their
	// language evidence when the directory index is intentionally lazy.
	languages := map[string]string{}
	if r.dirIndex == nil {
		for _, node := range sources {
			if node == nil || node.FilePath == "" || node.Language == "" {
				continue
			}
			if languages[node.FilePath] != "ruby" {
				languages[node.FilePath] = node.Language
			}
		}
	}
	var rubyFiles, unknown []string
	for file, targets := range projected {
		if len(targets) == 0 {
			continue
		}
		known := false
		for _, identity := range r.dirIndex[filePathDir(file)] {
			if identity.FilePath != file {
				continue
			}
			known = true
			if identity.Language == "ruby" {
				rubyFiles = append(rubyFiles, file)
			}
			break
		}
		if !known {
			if language := languages[file]; language != "" {
				if language == "ruby" {
					rubyFiles = append(rubyFiles, file)
				}
			} else {
				unknown = append(unknown, file)
			}
		}
	}
	// Indexed Ruby file nodes have the recording path as their ID, including
	// extensionless shebang scripts. Batch the uncached file-node lookups.
	if len(unknown) > 0 {
		for file, node := range r.graph.GetNodesByIDs(unknown) {
			if node != nil && node.Kind == graph.KindFile && node.Language == "ruby" {
				rubyFiles = append(rubyFiles, file)
			}
		}
	}
	if len(rubyFiles) == 0 {
		return
	}
	fileLinks := r.fileLinkOnlyTargets(rubyFiles)
	for file, targets := range projected {
		links := fileLinks[file]
		if len(links) == 0 {
			continue
		}
		// Projection result slices may be backed by an immutable layer cache.
		var kept []string
		for _, target := range targets {
			if !links[target] {
				kept = append(kept, target)
			}
		}
		projected[file] = kept
	}
}
