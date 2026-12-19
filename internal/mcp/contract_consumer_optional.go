package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/review"
)

// bindOptionalContractConsumer runs only at the first actual registry, graph or
// shape read. It never waits for producer progress or scheduler capacity.
func (s *Server) bindOptionalContractConsumer(ctx context.Context, req mcp.CallToolRequest, status *contractConsumerStatus, binding *contractAnalysisContext) error {
	status.consulted = true
	if err := ctx.Err(); err != nil {
		return err
	}
	status.state, status.reason, status.fresh = graphview.StateIncomplete, "no_attachment", false
	status.retryAfter = time.Second
	missing := func(cause error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if status.allowServed {
			return nil
		}
		message := "exact contract analysis has no current attachment"
		if status.retryAfter > 0 {
			message += fmt.Sprintf("; retry after %s", status.retryAfter)
		}
		if cause != nil {
			message += ": " + cause.Error()
		}
		return graphview.NewViewError(graphview.CodeRequiredCapabilityIncomplete, message)
	}
	view := requestViewFromContext(ctx)
	if s.materializer == nil || (view != nil && view.checkoutRouteBuilding) {
		return missing(nil)
	}
	// Repo is a response selector, not a narrower dependency authority.
	cohortReq := req
	args := make(map[string]any, len(req.GetArguments()))
	for key, value := range req.GetArguments() {
		if key != "repo" {
			args[key] = value
		}
	}
	cohortReq.Params.Arguments = args
	repos, err := s.contractConsumerRepos(ctx, cohortReq)
	if err != nil {
		return missing(err)
	}
	var selected *graphview.RepoView
	checkout := ""
	if view != nil {
		selected = view.materialized
		if selected != nil && view.rider != nil {
			checkout = view.rider.CheckoutID
		}
	}
	epoch := s.contractAnalysisRuntime.InputEpoch()
	adopt := func(opened *contractAnalysisContext) {
		// Transfer only resource ownership into the existing deferred placeholder;
		// no mutex/Once is copied, and no local-only context replacement is used.
		binding.views, binding.releaseCohort, binding.cohortOf = opened.views, opened.releaseCohort, opened.cohortOf
		binding.served = status.allowServed
		binding.recovered = opened.recovered
		binding.adoptRegistry(opened)
		status.receiptsUnknown = opened.recovered
		opened.views, opened.releaseCohort = nil, nil
	}
	groups := s.contractConsumerGroups(repos, nil, selected != nil || checkout != "")
	var siblings []indexer.ContractActor
	if len(groups) > 1 {
		siblings = contractGroupActors(checkout, groups)
	}
	// Every group is opened, and every pending one scheduled, before any is
	// found missing.
	parts := make([]*contractAnalysisContext, len(groups))
	fresh := true
	var openErr error
	for i, group := range groups {
		opened, current, groupErr, err := s.optionalContractCohort(ctx, status, selected, checkout, group, epoch, siblings)
		if err != nil {
			for _, part := range parts {
				part.close()
			}
			return err
		}
		parts[i], fresh = opened, fresh && current
		if opened == nil && openErr == nil {
			openErr = groupErr
		}
	}
	if openErr != nil {
		for _, part := range parts {
			part.close()
		}
		return missing(openErr)
	}
	opened := parts[0]
	if len(parts) > 1 {
		opened = mergeContractGroupBindings(parts, &s.contractRegistries)
	}
	adopt(opened)
	if fresh && s.pendingContractSourceEdit(repos, checkout, SessionIDFromContext(ctx)) != nil {
		// The analysis is current for the inputs it can see, but an MCP edit
		// in scope has not reached them yet: a local ACK returns before the
		// watcher patch moves the contract inputs.
		status.state, status.reason, status.fresh = graphview.StateBuilding, "source_edit_pending", false
		return nil
	}
	if fresh {
		status.state, status.reason, status.fresh = graphview.StateComplete, "", true
		status.retryAfter = 0
		return nil
	}
	status.state, status.reason, status.fresh = graphview.StateBuilding, "contract_analysis_pending", false
	return nil
}

