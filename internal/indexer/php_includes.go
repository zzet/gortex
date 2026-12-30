package indexer

import (
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// An addition can shadow a suffix match, and a deletion can make an
// ambiguous include unique. Neither case has an edge into the changed file.
// Compare just the includes of those basenames against the new file set.
func changedPHPIncludes(base graph.Reader, repo string, files resolver.PHPIncludeIndex, changed []string, visit func(from, to string)) {
	names := make(map[string]bool)
	var targets []string
	for _, file := range changed {
		name := path.Base(file)
		if names[name] {
			continue
		}
		names[name] = true
		for _, candidate := range files[name] {
			targets = append(targets, candidate.ID)
		}
	}
	check := func(e *graph.Edge) {
		if e == nil || e.Kind != graph.EdgeImports {
			return
		}
		include, _ := e.Meta["php_include"].(string)
		if include == "" || !names[path.Base(include)] {
			return
		}
		if _, own := builderRelPath(repo, e.From); !own {
			return
		}
		to := files.Resolve(e.From, repo, include)
		if to != e.To && (to != "" || !strings.HasPrefix(e.To, "external::")) {
			visit(e.From, to)
		}
	}
	store, ok := base.(graph.Store)
	if !ok {
		// A composed layer has no external-target index.
		for e := range base.EdgesByKind(graph.EdgeImports) {
			check(e)
		}
		return
	}
	for _, target := range graph.ExternalImportTargets(store) {
		if names[path.Base(resolver.PHPIncludePath(externalSpecifier(target)))] {
			targets = append(targets, target)
		}
	}
	for _, edges := range base.GetInEdgesByNodeIDs(append(targets, changed...)) {
		for _, e := range edges {
			check(e)
		}
	}
}

// phpIncludeImporters runs only when a PHP file joins or leaves the index.
// Ordinary edits use the existing incremental frontier.
func (idx *Indexer) phpIncludeImporters(paths, read []string) []string {
	var changed []string
	for _, file := range paths {
		if strings.EqualFold(path.Ext(file), ".php") {
			changed = append(changed, file)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	var files resolver.PHPIncludeIndex
	for file := range graph.FileNodeIdentitiesSeq(idx.graph, []string{idx.repoPrefix}) {
		files.Add(file)
	}
	importers := map[string]struct{}{}
	changedPHPIncludes(idx.graph, idx.repoPrefix, files, changed, func(from, _ string) {
		rel, _ := builderRelPath(idx.repoPrefix, from)
		abs := filepath.Join(idx.rootPath, filepath.FromSlash(rel))
		if !slices.Contains(read, abs) && idx.importerOnDisk(abs) {
			importers[abs] = struct{}{}
		}
	})
	return idx.forceImporterReads(importers)
}

func (w *closureWalk) collectPHPIncludeChanges(dependents, declared map[string]struct{}) {
	var changed []string
	for _, change := range w.req.Changes {
		if change.Kind != LayerPathModified && strings.EqualFold(path.Ext(change.Path), ".php") {
			changed = append(changed, builderGraphPath(w.req.RepoPrefix, change.Path))
		}
	}
	if len(changed) == 0 {
		return
	}
	w.buildDirIndexes()
	changedPHPIncludes(w.req.Base, w.req.RepoPrefix, w.phpIncludes, changed, func(from, to string) {
		dependents[from] = struct{}{}
		if to != "" {
			declared[to] = struct{}{}
		}
	})
}
