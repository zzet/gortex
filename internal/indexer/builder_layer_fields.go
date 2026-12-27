package indexer

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// layerFieldLookupBelow returns the batched lookup and superseded-path set the
// sparse pass installs for resolveFieldRef's same-directory Go field fallback.
//
// The lookup reads the layer beneath the build: a pass over a generation handle
// sees only the files it walked, so a same-named field in an unchanged file is
// missing there. Paths the build changed or deleted are returned separately;
// the layer below still carries their old rows, but the composed view hides
// them, so they must not count toward ambiguity.
func layerFieldLookupBelow(req BuildRequest, plan buildPlan) (func(context.Context, []string) (map[string][]*graph.Node, error), map[string]struct{}) {
	if req.Base == nil || layerBaseIsEmpty(req.Base) {
		return nil, nil
	}
	base := req.Base
	repo := req.RepoPrefix
	return func(ctx context.Context, names []string) (map[string][]*graph.Node, error) {
		return lowerLayerFieldNodes(ctx, base, repo, names)
	}, supersededPaths(req, plan)
}

// supersededPaths returns the graph paths the build changed or deleted. The
// layer below still carries their old rows, but the composed view hides them.
func supersededPaths(req BuildRequest, plan buildPlan) map[string]struct{} {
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
	return superseded
}

// lowerLayerReader returns the reader behind a build's base, so that its own
// lookups by name are used.
func lowerLayerReader(base LayerBase) graph.Reader {
	reader := graph.Reader(base)
	if unwrapped, ok := reader.(interface{ Unwrap() graph.Reader }); ok {
		if inner := unwrapped.Unwrap(); inner != nil {
			reader = inner
		}
	}
	return reader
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

// lowerLayerFieldNodes answers the field-name read against the layer below in
// one batched, repository-scoped declaration call. The declaration visitor
// keeps repository ownership in each physical reader, so composed views stay
// inside the repository without decoding unrelated or opaque columns. Light
// rows promise only ID, Name, Kind, FilePath and RepoPrefix, so Go rows are
// selected by the .go path suffix; the resolver applies the full candidate
// filter (attributed terminals, superseded paths, folder counting).
func lowerLayerFieldNodes(ctx context.Context, base LayerBase, repo string, names []string) (map[string][]*graph.Node, error) {
	out := make(map[string][]*graph.Node, len(names))
	err := graph.VisitNodeDeclarationsByNamesInRepoContext(ctx, lowerLayerReader(base), names, repo, func(node *graph.Node) bool {
		if node == nil || node.Kind != graph.KindField || !strings.HasSuffix(node.FilePath, ".go") ||
			!graph.IsAuditableRepoSourcePath(node.FilePath) {
			return true
		}
		out[node.Name] = append(out[node.Name], node)
		return true
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
