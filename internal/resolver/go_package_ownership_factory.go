package resolver

import (
	"context"
	"iter"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// GoPackageOwnershipFactory prepares target-bound lookups before resolver
// workers start. The ordinary setter supplies the actual resolver graph's
// rich file inventory. The inventory setter explicitly permits compact
// identity/location rows. Both are scoped to exactly repoPrefixes, not a
// parser-admission inventory.
// The factory must exhaust that iterator before doing source I/O; neither the
// iterator, source handles nor mutable Nodes may escape in the returned maps.
// Missing/nil lookups mean Unknown, not Different. A factory is called at most
// once per requested repository per pass epoch, and again after interleaving
// invalidates that epoch. It must honor ctx and return no partial map on error.
type GoPackageOwnershipFactory func(context.Context, []string, iter.Seq[*graph.Node]) (map[string]GoPackageOwnershipLookup, error)

// SetGoPackageOwnershipFactory is setup-only, with the same owning lifecycle
// exclusion as SetGoPackageOwnership. It does not read any source. The resolver
// invokes it only for a nonempty Go import/extern frontier, before workers.
func (r *Resolver) SetGoPackageOwnershipFactory(factory GoPackageOwnershipFactory) {
	r.goPackageOwnershipFactory = factory
	r.goPackageOwnershipInventory = false
	r.clearGoPackageOwnership()
}

// SetGoPackageOwnershipInventoryFactory opts into identity/location file rows:
// kind, language, repository and path remain exact; retrieval payload/metadata
// are not promised. The ordinary factory setter retains its rich-row contract.
// Like that setter, this is setup-only under the resolver's owning lifecycle.
func (r *Resolver) SetGoPackageOwnershipInventoryFactory(factory GoPackageOwnershipFactory) {
	r.SetGoPackageOwnershipFactory(factory)
	r.goPackageOwnershipInventory = true
}

func (r *Resolver) clearGoPackageOwnership() {
	r.goPackageOwnershipPrepared = nil
}

func (r *Resolver) goPackagePending(edge *graph.Edge) bool {
	if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
		return false
	}
	name := graph.UnresolvedName(edge.To)
	if strings.HasPrefix(name, "import::") || strings.HasPrefix(name, "extern::") {
		return true
	}
	// A use of the root package that has lost its target (goRootPackageByClause).
	// With a go.mod the module path is enough.
	return edge.Meta[goSelectorMeta] != nil && r.goModules[""] == "" && r.goModules[graph.RepoPrefixOfID(edge.FilePath)] == ""
}

// prepareGoPackageOwnership runs under r.mu before any candidate loop. sources
// follows warmLookupCacheWithSources's authoritative nonnil-map convention.
// Legacy direct paths pass nil and hydrate only the affected source IDs once.
func (r *Resolver) prepareGoPackageOwnership(ctx context.Context, pending []*graph.Edge, sources map[string]*graph.Node) error {
	if r.goPackageOwnershipFactory == nil || len(pending) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ids := make(map[string]struct{})
	for _, edge := range pending {
		if r.goPackagePending(edge) && edge.From != "" {
			ids[edge.From] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if sources == nil {
		keys := make([]string, 0, len(ids))
		for id := range ids {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		sources = r.graph.GetNodesByIDs(keys)
	}
	repos := make(map[string]struct{})
	for id := range ids {
		node := sources[id]
		if node == nil || node.Language != "go" {
			continue
		}
		if _, prepared := r.goPackageOwnershipPrepared[node.RepoPrefix]; !prepared {
			repos[node.RepoPrefix] = struct{}{}
		}
	}
	if len(repos) == 0 {
		return nil
	}
	prefixes := make([]string, 0, len(repos))
	for prefix := range repos {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	lookups, err := r.goPackageOwnershipFactory(ctx, prefixes, r.goPackageFiles(prefixes))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.goPackageOwnershipPrepared == nil {
		r.goPackageOwnershipPrepared = make(map[string]GoPackageOwnershipLookup, len(prefixes))
	}
	for _, prefix := range prefixes {
		r.goPackageOwnershipPrepared[prefix] = lookups[prefix]
	}
	return nil
}

// goPackageFiles lists the repositories' files for the ownership factory.
// Factories opt into compact inventory explicitly. Both paths preserve
// actual Language and selected placement, never a filename-based inference.
func (r *Resolver) goPackageFiles(prefixes []string) iter.Seq[*graph.Node] {
	if r.goPackageOwnershipInventory {
		return graph.NodesLightByKindsInScopeSeq(r.graph, prefixes, nil, graph.KindFile)
	}
	return graph.NodesInScopeSeq(r.graph, prefixes, nil, graph.KindFile)
}

func (r *Resolver) prepareGoPackageFileFrontier(filePaths []string, nodesByFile map[string][]*graph.Node, outByNode map[string][]*graph.Edge) (int, error) {
	if r.goPackageOwnershipFactory == nil {
		return 0, nil
	}
	var pending []*graph.Edge
	sources := make(map[string]*graph.Node)
	for _, filePath := range filePaths {
		for _, node := range nodesByFile[filePath] {
			if node == nil {
				continue
			}
			for _, edge := range outByNode[node.ID] {
				if r.goPackagePending(edge) && !r.incrementalSkipped(edge) {
					pending = append(pending, edge)
					sources[node.ID] = node
				}
			}
		}
	}
	return len(pending), r.prepareGoPackageOwnership(context.Background(), pending, sources)
}

func (r *Resolver) prepareGoPackageIncomingFrontier(stubKeys []string, inByStub map[string][]*graph.Edge) (int, error) {
	if r.goPackageOwnershipFactory == nil {
		return 0, nil
	}
	var pending []*graph.Edge
	for _, key := range stubKeys {
		for _, edge := range inByStub[key] {
			if r.goPackagePending(edge) {
				pending = append(pending, edge)
			}
		}
	}
	return len(pending), r.prepareGoPackageOwnership(context.Background(), pending, nil)
}
