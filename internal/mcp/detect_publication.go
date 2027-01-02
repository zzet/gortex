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
	target        detectTarget
	status        string
	selector      string
	id            string
	diskCommitted bool
	failure       string
	waited        time.Duration
	freshness     requestFreshness
	answerBy      time.Time
}

func (p *detectPublication) apply(result map[string]any, graphPending bool) {
	if p == nil {
		return
	}
	result[p.selector] = p.id
	if p.diskCommitted {
		result["disk_status"] = mutationDiskCommitted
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
		result["detail"] = "Publication is pending. Check change.receipt for status without another publication wait, or repeat detection with the same " + p.selector + " and a later wait_deadline."
	} else if p.status == mutationGraphFresh && graphPending && !p.freshness.requireFresh {
		result["detail"] = `The edit is covered but the graph is still pending. For current symbols, use require_fresh:true, freshness_scope:"relations" and a future RFC3339 wait_deadline.`
	}
}

// A strict refusal returns no analysis. Preserve the observed blockers and
// the earlier publication wait, even for clients that only display text.
func (s *Server) detectFreshnessRefusal(label relationFreshness, publication *detectPublication) *mcp.CallToolResult {
	fields := label.consumerFreshnessFields(label.waited)
	publication.apply(fields, false)
	message := label.requireFreshMessage()
	if publication != nil {
		message += "; publication_status: " + publication.status
		if publication.diskCommitted {
			message += "; disk_status: committed (do not repeat the write)"
		}
	}
	if label.workspacePending {
		// The workspace can block this read alongside individual files.
		fields["workspace_relations_pending"] = true
		if w := s.warmupSnapshot(); w.warming() {
			fields["warmup_phase"] = w.phase
			fields["warmup_percent"] = w.percent
		}
	}
	if label.state == "pending" {
		fields["suggestion"] = detectSourceHint
		message += "; " + detectSourceHint
	}
	return mergeFreshnessResultMeta(mcp.NewToolResultError(message), fields)
}

const detectSourceHint = "Use read.file for saved source independently of this wait. Defer graph analysis until the requested tier publishes."

func detectPublicationRequested(req mcp.CallToolRequest) bool {
	_, receipt := requestRawArg(&req, "after_receipt")
	_, transaction := requestRawArg(&req, "after_transaction")
	return receipt || transaction
}

func invalidDetectPublication(message string) *mcp.CallToolResult {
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
		return nil, invalidDetectPublication("this daemon has no usable publication evidence for that ID in the selected repository and checkout. Check the ID and view; after a restart or expiry, run change.detect without after_receipt or after_transaction")
	}
	// Both waitDetectTransaction and commitPublication require committed
	// disk evidence. A graph ticket alone only witnesses publication.
	p.id = id
	p.diskCommitted = batch || !graphFreshnessReceiptID.MatchString(id)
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
