package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func (s *Server) acquireBareOwnerReadScope(ctx context.Context) (*graphview.RepositoryReadLease, []store_sqlite.BareOwnerTransition, error) {
	if s.materializer == nil || s.materializer.Leases == nil {
		if s.lifecycle != nil {
			return nil, s.lifecycle.PendingBareOwnerTransitions(), nil
		}
		return nil, nil, nil
	}
	if s.lifecycle != nil {
		lease, fences := s.lifecycle.AcquireBareOwnerReadScope(s.materializer.Leases)
		return lease, fences, nil
	}
	lease := s.acquireServingRepositoryScope()
	if s.materializer.Catalog == nil {
		return lease, nil, nil
	}
	fences, err := s.materializer.Catalog.ListPendingBareOwnerTransitions(ctx)
	if err != nil {
		lease.Release()
		return nil, nil, err
	}
	return lease, fences, nil
}

// AdmitDirectRead gives a direct REST store read the admission a tool call
// takes: the serving repository lifetime, held until release runs, and the
// reason for each repository whose bare-root owner transfer is pending.
func (s *Server) AdmitDirectRead(ctx context.Context) (func(), map[string]error, error) {
	scope, fences, err := s.acquireBareOwnerReadScope(ctx)
	if err != nil {
		return nil, nil, err
	}
	var pending map[string]error
	if len(fences) > 0 {
		pending = make(map[string]error, len(fences))
		for _, fence := range fences {
			pending[fence.Graph.RepoPrefix] = bareOwnerPending(fence)
		}
	}
	return scope.Release, pending, nil
}

func bareOwnerPending(record store_sqlite.BareOwnerTransition) error {
	code := graphview.CodeViewBuilding
	if record.OperatorRequired {
		code = graphview.CodeCheckoutInaccessible
	}
	return graphview.NewViewError(code, fmt.Sprintf("repository %q is recovering its bare-root owner (%s): %s", record.Graph.RepoPrefix, record.Phase, record.Reason))
}

// checkBareOwnerSelection refuses a request that selects a pending graph and returns the pending graphs a wider request must leave out.
func (s *Server) checkBareOwnerSelection(ctx context.Context, selector graphview.Selector, req mcp.CallToolRequest, fences []store_sqlite.BareOwnerTransition) ([]store_sqlite.BareOwnerTransition, error) {
	if len(fences) == 0 {
		return nil, nil
	}
	var graphID, prefix string
	switch selector.Kind {
	case graphview.SelectorGitRef, graphview.SelectorCommit:
		id, err := s.refViewGraphID(ctx, selector)
		if err != nil {
			return nil, err
		}
		graphID = id
	case graphview.SelectorBase:
		graphID = selector.GraphID
	case graphview.SelectorWorktree:
		checkout, err := s.registeredWorktreeSelector(ctx, selector)
		if err != nil {
			return nil, err
		}
		prefix, err = s.repoPrefixForCheckoutChecked(ctx, checkout)
		if err != nil {
			return nil, err
		}
	case graphview.SelectorAuto:
		if cwd := SessionCWDFromContext(ctx); cwd != "" {
			checkout, found, err := s.registeredCheckoutForPath(ctx, cwd)
			if err != nil {
				return nil, err
			}
			if found {
				prefix, err = s.repoPrefixForCheckoutChecked(ctx, checkout)
				if err != nil {
					return nil, err
				}
				for _, fence := range fences {
					if prefix == fence.Graph.RepoPrefix {
						if err := s.checkoutInSessionScope(ctx, checkout); err != nil {
							return nil, err
						}
						return nil, bareOwnerPending(fence)
					}
				}
				if !graphview.ServesAutomaticView(checkout) {
					prefix = ""
				}
			}
		}
	}
	if graphID != "" || prefix != "" {
		for _, fence := range fences {
			if graphID == fence.Graph.GraphID || prefix == fence.Graph.RepoPrefix {
				if err := s.repoPrefixInSessionScope(ctx, fence.Graph.RepoPrefix, fence.Graph.GraphID); err != nil {
					return nil, err
				}
				return nil, bareOwnerPending(fence)
			}
		}
		return nil, nil
	}
	if spec, ok := s.viewFacadeOperation(&req); ok {
		req.Params.Arguments = normalizeFacadeArguments(spec, req.GetArguments())
		req.Params.Name = spec.Legacy
	}
	resolved, err := s.resolveScopeForRequest(ctx, req, toolIntentForName(req.Params.Name))
	if err != nil {
		return nil, err
	}
	var excluded []store_sqlite.BareOwnerTransition
	for _, fence := range fences {
		if resolved.RepoAllow != nil && !resolved.RepoAllow[fence.Graph.RepoPrefix] {
			continue
		}
		if s.repoPrefixInSessionScope(ctx, fence.Graph.RepoPrefix, fence.Graph.GraphID) == nil {
			excluded = append(excluded, fence)
		}
	}
	if len(excluded) == 0 {
		return nil, nil
	}
	if len(withoutBareOwnerPrefixes(s.bareOwnerScopeRepos(resolved), excluded)) == 0 {
		return nil, bareOwnerPending(excluded[0])
	}
	return excluded, nil
}

