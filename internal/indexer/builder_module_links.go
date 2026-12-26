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
	manifests []manifestRequirements
	byPath    map[string][]string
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
	links := newModuleLinks()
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
		links.add(m, data, m.parse(data))
	}
	return links
}

func newModuleLinks() *moduleLinks {
	return &moduleLinks{byPath: make(map[string][]string)}
}

// add records what one manifest requires.
func (l *moduleLinks) add(m rootManifest, src []byte, specs []modules.Spec) {
	if len(specs) == 0 {
		return
	}
	requirements := manifestRequirements{specs: modules.SpecsByPath(specs)}
	if m.ownPathFromSrc != nil {
		requirements.own = m.ownPathFromSrc(src)
	}
	l.manifests = append(l.manifests, requirements)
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
			ids = append(ids, modules.ModuleNodeID(spec.Ecosystem, spec.Path, spec.Version))
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	l.byPath[importPath] = ids
	return ids
}

// importLinkReader reads the stored edges of a batch of import nodes.
type importLinkReader interface {
	GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge
}

// diff compares the module links r stores for imports with the ones they are
// to have: stale are the stored links to drop, missing the ones to add.
func (l *moduleLinks) diff(r importLinkReader, imports []*graph.Node) (stale, missing []*graph.Edge) {
	ids := make([]string, len(imports))
	for i, node := range imports {
		ids[i] = node.ID
	}
	stored := r.GetOutEdgesByNodeIDs(ids)
	for _, node := range imports {
		importPath, _ := node.Meta["path"].(string)
		want := l.of(importPath)
		var have []string
		for _, edge := range stored[node.ID] {
			switch {
			case edge == nil || edge.Kind != graph.EdgeDependsOnModule:
			case slices.Contains(want, edge.To):
				have = append(have, edge.To)
			default:
				stale = append(stale, edge)
			}
		}
		for _, moduleID := range want {
			if !slices.Contains(have, moduleID) {
				missing = append(missing, modules.ImportLink(node, moduleID))
			}
		}
	}
	return stale, missing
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
// import node to a shared module node, is no reference collectDependents
// follows, and a package.json or a lockfile has no node its importers bind to.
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
		stale, missing := links.diff(req.Base, batch)
		for _, link := range append(stale, missing...) {
			out[link.FilePath] = struct{}{}
		}
	}
	return ctx.Err()
}
