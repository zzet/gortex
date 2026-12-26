package indexer

import (
	"path/filepath"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
)

// relinkImportNodesToModules gives the re-parsed files' import nodes the
// depends_on_module edges a whole index gives them.
//
// A whole index links every import node to its dependency module once, when
// it reads the root manifests (extractOneModuleManifestSource ->
// modules.LinkImportsIn). A per-save evicts the re-parsed files' import nodes
// with every edge out of them and re-adds the nodes from the fresh extraction,
// but no pass of the save re-reads a manifest, so the edge was lost — for a
// surviving import and a newly added one alike. The same link is applied here
// to the fresh import nodes against the manifests as they are on disk now;
// LinkImportsIn is a pure function of (import path, manifest specs), so the row
// is the whole index's row. An edit of a manifest itself is
// refreshManifestModules' work.
func (idx *Indexer) relinkImportNodesToModules(nodes []*graph.Node) {
	if idx == nil || idx.rootPath == "" || !idx.config.Coverage.IsEnabled("modules") {
		return
	}
	var imports []*graph.Node
	for _, node := range nodes {
		if node != nil && node.Kind == graph.KindImport {
			imports = append(imports, node)
		}
	}
	if len(imports) == 0 {
		return
	}
	for _, m := range rootManifests() {
		src, err := idx.readFileContent(filepath.Join(idx.rootPath, m.path))
		if err != nil {
			continue
		}
		specs := m.parse(src)
		if len(specs) == 0 {
			continue
		}
		var own string
		if m.ownPathFromSrc != nil {
			own = m.ownPathFromSrc(src)
		}
		modules.LinkImportsIn(idx.graph, imports, specs, own)
	}
}

// refreshManifestModules gives the index the module rows a whole index gives
// it, after a batch that saved (absolute paths) or deleted (repo-relative
// paths) a root manifest.
//
// Such a batch evicts everything stored at the manifest's path, the nodes of
// the modules it requires among them, and re-adds only what the file's
// extractor emits. The imports of the files it did not touch keep their link
// to the version the old manifest named, or lose it with the module's node.
//
// Every manifest's rows are written again, in a whole index's order: a module
// two manifests name is stored at the later one's path, so either's eviction
// takes it from both. go.mod shares no module with another manifest. Its own
// rows are left to refreshIncrementalContractManifests, and a batch that names
// no other root manifest rewrites none.
func (idx *Indexer) refreshManifestModules(saved, deleted []string) {
	if idx == nil || idx.rootPath == "" || !idx.config.Coverage.IsEnabled("modules") {
		return
	}
	manifests := rootManifests()
	var changed []string
	for _, m := range manifests {
		if slices.Contains(deleted, m.path) || slices.ContainsFunc(saved, func(path string) bool {
			return filepath.Base(path) == m.path && idx.relKey(path) == m.path
		}) {
			changed = append(changed, m.path)
		}
	}
	if len(changed) == 0 {
		return
	}
	rewrite := len(changed) > 1 || changed[0] != goModPath
	links := newModuleLinks()
	for _, m := range manifests {
		src, err := idx.readFileContent(filepath.Join(idx.rootPath, m.path))
		if err != nil {
			continue
		}
		specs := m.parse(src)
		if rewrite && m.path != goModPath {
			idx.addManifestModules(m.path, src, specs)
		}
		links.add(m, src, specs)
	}
	if rewrite {
		idx.extractPackageWorkspace()
	}
	for batch := range slices.Chunk(idx.repoImportNodes(), moduleLinkReadBatch) {
		stale, missing := links.diff(idx.graph, batch)
		graph.RemoveEdgesExact(idx.graph, stale)
		idx.graph.AddBatch(nil, missing)
	}
}