// checkBareOwnerAggregate protects readers that cannot actually apply a
// repository exclusion to all their counts and summaries. A session scope
// alone is not proof: some aggregates still read the shared corpus.
func checkBareOwnerAggregate(ctx context.Context, fences []store_sqlite.BareOwnerTransition, stats bool) error {
	if len(fences) == 0 {
		return nil
	}
	view := requestViewFromContext(ctx)
	if stats && OverlayViewFromContext(ctx) == nil && view.routed() &&
		view.rider != nil && view.rider.GraphID != "" &&
		(view.baseNarrowed || view.excludesBaseCorpus()) {
		for _, fence := range fences {
			if view.rider.GraphID == fence.Graph.GraphID {
				return graphview.NewViewError(graphview.CodeViewBuilding, "graph statistics are pending repository owner recovery")
			}
		}
		return nil
	}
	if excluded := bareOwnerExclusions(ctx); len(excluded) != 0 {
		return bareOwnerPending(excluded[0])
	}
	return graphview.NewViewError(graphview.CodeViewBuilding, "shared graph statistics are pending repository owner recovery")
}

type bareOwnerExclusionKey struct{}

// withBareOwnerExclusions records the pending graphs a multi-repository request answers without.
func withBareOwnerExclusions(ctx context.Context, excluded []store_sqlite.BareOwnerTransition) context.Context {
	if len(excluded) == 0 {
		return ctx
	}
	return context.WithValue(ctx, bareOwnerExclusionKey{}, excluded)
}

func bareOwnerExclusions(ctx context.Context) []store_sqlite.BareOwnerTransition {
	excluded, _ := ctx.Value(bareOwnerExclusionKey{}).([]store_sqlite.BareOwnerTransition)
	return excluded
}

// bareOwnerScopeRepos expands an unrestricted scope to every tracked repository so a pending one can be removed from it.
func (s *Server) bareOwnerScopeRepos(resolved ResolvedScope) map[string]bool {
	if resolved.RepoAllow != nil {
		return resolved.RepoAllow
	}
	all := map[string]bool{}
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			all[prefix] = true
		}
	}
	return all
}

func withoutBareOwnerPrefixes(allow map[string]bool, excluded []store_sqlite.BareOwnerTransition) map[string]bool {
	out := make(map[string]bool, len(allow))
	for prefix, ok := range allow {
		if ok {
			out[prefix] = true
		}
	}
	for _, fence := range excluded {
		delete(out, fence.Graph.RepoPrefix)
	}
	return out
}

// excludeBareOwnerRepos removes the request's pending graphs from its resolved repository set.
func (s *Server) excludeBareOwnerRepos(ctx context.Context, resolved ResolvedScope) ResolvedScope {
	excluded := bareOwnerExclusions(ctx)
	if len(excluded) == 0 {
		return resolved
	}
	resolved.RepoAllow = withoutBareOwnerPrefixes(s.bareOwnerScopeRepos(resolved), excluded)
	return resolved
}

// bareOwnerExclusionNote renders the visible exclusion note and its prefixes
// — the single source for both the attacher and budget reservers.
func bareOwnerExclusionNote(excluded []store_sqlite.BareOwnerTransition) (string, []string) {
	prefixes := make([]string, 0, len(excluded))
	reasons := make([]string, 0, len(excluded))
	for _, fence := range excluded {
		prefixes = append(prefixes, fence.Graph.RepoPrefix)
		reasons = append(reasons, bareOwnerPending(fence).Error())
	}
	return "Incomplete: this answer leaves out " + strings.Join(prefixes, ", ") + ". " + strings.Join(reasons, "; "), prefixes
}

// applyBareOwnerExclusionsJSON sets incomplete/excluded_repositories on obj
// without overriding existing keys. Shared by the JSON attacher and the
// budget reserver (which marshals an empty object through it for the exact
// byte count); prefixes only — never bareOwnerPending.
func applyBareOwnerExclusionsJSON(obj map[string]any, excluded []store_sqlite.BareOwnerTransition) {
	if len(excluded) == 0 {
		return
	}
	prefixes := make([]string, 0, len(excluded))
	for _, fence := range excluded {
		prefixes = append(prefixes, fence.Graph.RepoPrefix)
	}
	if _, taken := obj["incomplete"]; !taken {
		obj["incomplete"] = true
	}
	if _, taken := obj["excluded_repositories"]; !taken {
		obj["excluded_repositories"] = prefixes
	}
}

// attachBareOwnerExclusionNote tells the caller which pending repositories a successful answer left out.
func attachBareOwnerExclusionNote(ctx context.Context, res *mcp.CallToolResult) *mcp.CallToolResult {
	excluded := bareOwnerExclusions(ctx)
	if res == nil || res.IsError || len(excluded) == 0 {
		return res
	}
	note, prefixes := bareOwnerExclusionNote(excluded)
	res.Content = append(res.Content, mcp.NewTextContent(note))
	if sc, ok := res.StructuredContent.(map[string]any); ok {
		if _, taken := sc["_excluded_repositories"]; !taken {
			sc["_excluded_repositories"] = prefixes
		}
	}
	return res
}
