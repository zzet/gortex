package indexer

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

// PrimaryServing reports whether the live registry serves a dedicated graph
// under the repo prefix the catalog binds it to.
//
// The catalog and the live registry name a corpus independently: the catalog
// by the prefix the graph was bound under, the registry by the key the
// repository was last tracked as. When the two disagree for the same root,
// every step that looks the graph up by its catalog prefix finds nothing, and
// waiting does not change that. Reading both sides here lets a preview refuse
// before anything is revoked, and lets every surface name the actual cause.
//
// It is a read model: nothing is written and no lock is held across the reads.
type PrimaryServing struct {
	// GraphID is the dedicated graph the catalog names.
	GraphID string
	// CatalogPrefix is the repo prefix the catalog binds the graph to.
	CatalogPrefix string
	// Root is the owning checkout's root, as the catalog records it.
	Root string
	// LivePrefix is the live registry key whose root has the same identity as
	// Root, empty when no live index covers it.
	LivePrefix string
	// Served reports that the live registry holds an indexer under
	// CatalogPrefix. It is the lookup the checkout coordinator makes, so a
	// preview and the confirm that follows it agree on what can be served.
	Served bool

	isPrimary bool
}

// primaryServing reads both sides of one dedicated graph's binding.
func (l *CheckoutLifecycle) primaryServing(
	ctx context.Context, graph store_sqlite.DedicatedGraph,
) (PrimaryServing, error) {
	out := PrimaryServing{
		GraphID:       graph.GraphID,
		CatalogPrefix: graph.RepoPrefix,
		isPrimary:     graph.IsPrimaryBase,
	}
	if l == nil || l.mi == nil {
		return out, nil
	}
	out.Served = graph.RepoPrefix != "" && l.mi.GetIndexer(graph.RepoPrefix) != nil
	if l.catalog != nil && graph.OwnerCheckoutID != "" {
		owner, found, err := l.catalog.GetCheckout(ctx, graph.OwnerCheckoutID)
		if err != nil {
			return out, err
		}
		if found {
			out.Root = owner.RootPath
		}
	}
	if !out.Served && out.Root != "" {
		out.LivePrefix = l.livePrefixForRoot(out.Root)
	}
	return out, nil
}

// livePrefixForRoot finds the live registry key serving a root, matched by
// root identity rather than by spelling. Two roots that merely once shared a
// name never match. When more than one key covers the same root, the
// smallest is returned so the answer does not depend on map order.
func (l *CheckoutLifecycle) livePrefixForRoot(root string) string {
	canonical := pathkey.CanonicalPath(root)
	var matches []string
	for prefix, meta := range l.mi.AllMetadata() {
		if meta == nil || meta.RootPath == "" {
			continue
		}
		if pathkey.SamePathIdentity(pathkey.CanonicalPath(meta.RootPath), canonical) ||
			sameDirectory(meta.RootPath, root) {
			matches = append(matches, prefix)
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[0]
}

// Mismatch reports a graph the live registry does serve, but under another
// prefix than the catalog binds it to.
func (p PrimaryServing) Mismatch() bool {
	return !p.Served && p.LivePrefix != "" && p.LivePrefix != p.CatalogPrefix
}

// Blockers explains a graph that is not served, empty when it is.
//
// A prefix mismatch is named as one, with both prefixes and the root, and the
// way forward never removes anything. A graph with no live index for its root
// at all is still loading, which is the one case where "not yet" is true.
func (p PrimaryServing) Blockers() []string {
	if p.Served {
		return nil
	}
	if p.Mismatch() {
		role := "dedicated graph"
		if p.isPrimary {
			role = "family primary graph"
		}
		return []string{
			"prefix mismatch: " + role + " " + p.GraphID + " is bound to corpus " + p.CatalogPrefix +
				" but the live index for " + p.Root + " is registered as " + p.LivePrefix,
			"restart the daemon or run `gortex repos reconcile " + p.Root +
				"` so the catalog and the live index name the same corpus",
		}
	}
	return []string{
		"primary corpus " + p.CatalogPrefix + " is not loaded yet; retry once the daemon reports it ready",
	}
}

// FamilyServingBlockers reports a family whose primary graph the live registry
// serves under another prefix, keyed by the checkout that owns the primary.
// It is nil when the family has no such mismatch.
//
// A primary that is merely still loading is not reported: the reconcile that
// asks is itself part of warm-up, and the condition clears on its own.
func (l *CheckoutLifecycle) FamilyServingBlockers(ctx context.Context, familyID string) (map[string][]string, error) {
	if l == nil || l.catalog == nil || l.mi == nil || familyID == "" {
		return nil, nil
	}
	graphs, err := l.catalog.ListDedicatedGraphs(ctx, familyID)
	if err != nil {
		return nil, err
	}
	for _, graph := range graphs {
		if !graph.IsPrimaryBase || graph.RepoPrefix == "" || graph.OwnerCheckoutID == "" {
			continue
		}
		serving, err := l.primaryServing(ctx, graph)
		if err != nil {
			return nil, err
		}
		if serving.Mismatch() {
			return map[string][]string{graph.OwnerCheckoutID: serving.Blockers()}, nil
		}
	}
	return nil, nil
}

// staleBindingBlockers explains why evicting a live corpus would be wrong: the
// root it serves has a catalog checkout whose dedicated graph is bound under
// another prefix the live registry does not serve. Evicting the live corpus
// there would drop what actually serves the root and leave the stale catalog
// binding standing. Nil when there is no such binding.
func (l *CheckoutLifecycle) staleBindingBlockers(ctx context.Context, livePrefix, root string) ([]string, error) {
	if l == nil || l.catalog == nil || root == "" {
		return nil, nil
	}
	checkouts, err := l.catalog.CheckoutsByRootPaths(ctx, pathSpellings(root))
	if err != nil {
		return nil, err
	}
	for _, checkout := range checkouts {
		graph, found, err := l.catalog.GetDedicatedGraphByOwner(ctx, checkout.CheckoutID)
		if err != nil {
			return nil, err
		}
		if !found || graph.RepoPrefix == "" || graph.RepoPrefix == livePrefix {
			continue
		}
		serving, err := l.primaryServing(ctx, graph)
		if err != nil {
			return nil, err
		}
		if serving.Mismatch() {
			return serving.Blockers(), nil
		}
	}
	return nil, nil
}

// unservedPrimaryError is the refusal a demotion returns when no coordinator
// can be built over the family primary. It carries the same text a preview
// shows, so the cause reads the same wherever it surfaces.
func (l *CheckoutLifecycle) unservedPrimaryError(ctx context.Context, primaryGraphID, checkoutID string) error {
	reason := "no checkout coordinator could be built over it"
	if l != nil && l.catalog != nil {
		primary, found, err := l.catalog.GetDedicatedGraph(ctx, primaryGraphID)
		if err != nil {
			return err
		}
		if found && primary.RepoPrefix != "" {
			serving, err := l.primaryServing(ctx, primary)
			if err != nil {
				return err
			}
			if blockers := serving.Blockers(); len(blockers) > 0 {
				reason = strings.Join(blockers, "; ")
			}
		}
	}
	return fmt.Errorf("indexer: the primary graph %s cannot serve checkout %s: %s",
		primaryGraphID, checkoutID, reason)
}
