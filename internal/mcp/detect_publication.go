package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

const detectPublicationUnavailable = "unavailable"

type detectPublicationKey struct{}

// A publication can cover an earlier edit without proving that every
// relation in the current diff is fresh.
type detectPublication struct {
	target    detectTarget
	status    string
	selector  string
	failure   string
	waited    time.Duration
	freshness requestFreshness
	answerBy  time.Time
}

func (p *detectPublication) apply(result map[string]any, graphPending bool) {
	if p == nil {
		return
	}
	result["publication_status"] = p.status
	result["publication_wait_ms"] = p.waited.Milliseconds()
	if p.status == mutationGraphFailed || p.status == mutationGraphSuperseded {
		result["summary"] = "Publication status: " + p.status + "; symbols and impact were not computed"
		if p.failure != "" {
			result["detail"] = p.failure
		}
	}
	if p.status == mutationGraphPending {
		result["detail"] = "Publication is pending. Repeat with the same " + p.selector + " and a later wait_deadline."
	} else if p.status == mutationGraphFresh && graphPending && !p.freshness.requireFresh {
		result["detail"] = `The edit is covered but the graph is still pending. For current symbols, use require_fresh:true, freshness_scope:"relations" and a future RFC3339 wait_deadline.`
	}
}

func detectPublicationRequested(req mcp.CallToolRequest) bool {
	_, receipt := requestRawArg(&req, "after_receipt")
	_, transaction := requestRawArg(&req, "after_transaction")
	return receipt || transaction
}

func invalidDetectArgument(message string) *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeInvalidArgument, Message: message})
}

// Authorization and checkout control precede the wait. No graph lease may
// span it: the route we need can be published while the request is asleep.
func (s *Server) prepareDetectPublication(ctx context.Context, req mcp.CallToolRequest, freshness requestFreshness) (*detectPublication, *mcp.CallToolResult) {
	if req.Params.Name == "change" {
		spec, _ := s.viewFacadeOperation(&req)
		if invalid, _ := s.checkFacadeRequest(ctx, spec, &req); invalid != nil {
			return nil, invalid
		}
		req = s.normalizeFacadeFitRequest(req)
	}
	// Refuse invalid or blocked compositions before spending the publication wait.
	if detectDetailRequested(req) {
		return nil, invalidDetectArgument("saved detection details do not take a publication wait")
	}
	if _, refusal := s.detectIncludes(ctx, req); refusal != nil {
		return nil, refusal
	}
	args := req.GetArguments()
	raw, receipt := args["after_receipt"]
	transaction, batch := args["after_transaction"]
	if receipt == batch {
		return nil, invalidDetectArgument("supply exactly one of after_receipt and after_transaction")
	}
	if batch {
		raw = transaction
	}
	id, _ := raw.(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, invalidDetectArgument("after_receipt or after_transaction must be a non-empty string")
	}
	if freshness.err != nil {
		return nil, invalidDetectArgument(freshness.err.Error())
	}
	target, err := s.resolveDetectTarget(ctx, req)
	if err != nil {
		return nil, invalidDetectArgument(err.Error())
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
		p.selector = "after_transaction"
		p.status, p.failure = s.waitDetectTransaction(waitCtx, target, id)
	} else {
		p.selector = "after_receipt"
		p.status = s.waitDetectReceipt(waitCtx, target, id)
	}
	p.waited = time.Since(started)
	if err := ctx.Err(); err != nil {
		return nil, mcp.NewToolResultError(err.Error())
	}
	if p.status == detectPublicationUnavailable {
		return nil, invalidDetectArgument("this daemon has no usable publication evidence for that ID in the selected repository and checkout. Check the ID and view; after a restart or expiry, run change.detect without after_receipt or after_transaction")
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

// Wait for done, not just completed: the publisher still retires related
// failures and releases its generation lease between those two events.
func waitDetectTicket(ctx context.Context, ticket *mutationReceipt) string {
	if ticket == nil {
		return detectPublicationUnavailable
	}
	select {
	case <-ticket.done:
	case <-ctx.Done():
		return mutationGraphPending
	}
	return ticket.publicationStatus()
}
