package graph

import (
	"context"
	"slices"
)

// CheckedNameReader is the error-returning form of the name reads a
// DeltaWriter composes the resolver's name scopes from
// (FindNodesByResolverNameScopes). The public forms (FindNodesByNames,
// FindNodesByNamesInRepoLanguages) answer a failed read with an empty or
// partial map; the resolver keeps every miss of a scope read as
// known-absent, and a delta keeps them in its per-stack name cache, so the
// delta asks the store at the bottom of its stack for these instead.
type CheckedNameReader interface {
	FindNodesByNamesContext(ctx context.Context, names []string) (map[string][]*Node, error)
	// FindNodesByNamesInRepoLanguagesContext is FindNodesByNamesInRepoLanguages
	// without the nodes of the excluded kinds.
	FindNodesByNamesInRepoLanguagesContext(ctx context.Context, names []string, repoPrefix string, languages []string, exclude []NodeKind) (map[string][]*Node, error)
}

// OverlayLayerCheckedNameReader is the error-returning form of an immutable
// layer's name reads (OverlayLayerProjectionReader.LayerNodesByNames and
// OverlayLayerScopedNameReader.LayerNodesByNamesInRepoLanguages), for the same
// reason as CheckedNameReader.
type OverlayLayerCheckedNameReader interface {
	LayerNodesByNamesContext(ctx context.Context, names []string) (map[string][]*Node, error)
	LayerNodesByNamesInRepoLanguagesContext(ctx context.Context, names []string, repoPrefix string, languages []string) (map[string][]*Node, error)
}

// nameReads reads the parts of one composed name read. A checked one reads
// through the checked form each source offers and keeps the first error; a
// source without one is read through its public form (the current ones, an
// in-memory graph or layer, have reads that do not fail). An unchecked one is the public forms throughout,
// for the public reads, which keep their failure behaviour. A composition is
// read on one goroutine, so nameReads takes no lock.
type nameReads struct {
	ctx     context.Context
	checked bool
	err     error
}

// uncheckedNameReads reads through the public forms.
func uncheckedNameReads() *nameReads { return &nameReads{ctx: context.Background()} }

// checkedNameReads reads through the checked forms and keeps the first error.
func checkedNameReads() *nameReads { return &nameReads{ctx: context.Background(), checked: true} }

func (r *nameReads) fail(err error) {
	if err != nil && r.err == nil {
		r.err = err
	}
}

// baseNames is the bottom store's batched name read.
func (r *nameReads) baseNames(base batchedNamesReader, names []string) map[string][]*Node {
	if checked, ok := base.(CheckedNameReader); ok && r.checked {
		hits, err := checked.FindNodesByNamesContext(r.ctx, names)
		r.fail(err)
		return hits
	}
	return base.FindNodesByNames(names)
}

// baseRepoNames is the bottom store's repository and language name read,
// without the nodes of the excluded kinds.
func (r *nameReads) baseRepoNames(base RepoLanguageNameFinder, names []string, repoPrefix string, languages []string, exclude []NodeKind) map[string][]*Node {
	if checked, ok := base.(CheckedNameReader); ok && r.checked {
		hits, err := checked.FindNodesByNamesInRepoLanguagesContext(r.ctx, names, repoPrefix, languages, exclude)
		r.fail(err)
		return hits
	}
	hits := base.FindNodesByNamesInRepoLanguages(names, repoPrefix, languages)
	if len(exclude) == 0 {
		return hits
	}
	out := make(map[string][]*Node, len(hits))
	for name, nodes := range hits {
		for _, n := range nodes {
			if n != nil && !slices.Contains(exclude, n.Kind) {
				out[name] = append(out[name], n)
			}
		}
	}
	return out
}

// layerNames is an immutable layer's name read.
func (r *nameReads) layerNames(p OverlayLayerProjectionReader, names []string) map[string][]*Node {
	if checked, ok := p.(OverlayLayerCheckedNameReader); ok && r.checked {
		hits, err := checked.LayerNodesByNamesContext(r.ctx, names)
		r.fail(err)
		return hits
	}
	return p.LayerNodesByNames(names)
}

// layerRepoNames is an immutable layer's repository and language name read.
func (r *nameReads) layerRepoNames(l OverlayLayerScopedNameReader, names []string, repoPrefix string, languages []string) map[string][]*Node {
	if checked, ok := l.(OverlayLayerCheckedNameReader); ok && r.checked {
		hits, err := checked.LayerNodesByNamesInRepoLanguagesContext(r.ctx, names, repoPrefix, languages)
		r.fail(err)
		return hits
	}
	return l.LayerNodesByNamesInRepoLanguages(names, repoPrefix, languages)
}
