package indexer

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

const dependencyIDPrefix = "dep::"

// goModDependencies is what the save of a go.mod must give back after it
// evicts the file: the dependency entries stored at its path, and the imports
// linked to them, which other files own.
type goModDependencies struct {
	entries map[string]struct{}
	imports []*graph.Edge
}

func (idx *Indexer) storedGoModDependencies(graphPath string) goModDependencies {
	prior := goModDependencies{entries: make(map[string]struct{})}
	var ids []string
	for _, node := range idx.graph.GetFileNodes(graphPath) {
		if node != nil && node.Kind == graph.KindContract && strings.HasPrefix(node.ID, dependencyIDPrefix) {
			prior.entries[node.ID] = struct{}{}
			ids = append(ids, node.ID)
		}
	}
	if len(ids) == 0 {
		return prior
	}
	for _, in := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, edge := range in {
			if edge != nil && edge.Kind == graph.EdgeImports {
				prior.imports = append(prior.imports, edge)
			}
		}
	}
	return prior
}

// restoreGoModDependencies writes the dependency entries src requires, and
// links the imports as a whole index does. An import whose dependency is
// still required keeps its link. One whose dependency the save added or
// removed goes back to its unresolved form, so the resolution of this save
// binds it by the new entries; its file is returned.
func (idx *Indexer) restoreGoModDependencies(graphPath string, src []byte, prior goModDependencies) []string {
	extractor := &contracts.GoModExtractor{TrackedRepos: idx.trackedRepoModules}
	found := extractor.Extract(graphPath, src, nil, nil)
	if idx.contractCoreInputs != nil {
		// Without the journal refreshContractsForFiles writes the entries,
		// with their full records.
		idx.seedDependencyEntries(found)
	}
	fresh := make(map[string]struct{}, len(found))
	moved := false
	for _, c := range found {
		if c.Type != contracts.ContractDependency {
			continue
		}
		fresh[c.ID] = struct{}{}
		if _, had := prior.entries[c.ID]; !had {
			moved = true
		}
	}
	kept := make([]*graph.Edge, 0, len(prior.imports))
	for _, edge := range prior.imports {
		if _, required := fresh[edge.To]; required {
			kept = append(kept, edge)
		}
	}
	for id := range prior.entries {
		if _, required := fresh[id]; !required {
			moved = true
		}
	}
	if len(kept) > 0 {
		idx.graph.AddBatch(nil, kept)
	}
	if !moved {
		return nil
	}
	return idx.unlinkMovedGoImports(prior, fresh)
}

// unlinkMovedGoImports returns the imports whose dependency differs between
// the two entry sets to their unresolved form.
func (idx *Indexer) unlinkMovedGoImports(prior goModDependencies, fresh map[string]struct{}) []string {
	paths := make(map[string]map[int]string) // file -> line -> import path
	for _, node := range idx.repoImportNodes() {
		importPath, _ := node.Meta["path"].(string)
		if importPath == "" || dependencyOfImport(importPath, prior.entries) == dependencyOfImport(importPath, fresh) {
			continue
		}
		if paths[node.FilePath] == nil {
			paths[node.FilePath] = make(map[int]string)
		}
		paths[node.FilePath][node.StartLine] = importPath
	}
	if len(paths) == 0 {
		return nil
	}
	files := make([]string, 0, len(paths))
	for file := range paths {
		files = append(files, file)
	}
	files = appendUniqueSorted(nil, files...)
	// The eviction took the links to every prior entry; those of a removed one
	// are in prior alone. An import no entry covered is linked to its path.
	links := prior.imports
	for _, out := range idx.graph.GetOutEdgesByNodeIDs(files) {
		links = append(links, out...)
	}
	var stale, pending []*graph.Edge
	seen := make(map[string]struct{})
	for _, edge := range links {
		if edge == nil || edge.Kind != graph.EdgeImports {
			continue
		}
		importPath, movedHere := paths[edge.From][edge.Line]
		if !movedHere {
			continue
		}
		_, entry := prior.entries[edge.To]
		if !entry && edge.To != "external::"+importPath {
			continue
		}
		stale = append(stale, edge)
		site := edge.From + "\x00" + strconv.Itoa(edge.Line)
		if _, dup := seen[site]; dup {
			continue
		}
		seen[site] = struct{}{}
		unlinked := *edge
		unlinked.To = graph.UnresolvedMarker + "import::" + importPath
		pending = append(pending, &unlinked)
	}
	if len(pending) == 0 {
		return nil
	}
	graph.RemoveEdgesExact(idx.graph, stale)
	idx.graph.AddBatch(nil, pending)
	return files
}

// dependencyOfImport is the entry the resolver links an import path to: the
// longest required module path that covers it, "" for none.
func dependencyOfImport(importPath string, entries map[string]struct{}) string {
	for {
		if _, ok := entries[dependencyIDPrefix+importPath]; ok {
			return dependencyIDPrefix + importPath
		}
		slash := strings.LastIndexByte(importPath, '/')
		if slash < 0 {
			return ""
		}
		importPath = importPath[:slash]
	}
}
