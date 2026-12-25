package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/indexer"
)

const detectPublicationUnavailable = "unavailable"

type detectPublicationKey struct{}

// A publication proves one write landed, not that every relation in the
// current diff is fresh. Keep that evidence separate from graph_status.
type detectPublication struct {
	target    detectTarget
	status    string
	waited    time.Duration
	freshness requestFreshness
	answerBy  time.Time
}

func (p *detectPublication) apply(result map[string]any) {
	if p != nil {
		result["publication_status"] = p.status
		result["publication_wait_ms"] = p.waited.Milliseconds()
	}
}

func wantsDetectPublication(args map[string]any) bool {
	_, receipt := args["after_receipt"]
	_, transaction := args["after_transaction"]
	return receipt || transaction
}

func detectPublicationRequested(req mcp.CallToolRequest) bool {
	args := req.GetArguments()
	if wantsDetectPublication(args) {
		return true
	}
	if req.Params.Name == "change" {
		for _, raw := range facadeArgumentContainers(args) {
			if fields, ok := raw.(map[string]any); ok && wantsDetectPublication(fields) {
				return true
			}
		}
	}
	return false
}

func invalidDetectPublication(message string) *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeInvalidArgument, Message: message})
}

// Authorization and checkout control precede the wait. No graph lease may
// span it: the route we need can be published while the request is asleep.
func (s *Server) prepareDetectPublication(ctx context.Context, req mcp.CallToolRequest, freshness requestFreshness) (*detectPublication, *mcp.CallToolResult) {
	if req.Params.Name == "change" {
		spec, _ := s.viewFacadeOperation(&req)
		if s.facadeOperationBlocked(ctx, spec) {
			return nil, facadeBlockedByPolicy(spec)
		}
		if invalid := s.validateFacadeInput(spec, req.GetArguments()); invalid != nil {
			return nil, invalid
		}
		req = s.normalizeFacadeFitRequest(req)
	}
	args := req.GetArguments()
	raw, receipt := args["after_receipt"]
	transaction, batch := args["after_transaction"]
	if receipt == batch {
		return nil, invalidDetectPublication("supply exactly one of after_receipt and after_transaction")
	}
	if batch {
		raw = transaction
	}
	id, _ := raw.(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, invalidDetectPublication("after_receipt or after_transaction must be a non-empty string")
	}
	if freshness.err != nil {
		return nil, invalidDetectPublication(freshness.err.Error())
	}
	target, err := s.resolveDetectTarget(ctx, req)
	if err != nil {
		return nil, invalidDetectPublication(err.Error())
	}
	started := time.Now()
	freshness.deadline, freshness.hasDeadline = freshness.effectiveDeadline(started, ctx), true
	p := &detectPublication{target: target, freshness: freshness}
	if answer, ok := detectAnswerDeadline(req); ok {
		p.answerBy = answer
		if answer.Before(p.freshness.deadline) {
			p.freshness.deadline = answer
		}
	}
	waitCtx, cancel := context.WithDeadline(ctx, p.freshness.deadline)
	defer cancel()
	if batch {
		p.status = s.waitDetectTransaction(waitCtx, target, id)
	} else {
		p.status = s.waitDetectReceipt(waitCtx, target, id)
	}
	p.waited = time.Since(started)
	if err := ctx.Err(); err != nil {
		return nil, mcp.NewToolResultError(err.Error())
	}
	if p.status == detectPublicationUnavailable {
		return nil, invalidDetectPublication("publication is unavailable in the selected repository and checkout; check the ID with change.receipt")
	}
	return p, nil
}

func (s *Server) detectPublicationScopeCurrent(ctx context.Context) bool {
	control := checkoutControlFromContext(ctx)
	if control == nil || !control.CheckoutScoped {
		return true
	}
	if view := requestViewFromContext(ctx); view != nil && view.routed() && (view.rider == nil || view.rider.CheckoutID != control.Checkout.CheckoutID) {
		return false
	}
	checkout, found, err := s.materializer.Catalog.GetCheckout(ctx, control.Checkout.CheckoutID)
	return err == nil && found && checkout.Incarnation == control.Checkout.Incarnation
}

// A directory match alone is insufficient for nested tracked repositories.
func (s *Server) detectPublicationPathInScope(target detectTarget, absPath string) bool {
	if !filepath.IsAbs(absPath) || target.root == "" {
		return false
	}
	root, err := filepath.Abs(target.root)
	if err != nil || !pathContainedIn(guardRealPath(absPath), guardRealPath(root)) {
		return false
	}
	if s.multiIndexer != nil {
		if owner := s.multiIndexer.RepoForFile(absPath); owner != "" && owner != target.prefix {
			// A linked checkout can itself live inside another tracked repo.
			// Only a repo rooted strictly above the selected root can enclose it.
			parent, ok := s.multiIndexer.RepoRoot(owner)
			return ok && pathContainedIn(root, parent) && !pathContainedIn(parent, root)
		}
	}
	return true
}

func (s *Server) detectPublicationTicket(ctx context.Context, target detectTarget, id string) *mutationReceipt {
	value, _ := s.mutationReceipts.Load(id)
	ticket, ok := value.(*mutationReceipt)
	if !ok {
		return nil
	}
	checkout, incarnation := mutationCheckoutScope(ctx)
	if ticket.checkoutID != checkout || ticket.checkoutIncarnation != incarnation ||
		(ticket.repo != "" && ticket.repo != target.prefix) || !s.detectPublicationPathInScope(target, ticket.path) {
		return nil
	}
	return ticket
}

// Recovery may clear a current-view gap without ever publishing the original
// edit. A checkout's applied generation is a route ID, not its ticket sequence.
func detectTicketStatus(ticket *mutationReceipt) string {
	if ticket == nil {
		return detectPublicationUnavailable
	}
	ticket.mu.RLock()
	defer ticket.mu.RUnlock()
	if !ticket.completed {
		return mutationGraphPending
	}
	result := ticket.result
	switch {
	case ticket.repaired:
		return mutationGraphFailed
	case errors.Is(result.Err, indexer.ErrCheckoutRefreshSuperseded), ticket.graphReason == committedReconcileSuperseded:
		return mutationGraphSuperseded
	case result.Err != nil || !result.Reindexed || result.RequestedGeneration != ticket.generation:
		return mutationGraphFailed
	case !ticket.checkoutScoped && result.AppliedGeneration > ticket.generation:
		return mutationGraphSuperseded
	case !ticket.checkoutScoped && result.AppliedGeneration < ticket.generation:
		return mutationGraphFailed
	default:
		return mutationGraphFresh
	}
}

func waitDetectTicket(ctx context.Context, ticket *mutationReceipt) string {
	if status := detectTicketStatus(ticket); status != mutationGraphPending {
		return status
	}
	select {
	case <-ticket.done:
		return detectTicketStatus(ticket)
	case <-ctx.Done():
		return mutationGraphPending
	}
}