// pendingContractSourceEdit returns the done channel of an MCP edit the
// reading session itself admitted to one of repos, on the read's own checkout
// (empty for the primary), that has not yet reported its graph publication, or
// nil when there is none. Until it reports, the contract inputs do not show
// the edit, so analysis of them is not fresh for the caller's own edit. Other
// sessions' pending edits are not consulted: they get the analysis as it
// stands (read-your-writes). Optional and required consumers share this lookup.
func (s *Server) pendingContractSourceEdit(repos []string, checkout, session string) <-chan struct{} {
	if len(repos) == 0 {
		return nil
	}
	var pending <-chan struct{}
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, ok := value.(*mutationReceipt)
		if !ok || receipt.session != session || !slices.Contains(repos, receipt.repo) {
			return true
		}
		if checkout == "" && receipt.checkoutScoped || checkout != "" && receipt.checkoutID != checkout {
			return true
		}
		receipt.mu.RLock()
		completed := receipt.completed
		receipt.mu.RUnlock()
		if !completed {
			pending = receipt.done
			return false
		}
		return true
	})
	return pending
}

// optionalContractCohort opens one cohort's current analysis; otherwise it
// records interest in it and opens its served predecessor. fresh reports a
// current view; a nil binding returns the open error; err is the caller's
// cancellation.
func (s *Server) optionalContractCohort(ctx context.Context, status *contractConsumerStatus, selected *graphview.RepoView, checkout string, repos []string, epoch uint64, siblings []indexer.ContractActor) (binding *contractAnalysisContext, fresh bool, openErr, err error) {
	opened, pending, openErr := s.openContractConsumerBinding(ctx, selected, checkout, repos)
	if openErr == nil {
		return opened, true, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, openErr, err
	}
	actor := indexer.NewContractActor(checkout, repos)
	// Schedule owns the prepared source on every return, including queue-full.
	// Only one lazy initialization exists, so nested consumers cannot reschedule.
	if pending != nil {
		source, sourceErr := indexer.PrepareContractCaptureSource(selected)
		if sourceErr == nil {
			_, scheduleErr := s.contractAnalysisRuntime.Schedule(ctx, indexer.ContractScheduleRequest{Actor: actor, Key: pending.key, Inputs: pending.inputs, Source: source, Epoch: epoch, Siblings: siblings})
			var full *indexer.ContractQueueFullError
			if errors.As(scheduleErr, &full) {
				status.retryAfter = full.RetryAfter
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, openErr, err
	}
	if status.allowServed && s.contractAnalysisRuntime.AcquireLastPublishedCohort != nil {
		previous, _, previousErr := s.openServedPredecessorBinding(ctx, selected, checkout, repos, actor, 0)
		if previousErr == nil {
			return previous, false, nil, nil
		}
	}
	return nil, false, openErr, nil
}

func optionalContractWarning(status *contractConsumerStatus) string {
	if status == nil || !status.consulted {
		return ""
	}
	if status.state == graphview.StateComplete && status.fresh {
		return ""
	}
	if status.state == graphview.StateBuilding {
		return "contract analysis is from an earlier input"
	}
	return "contract analysis has no attachment yet"
}

// The existing minimal status seam is shared with optional impact sections;
// full format/status rider work is a separate increment.
func optionalContractFacts(status *contractConsumerStatus) map[string]any {
	fields := map[string]any{"capability": graphview.CapContracts, "state": status.state, "fresh": status.fresh}
	if status.reason != "" {
		fields["reason"] = status.reason
	}
	if status.receiptsUnknown {
		fields["changed_files_known"] = false
	}
	if status.retryAfter > 0 {
		fields["retry_after"] = int64((status.retryAfter + time.Second - 1) / time.Second)
	}
	return fields
}

func optionalContractReviewGate(status *contractConsumerStatus, impact *contractImpact) reviewGate {
	gate := prReviewContractGate(impact)
	if detail := optionalContractWarning(status); detail != "" && gate.Status == prReviewPass {
		gate.Status, gate.Detail = prReviewWarn, detail
	}
	return gate
}

func optionalContractReviewVerdict(verdict review.Verdict, status *contractConsumerStatus) review.Verdict {
	if optionalContractWarning(status) != "" && verdict == review.VerdictApprove {
		return review.VerdictReview
	}
	return verdict
}
