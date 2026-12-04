package mcp

import (
	"context"
	"fmt"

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

func bareOwnerPending(record store_sqlite.BareOwnerTransition) error {
	code := graphview.CodeViewBuilding
	if record.OperatorRequired {
		code = graphview.CodeCheckoutInaccessible
	}
	return graphview.NewViewError(code, fmt.Sprintf("repository %q is recovering its bare-root owner (%s): %s", record.Graph.RepoPrefix, record.Phase, record.Reason))
}

func (s *Server) checkBareOwnerSelection(ctx context.Context, selector graphview.Selector, req mcp.CallToolRequest, fences []store_sqlite.BareOwnerTransition) error {
	if len(fences) == 0 {
		return nil
	}
	var graphID, prefix string
	switch selector.Kind {
	case graphview.SelectorGitRef, graphview.SelectorCommit:
		id, err := s.refViewGraphID(ctx, selector)
		if err != nil {
			return err
		}
		graphID = id
	case graphview.SelectorBase:
		graphID = selector.GraphID
	case graphview.SelectorWorktree:
		checkout, err := s.registeredWorktreeSelector(ctx, selector)
		if err != nil {
			return err
		}
		prefix, err = s.repoPrefixForCheckoutChecked(ctx, checkout)
		if err != nil {
			return err
		}
	case graphview.SelectorAuto:
		if cwd := SessionCWDFromContext(ctx); cwd != "" {
			checkout, found, err := s.registeredCheckoutForPath(ctx, cwd)
			if err != nil {
				return err
			}
			if found {
				prefix, err = s.repoPrefixForCheckoutChecked(ctx, checkout)
				if err != nil {
					return err
				}
				for _, fence := range fences {
					if prefix == fence.Graph.RepoPrefix {
						if err := s.checkoutInSessionScope(ctx, checkout); err != nil {
							return err
						}
						return bareOwnerPending(fence)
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
					return err
				}
				return bareOwnerPending(fence)
			}
		}
		return nil
	}
	if spec, ok := s.viewFacadeOperation(&req); ok {
		req.Params.Arguments = normalizeFacadeArguments(spec, req.GetArguments())
		req.Params.Name = spec.Legacy
	}
	resolved, err := s.resolveScopeForRequest(ctx, req, toolIntentForName(req.Params.Name))
	if err != nil {
		return err
	}
	for _, fence := range fences {
		if resolved.RepoAllow != nil && !resolved.RepoAllow[fence.Graph.RepoPrefix] {
			continue
		}
		if s.repoPrefixInSessionScope(ctx, fence.Graph.RepoPrefix, fence.Graph.GraphID) == nil {
			return bareOwnerPending(fence)
		}
	}
	return nil
}
