package indexer

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// layerFieldLookupBelow returns the lookup and superseded-path set the sparse
// pass installs for resolveFieldRef's same-directory Go field fallback.
//
// The lookup reads the layer beneath the build: a pass over a generation handle
// sees only the files it walked, so a same-named field in an unchanged file is
// missing there. Paths the build changed or deleted are returned separately;
// the layer below still carries their old rows, but the composed view hides
// them, so they must not count toward ambiguity.
func layerFieldLookupBelow(req BuildRequest, plan buildPlan) (func(repo, name string) []*graph.Node, map[string]struct{}) {
	if req.Base == nil || layerBaseIsEmpty(req.Base) {
		return nil, nil
	}
	contextPaths := make(map[string]struct{}, len(plan.context))
	for _, rel := range plan.context {
		contextPaths[rel] = struct{}{}
	}
	superseded := make(map[string]struct{}, len(plan.indexed)+len(plan.deleted))
	for _, rel := range plan.indexed {
		if _, isContext := contextPaths[rel]; isContext {
			continue
		}
		superseded[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
	}
	for _, rel := range plan.deleted {
		superseded[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
	}
	base := req.Base
	return func(repo, name string) []*graph.Node {
		return lowerLayerFieldNodes(base, repo, name)
	}, superseded
}

// layerBaseIsEmpty answers emptiness only where counting is a store counter
// read or query. A composed base's NodeCount walks its whole footprint to
// subtract overlays, which is too much to pay on every layer build just to
// skip a lookup that Pass 4 may never issue.
func layerBaseIsEmpty(base LayerBase) bool {
	switch b := base.(type) {
	case *store_sqlite.Store:
		return b.NodeCount() == 0
	case commitLayerBase:
		if store, ok := b.Reader.(*store_sqlite.Store); ok {
			return store.NodeCount() == 0
		}
	}
	return false
}

// lowerLayerFieldNodes answers the field-name read against the layer below.
// The scoped forms keep repository and language predicates in the backend; a
// composed reader falls back to its exact-name index, which the resolver then
// narrows to the caller's folder and language.
func lowerLayerFieldNodes(base LayerBase, repo, name string) []*graph.Node {
	reader := graph.Reader(base)
	if unwrapped, ok := reader.(interface{ Unwrap() graph.Reader }); ok {
		if inner := unwrapped.Unwrap(); inner != nil {
			reader = inner
		}
	}
	if finder, ok := reader.(graph.RepoLanguageNameFinder); ok {
		return finder.FindNodesByNamesInRepoLanguages([]string{name}, repo, []string{"go"})[name]
	}
	if repo != "" {
		if finder, ok := reader.(interface {
			FindNodesByNameInRepo(string, string) []*graph.Node
		}); ok {
			return finder.FindNodesByNameInRepo(name, repo)
		}
	}
	return reader.FindNodesByName(name)
}
