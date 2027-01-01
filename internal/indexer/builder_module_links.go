package indexer

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
)

// moduleLinkReadBatch is how many import nodes' stored links one read asks for.
const moduleLinkReadBatch = 4096

// moduleLinks is what a tree's root manifests link an import path to.
type moduleLinks struct {
	repoPrefix string
	manifests  []manifestRequirements
	byPath     map[string][]string
}

// manifestRequirements is one root manifest as modules.LinkImportsIn uses it:
// what it requires, and the name it gives the repository itself.
type manifestRequirements struct {
	specs map[string]modules.Spec
	own   string
}

// targetModuleLinks reads the root manifests of the state being built with the
// parsers an index reads them with. One that is absent, unreadable or does not
// parse requires nothing here, as it does there.
func targetModuleLinks(req BuildRequest) *moduleLinks {
	links := &moduleLinks{repoPrefix: req.RepoPrefix, byPath: make(map[string][]string)}
	for _, m := range rootManifests() {
		if _, err := req.Target.Stat(m.path); err != nil {
			continue
		}
		data, _, err := readSourceFile(req.Target, m.path)
		if proof := req.contentProof; proof.active() {
			proof.recordRead(proof.abs(m.path), data, err)
		}
		if err != nil {
			continue
		}
		specs := m.parse(data)
		if len(specs) == 0 {
			continue
		}
		requirements := manifestRequirements{specs: modules.SpecsByPath(specs)}
		if m.ownPathFromSrc != nil {
			requirements.own = m.ownPathFromSrc(data)
		}
		links.manifests = append(links.manifests, requirements)
	}
	return links
}

// of returns the module nodes importPath is linked to, sorted. There can be
// one per manifest: a lockfile names another version than the manifest beside
// it.
func (l *moduleLinks) of(importPath string) []string {
	if ids, known := l.byPath[importPath]; known {
		return ids
	}
	var ids []string
	for _, m := range l.manifests {
		if spec := modules.ImportProvider(importPath, m.specs, m.own); spec.Path != "" {
			// A manifest's module nodes carry the repository's prefix.
			ids = append(ids, builderGraphPath(l.repoPrefix, modules.ModuleNodeID(spec.Ecosystem, spec.Path, spec.Version)))
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	l.byPath[importPath] = ids
	return ids
}

// moved reports whether the module links among an import node's stored edges
// are other than the ones it is to have.
func (l *moduleLinks) moved(node *graph.Node, stored []*graph.Edge) bool {
	var have []string
	for _, edge := range stored {
		if edge != nil && edge.Kind == graph.EdgeDependsOnModule {
			have = append(have, edge.To)
		}
	}
	slices.Sort(have)
	importPath, _ := node.Meta["path"].(string)
	return !slices.Equal(slices.Compact(have), l.of(importPath))
}

// editsModuleLinks reports a change set that holds a root manifest whose edit
// only collectRelinkedImporters follows. go.mod has a rule of its own
// (goModDelta): its requirements also have contract nodes that imports bind to.
func editsModuleLinks(changes []LayerPathChange) bool {
	return slices.ContainsFunc(rootManifests(), func(m rootManifest) bool {
		return m.path != goModPath &&
			slices.ContainsFunc(changes, func(c LayerPathChange) bool { return c.Path == m.path })
	})
}

// collectRelinkedImporters adds the files with an import that the target's
// root manifests link to another module than the base does: another version of
// it, another package, one where there was none, or none where there was one.
//
// Nothing else leads from such a manifest to them. The link runs from the
// import node to a module node, is no reference collectDependents follows, and
// a package.json or a lockfile has no node its importers bind to.
//
// The stored links are compared, not the manifest's two contents. A layer's
// answer is right when its links are the target's, and what the base holds is
// at hand whether or not its manifest is, or parses.
func (b *SparseGenerationBuilder) collectRelinkedImporters(
	ctx context.Context,
	req BuildRequest,
	out map[string]struct{},
) error {
	if !b.Config.Coverage.IsEnabled("modules") || !editsModuleLinks(req.Changes) {
		return nil
	}
	links := targetModuleLinks(req)
	// The scoped read collectGoModDependents makes, for the same reason: every
	// repository of the corpus has import nodes.
	scoped := graph.NewDeltaWriter(req.Base, nil)
	var imports []*graph.Node
	for node := range scoped.NodesInScopeSeq([]string{req.RepoPrefix}, nil, graph.KindImport) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if node.FilePath != "" {
			imports = append(imports, node)
		}
	}
	for batch := range slices.Chunk(imports, moduleLinkReadBatch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids := make([]string, len(batch))
		for i, node := range batch {
			ids[i] = node.ID
		}
		stored := req.Base.GetOutEdgesByNodeIDs(ids)
		for _, node := range batch {
			if links.moved(node, stored[node.ID]) {
				out[node.FilePath] = struct{}{}
			}
		}
	}
	return ctx.Err()
}
