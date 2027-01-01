package mcp

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// SetOverlayManager wires the editor-overlay manager into the MCP
// server. After this call:
//
//   - Every `tools/call` whose session has overlay buffers attached is
//     wrapped with a per-request middleware that constructs a shadow-
//     graph view (`*graph.OverlaidView`) layering the parsed overlay
//     on top of the immutable base graph. The view is attached to the
//     request context; tool handlers read it via `s.readerFor(ctx)`
//     instead of touching `s.graph` directly. The base graph is never
//     mutated, so concurrent sessions — overlay-active or not — see
//     their own consistent view and the file watcher never races on
//     overlay state.
//
//   - The overlay management MCP tools (`overlay_register`,
//     `overlay_push`, `overlay_list`, `overlay_delete`, `overlay_drop`)
//     become live so MCP-native editor extensions can manage overlays
//     without reaching for the parallel `/v1/overlay/*` HTTP surface.
//
// Passing nil leaves the server in pre-overlay behaviour (reads always
// come from the base graph; overlay tools are not registered). Calling
// twice re-registers the overlay tools idempotently.
func (s *Server) SetOverlayManager(mgr *daemon.OverlayManager) {
	s.overlays = mgr
	if mgr == nil {
		return
	}
	s.registerOverlayToolsOnce.Do(func() {
		s.registerOverlayTools()
	})
}

// OverlayManager returns the wired editor-overlay manager, or nil
// when overlay support is disabled for this server instance.
func (s *Server) OverlayManager() *daemon.OverlayManager { return s.overlays }

// wrapToolHandler returns a tool handler decorated with the
// overlay-view middleware. Tool registration helpers (`s.addTool`)
// route every handler through this so the daemon-dispatched path
// (HandleMessage) and the HTTP `CallToolStrict` path get identical
// shadow-graph semantics — the latter bypasses mcp-go's hook surface,
// so handler-level wrapping is the only place that covers both
// transports.
//
// The middleware is non-mutating: it parses the calling session's
// overlay buffers once per request (cached by (sessID, contentHash) in
// s.overlayLayerCache) and attaches the resulting view to ctx via
// WithOverlayView. Tool handlers obtain the active reader via
// s.readerFor(ctx), which returns the view when present and the base
// graph otherwise. Concurrent sessions are isolated by construction
// because no shared state is touched.
//
// When the calling session has no overlay or no overlay manager is
// wired, this is a transparent pass-through (one map lookup, zero
// parsing) — non-overlay traffic pays no cost.
func (s *Server) wrapToolHandler(h mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return s.wrapToolHandlerMode(h, true)
}

// wrapControlToolHandler applies the normal safety, telemetry, logging, and
// response middleware without pre-building the caller's overlay view. Overlay
// lifecycle/simulation handlers compose their own views and must run through
// this path rather than bypassing gates with a bare MCP AddTool.
func (s *Server) wrapControlToolHandler(h mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return s.wrapToolHandlerMode(h, false)
}

func (s *Server) wrapToolHandlerMode(h mcpserver.ToolHandlerFunc, injectOverlay bool) mcpserver.ToolHandlerFunc {
	// Prompt-injection screening sits closest to the handler so it
	// sees the real arguments and the real result (see sanitize.go).
	h = s.sanitizeToolHandler(s.compactControlHandler(h))
	// The hang firewall is the OUTERMOST layer (applied last, at the bottom
	// of this function) so it bounds the whole middleware chain, not just the
	// leaf handler — the overlay build, the freshness sweep, and the response
	// capture below all touch the graph and can block on the same locks.
	return s.boundToolHandler(s.retryFreshSymbolSearch(s.retryProjectedSymbolSource(retryFreshReadReplaced(func(ctx context.Context, req mcp.CallToolRequest) (res *mcp.CallToolResult, retErr error) {
		ctx = s.withGuardRepoRoots(ctx)
		if refusal := hookAnalyzeRefusal(ctx, req); refusal != nil {
			return refusal, nil
		}
		s.noteAcknowledgementMiddleware(ctx)
		callerOwnsProjectionFacts := ctx.Value(requestProjectionFactsKey{}) != nil
		acceptedBefore := 0
		attemptState, _ := ctx.Value(freshSymbolAttemptKey{}).(*freshSymbolAttempt)
		if attemptState != nil {
			acceptedBefore = len(attemptState.accepted)
		}
		terminalPending := func(selected context.Context, request mcp.CallToolRequest, failure error) (*mcp.CallToolResult, error) {
			legacy, _ := s.legacyToolName(&request)
			// Auditing a complete-response replay does not add a data-free
			// pending response to symbol metadata, usages or caller traversals.
			if callerOwnsProjectionFacts || legacy == "get_symbol" || legacy == "get_callers" || legacy == "get_call_chain" || legacy == "find_usages" {
				return nil, nil
			}
			pending, err := s.lateStormTransitionPending(selected, request, failure)
			if pending == nil && err == nil {
				pending, err = s.checkedReadTransitionPending(selected, request)
			}
			if pending != nil && err == nil && attemptState != nil {
				attemptState.accepted = attemptState.accepted[:acceptedBefore]
			}
			return pending, err
		}
		// The instant the call entered the middleware: the origin a mutation's
		// or a fresh request's publication phases are measured from.
		ctx = withToolReceivedAt(ctx, time.Now())
		beginMCPToolCall()
		defer func() {
			endMCPToolCall(s.logger, req.Params.Name)
			s.releaseTransientAnalysisIfIdle()
		}()

		// Last-resort panic firewall around EVERY tool handler. A Go
		// panic in any handler (e.g. when the store surfaces a fatal
		// engine error) would otherwise unwind past the mcp-go server
		// loop and crash the whole daemon — dropping every session's
		// MCP transport, not just the offending call. Convert it to a
		// structured tool error so the panicking tool fails in
		// isolation and the daemon survives. This supersedes the
		// per-handler recover that get_file_summary carried; every
		// tool now gets the same protection.
		defer func() {
			if r := recover(); r != nil {
				if s.logger != nil {
					s.logger.Error("tool handler panic recovered",
						zap.String("tool", req.Params.Name),
						zap.Any("panic", r),
						zap.Stack("stack"))
				}
				res = mcp.NewToolResultError(fmt.Sprintf("tool %q internal error: %v", req.Params.Name, r))
				retErr = nil
			}
		}()
		// The view argument is request context, not a tool parameter: it is
		// read and stripped here so every tool honours it and no handler or
		// schema has to know about it. Stripping precedes reconciliation so
		// the alias matcher cannot rewrite it into a tool's own parameter.
		// The three request-level freshness knobs ride the same seam, for the
		// same reason, and are parsed HERE rather than beside the view policy
		// below for two reasons that both have to hold:
		//   - before reconcileToolParams: no tool declares these names, and
		//     the alias matcher rewrites exactly the keys a tool does not
		//     declare, so reading them later risks reading a request a
		//     spelling heuristic already edited. No SHIPPED tool has a
		//     parameter inside the matcher's edit-distance budget of a knob
		//     today (TestNoToolAliasesTheFreshnessKnobs), so this ordering
		//     buys nothing against the current surface and everything against
		//     the next tool that grows such a parameter;
		//     TestFreshnessKnobsAreReadBeforeParameterReconciliation registers
		//     exactly that collision and fails if the parse moves below.
		//   - before every branch below: a malformed wait_deadline must refuse
		//     for EVERY call shape, including the catalog-only checkout
		//     controls that resolve no view at all and the detect_changes
		//     carve-out that converts a view error into a degraded answer. A
		//     knob the server cannot parse is a request the server does not
		//     understand; answering it anyway is how a caller ends up reading
		//     a stale route it explicitly bounded.
		// The plain facade catalog describes the available tools without
		// consulting a checkout. Identify it before stripping request-level
		// view and capability arguments so explicit requests still take the
		// usual view and scope checks.
		args, _ := req.Params.Arguments.(map[string]any)
		plainFacadeCatalog := req.Params.Name == "capabilities" &&
			(req.Params.Arguments == nil || args != nil && len(args) == 0)
		// Source search picks its lane from the query before the facade runs.
		if refusal := liftSearchTargetQuery(req.Params.Name, args); refusal != nil {
			return refusal, nil
		}
		freshness := takeRequestFreshness(&req)
		if freshness.err != nil {
			return mcp.NewToolResultError(freshness.err.Error()), nil
		}
		requireExactView := freshness.requireExact
		selector, selectorErr := takeViewSelector(&req)
		if selectorErr != nil {
			return mcp.NewToolResultError(selectorErr.Error()), nil
		}
		// The capability contract travels on the same seam and for the same
		// reason: what a caller needs the view to be able to answer is a
		// property of the request, not a parameter of any one tool.
		capabilities, capabilitiesErr := takeCapabilityRequest(&req)
		if capabilitiesErr != nil {
			return mcp.NewToolResultError(capabilitiesErr.Error()), nil
		}
		// Tolerate hallucinated / mistyped parameter names before the
		// handler reads arguments (e.g. "symbol" accepted as "id").
		s.reconcileToolParams(&req)
		// Enforce the session's runtime mode / workflow phase — a hard
		// gate even if the client never re-read tools/list.
		if blocked := s.checkToolGate(ctx, req.Params.Name); blocked != nil {
			return blocked, nil
		}
		if blocked := s.bulkQueryError(req); blocked != nil {
			return blocked, nil
		}
		// Opt-in zero-config: background-index an untracked cwd on the first
		// tool call (GORTEX_AUTOINDEX=1). Cheap getenv + sync.Once on the
		// request path; all real work runs on a background goroutine.
		s.maybeAutoIndexCWD()
		// Every bounded file-summary lookup descended from this tools/call
		// shares one request-local allowance. Overlay preparation and facade
		// forwarding derive child contexts, so the pointer survives both paths;
		// idempotence prevents nested preparation from resetting the budget.
		ctx = withLocalizationFileRequestBudget(ctx)
		// Arm the arg guard's deferred-rider slot: the guard runs inside the
		// handler chain, but its warn rider must attach AFTER the decorators
		// below (see attachPendingArgGuardRider).
		ctx = withArgGuardRiderSlot(ctx)
		// Repository lifetime for this request, taken BEFORE anything resolves
		// a view so it also covers selection and materialization.
		//
		// The generation lease a materialized view holds is a different
		// guarantee: it stops a payload generation from being RETIRED. It says
		// nothing about the owner of the repository underneath, whose
		// finalization is followed by a physical purge of that repository's
		// payload — which is why an unrouted request (the base corpus answers,
		// and no view is materialized at all) held no repository lifetime
		// whatsoever, and that is the shape most tool calls have.
		//
		// Released on handler return, and joined by every worker the handler
		// leaves running behind it (handoffRequestView below), so the owner
		// cannot finalize under a detached reader either.
		scope, bareFences, admissionErr := s.acquireBareOwnerReadScope(ctx)
		if admissionErr != nil {
			return mcp.NewToolResultError(admissionErr.Error()), nil
		}
		ctx = withRequestRepositoryScope(ctx, scope)
		defer scope.Release()
		// Which view answers this request: the selector the caller named, the
		// checkout its cwd sits in, or the base corpus. Resolved before the
		// overlay so a session's editor buffers layer on top of whatever
		// answers here. The lease the materialized view holds is released
		// with the request, on the same lifecycle that discards the overlay.
		// A facade call is lowered to its legacy name once here; both of the
		// gates below read that name rather than resolving it twice.
		legacyName, _ := s.legacyToolName(&req)
		var change changeView // zero for every other tool
		if legacyName == changeToolName {
			var changeErr error
			if change, changeErr = s.changeRequestView(ctx, req, selector); changeErr != nil {
				return changeErrorResult(ctx, "", changeErr)
			}
			selector = change.selector
		}
		ctx = withPendingSymbolCapture(ctx, legacyName)
		auditedProjectionRead := auditedProjectionReadRetry(legacyName, req)
		controlOperation := checkoutControlOperationName(legacyName)
		var batch *batchRequest
		if legacyName == "batch_edit" {
			var refusal *mcp.CallToolResult
			ctx, batch, refusal = s.withBatchRequest(ctx, &req)
			if refusal != nil {
				return refusal, nil
			}
			if s.isBatchContinuation(batch) {
				controlOperation = "mutation_status"
				ctx = context.WithValue(ctx, batchContinuationKey{}, true)
			}
		}
		if controlOperation != "" && !change.unbound {
			control, controlErr := s.resolveCheckoutControlScope(change.from(ctx), selector, &req)
			if controlErr != nil {
				return mcp.NewToolResultError(controlErr.Error()), nil
			}
			ctx = withCheckoutControl(ctx, control)
		}
		// Catalog authority that needs no view at all: a recovery or receipt
		// read that must stay reachable while publication is pending, and the
		// tools that must not be hostage to the binding they exist to fix.
		viewless := plainFacadeCatalog || change.unbound || catalogOnlyCheckoutControl(controlOperation) || viewlessCatalogTool(legacyName)
		if !plainFacadeCatalog && !change.unbound && controlOperation != "mutation_status" && legacyName != "explain_view" {
			excluded, err := s.checkBareOwnerSelection(change.from(ctx), selector, req, bareFences)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			ctx = withBareOwnerExclusions(ctx, excluded)
		}
		if controlOperation == "detect_changes" && detectPublicationRequested(req) {
			publication, refusal := s.prepareDetectPublication(ctx, req, freshness)
			if refusal != nil {
				return refusal, nil
			}
			ctx = context.WithValue(ctx, detectPublicationKey{}, publication)
			// An explicit route wait spends only what remains of the same bound.
			freshness = publication.freshness
			viewless = viewless || publication.status != mutationGraphFresh
		}
		ctx = s.withMutationPublicationStamps(ctx, req.Params.Name)
		var view *requestView
		var forward *batchForward
		if !viewless {
			byteCtx, byteView, releaseByte, byteRefusal := s.prepareByteEditAuthority(ctx, &req, selector, freshness, capabilities, batch)
			if byteRefusal != nil {
				return byteRefusal, nil
			}
			if batch != nil && batch.mode == batchExecute {
				forward = &batchForward{catalog: ctx, releaseByte: releaseByte}
				defer forward.close()
			} else {
				defer releaseByte()
			}
			ctx, view = byteCtx, byteView
		}
		if !viewless && view == nil {
			var viewErr error
			view, viewErr = s.resolveSourceRequestView(ctx, selector, &req, legacyName, freshness, capabilities)
			if view == nil && viewErr == nil {
				// Only this selection may serve a linked checkout's withdrawn
				// working tree, and only to the reads that bind projections.
				selectCtx := s.withLinkedPendingRead(ctx, &req, legacyName, freshness, capabilities)
				policy := s.requestViewPolicy(&req, freshness)
				policy.strictRelations = strictRelationRequest(legacyName, freshness)
				view, viewErr = s.resolveRequestView(change.from(selectCtx), selector, policy)
			}
			if viewErr != nil {
				control := checkoutControlFromContext(ctx)
				allowFileOnly := !requireExactView && (controlOperation == "detect_changes" || controlOperation == changeToolName)
				if !allowFileOnly || control == nil || !control.CheckoutScoped {
					return freshnessRefusalResult(viewErr), nil
				}
				// A pending graph cannot certify symbol impact. The detect and
				// change handlers can still report this checkout's Git file
				// changes, explicitly incomplete, without substituting the
				// primary's working tree.
				view, _ = viewFallback(false, graphview.NewViewRider(control.Selector), viewErr)
				view.rider.CheckoutID = control.Checkout.CheckoutID
				view.rider.GraphID = control.GraphID
			}
		}
		if view != nil {
			view.selectedAutomatically = selector.Kind == graphview.SelectorAuto
			view.requestedSelector = selector
			view.sourceCapabilities = capabilities
			ctx = withRequestView(ctx, view)
			if forward != nil {
				forward.view = view
			} else {
				defer view.close()
			}
		}
		// The selected route identifies whether this handler writes the view
		// store. File-only canonical edits never announce a store writer.
		ctx, releaseWriteIntent := s.withSourceMutationWriteIntent(ctx, legacyName)
		if forward != nil {
			forward.releaseIntent = releaseWriteIntent
		} else {
			defer releaseWriteIntent()
		}
		indexer.StampPublicationPhase(ctx, indexer.PublicationViewResolved)
		// Tell the deadline firewall what this call is reading and what
		// repositories it is admitted to. If it stops waiting for this handler
		// — its deadline fired, or the client hung up — the handler keeps
		// running and keeps reading through both, so the firewall joins them
		// on the abandoned goroutine's behalf and says so in its answer
		// instead of leaving a silent pin. It is published even for an
		// unrouted call, which has no view but does hold a repository scope.
		// Publishing is a no-op when no firewall frame is above us (an
		// unbounded call).
		noteRetainedRequest(ctx, view, scope)
		dedicated := view != nil && view.dedicatedRead != nil
		if dedicated {
			ctx = context.WithValue(ctx, freshSymbolDeadlineKey{}, view.freshnessOutcome().deadline)
			var release func()
			ctx, release = s.captureExplicitFreshness(ctx, req)
			if release == nil {
				return mcp.NewToolResultError(exactnessWithdrawnRefusal(baseChangedFallbackReason).Error()), nil
			}
			defer release()
		}
		ctx = withConsumerWaitDeadline(ctx, legacyName, freshness)
		if !dedicated {
			if refusal := s.awaitWatchedFreshness(ctx, legacyName, req, freshness); refusal != nil {
				return refusal, nil
			}
		}
		ctx = projectedReadBudgetAfterFreshness(ctx)
		if requireExactView && view != nil && view.rider != nil && !view.rider.Exact {
			return mcp.NewToolResultError(graphview.NewViewError(graphview.CodeViewBuilding,
				"the requested exact checkout view is unavailable; retry after publication; no fallback was served").Error()), nil
		}
		// Approved source tools serialize with the selected checkout's index
		// coordinator. The lease does not invalidate or rebuild for dry runs;
		// the shared disk-commit and reindex helpers perform those steps.
		mutationCtx, releaseMutation, mutationErr := s.prepareRoutedViewMutation(ctx, &req, selector, s.requestViewPolicy(&req, freshness))
		if mutationErr != nil {
			return mutationErr, nil
		}
		ctx = mutationCtx
		// Admission may have selected the view again (a route that moved
		// between selection and admission); what follows reads that one.
		if reselected := requestViewFromContext(ctx); reselected != nil {
			view = reselected
		}
		if forward != nil {
			forward.releaseMutation = releaseMutation
			if checkoutMutationFromContext(ctx) != nil {
				ctx = context.WithValue(ctx, batchForwardKey{}, forward)
			}
		} else {
			defer releaseMutation()
		}
		if refused := s.refuseRoutedViewMutation(ctx, req.Params.Name); refused != nil {
			return refused, nil
		}
		if !viewless {
			var contractRefusal *mcp.CallToolResult
			ctx, contractRefusal = s.prepareContractConsumer(ctx, req, freshness, capabilities)
			if contractRefusal != nil {
				return contractRefusal, nil
			}
			if binding := contractAnalysisFromContext(ctx); binding != nil {
				defer binding.close()
			}
		}
		// What the view can answer, checked against what this operation
		// needs, before the handler runs — a thin view must refuse rather
		// than answer thinly and look complete doing it.
		if !viewless {
			if refused := s.evaluateRequestCapabilities(ctx, &req, capabilities); refused != nil {
				return refused, nil
			}
		}
		if injectOverlay && !viewless && view.acceptsBufferOverlay() {
			var err error
			ctx, _, err = s.prepareOverlayRequest(ctx)
			if err != nil {
				if ctxErr := requestContextError(ctx, err); ctxErr != nil {
					return nil, ctxErr
				}
				// Drift and ownership failures surface as structured tool
				// errors so the client can refresh and resubmit without a
				// transport-level failure.
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		if legacyName == "graph_stats" {
			if err := checkBareOwnerAggregate(ctx, bareFences, true); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		if status := contractConsumerStatusFromContext(ctx); status != nil && status.mode == contractConsumerRequired && OverlayViewFromContext(ctx) != nil {
			return mcp.NewToolResultError(graphview.NewViewError(graphview.CodeRequiredCapabilityIncomplete,
				"accepted contract analysis does not certify unpublished editor buffers").Error()), nil
		}
		// Warmup fast path: when the daemon is still warming up and
		// this is a graph-querying tool, the handler still runs (so
		// the caller gets a best-effort partial answer from the part
		// of the graph indexed so far) and the result is decorated
		// with a structured `warming` block — flag + real progress
		// percentage + phase + message. Graph-independent tools are
		// untouched; a ready daemon is a transparent pass-through.
		// See warmup_fastpath.go.
		env, warming := s.checkWarmupFastPath(req.Params.Name)
		// Retrieval query logging: time the call and install a
		// result-count holder so handlers can report an exact count
		// (the logger falls back to parsing the response otherwise).
		logQuery := s.queryLog.shouldLog(req.Params.Name)
		var qStart time.Time
		if logQuery {
			ctx, _ = withResultCount(ctx)
			qStart = time.Now()
		}
		if s.contractAnalysisRuntime != nil && lateExactnessRefusalIsSafe(req.Params.Name) {
			ctx = withContractCoreReadErrors(ctx)
		}
		indexer.StampPublicationPhase(ctx, indexer.PublicationHandlerStarted)
		projectionTool := req.Params.Name
		if legacyName == "get_file_summary" || (legacyName == "get_callers" || legacyName == "get_call_chain") && auditedProjectionRead {
			// The normalized facade leaf and outer final validation must own
			// the same attempt-local facts, not two unrelated context values.
			projectionTool = legacyName
		}
		ctx = withProjectedReadToolFacts(ctx, projectionTool)
		ctx, releaseExplicitFreshness := s.captureExplicitFreshness(ctx, req)
		if releaseExplicitFreshness != nil {
			defer releaseExplicitFreshness()
		}
		ctx = s.captureToolFreshness(ctx)
		if legacyName == "diff_context" || req.Params.Name == "diff_context" {
			ctx = withDiffContextTrimHint(ctx)
		}
		ctx = withExplicitBudget(ctx, req)
		if req.Params.Name == "explore" && explicitBudget(ctx, req) > 0 {
			ctx = withExploreTaskBudgetMarker(ctx)
		}
		if !dedicated {
			ctx, req = s.reserveToolFreshnessBudget(ctx, req.Params.Name, req)
		}
		// A fresh relation read reads only while no indexed file is half
		// replaced, and is voided if a replacement began or ended during it
		// (fresh_read_replace_guard.go).
		var replaceGuard *freshReadGuard
		var replaceIDs, replaceFiles []string
		if dedicated || freshReadReplaceGuarded(ctx, legacyName, req, freshness) {
			var baseRepo string
			if dedicated {
				// Only the named BASE reader excludes sibling repositories. AUTO
				// still proves the entire corpus, even for one explicit symbol.
				baseRepo = baseNarrowedRepoPrefix(view)
			} else {
				_, replaceIDs, replaceFiles = freshnessTargets(legacyName, req)
			}
			guard, pending, waitErr := s.awaitQuietReplace(ctx, freshness.effectiveDeadline(time.Now(), ctx),
				s.freshReadDependencyFiles(ctx, replaceIDs, replaceFiles), baseRepo)
			if waitErr != nil {
				return nil, waitErr
			}
			if pending != nil {
				return pending, nil
			}
			replaceGuard = guard
			if probe := freshReadReplaceProbe; probe != nil && replaceGuard != nil {
				probe()
			}
		}
		if view != nil && len(view.pendingGraphProjectionKeys) > 0 {
			ctx = withRequestProjectionFacts(ctx)
		}
		// Resolve direct selectors only inside the guard. Facades do this at
		// their normalized leaf. A recoverable miss needs the same overlap
		// and owner checks as a hit: repository eviction can hide a target.
		var hErr error
		if dedicated && req.Params.Name == legacyName {
			res, hErr = s.bindDedicatedRelations(ctx, view.dedicatedRead, &req)
		}
		if res == nil && hErr == nil {
			if dedicated {
				ctx, req = s.reserveToolFreshnessBudget(ctx, req.Params.Name, req)
			}
			walkCtx, refuseParked := withFreshImpactWalks(ctx, legacyName, req, freshness)
			res, hErr = s.invokeAcknowledgedLeaf(walkCtx, req, h)
			res = refuseParked(res, hErr)
		}
		// A refusal carries no answer to tear, so it stands. Audited reads
		// with a projection allowance are checked later, once their own
		// ownership checks have passed (below).
		_, replaceAllowance := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
		replaceAudited := auditedProjectionRead && replaceAllowance
		if replaceGuard != nil && !replaceAudited && hErr == nil && (res == nil || !res.IsError) &&
			replaceGuard.overlapped(s.freshReadDependencyFiles(ctx, replaceIDs, replaceFiles)) {
			if dedicated {
				return freshReadReplacePending(view.freshnessOutcome().waited), nil
			}
			return nil, errFreshReadReplaced
		}
		if dedicated && hErr == nil && res != nil && !res.IsError {
			if err := s.validateDedicatedRelations(ctx, view, req); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if view.dedicatedRead.guidance {
				return res, nil
			}
		}
		if hErr == nil && res != nil && !res.IsError && lateExactnessRefusalIsSafe(req.Params.Name) {
			if err := contractCoreReadError(ctx); err != nil {
				res = s.metadataReadError(ctx, req, err)
			}
		}
		if status := contractConsumerStatusFromContext(ctx); status != nil && hErr == nil && res != nil &&
			(status.mode == contractConsumerRequired || status.consulted) {
			binding := contractAnalysisFromContext(ctx)
			// Default optional absence leaves the core answer useful. Once a payload
			// was read (or exact policy failed), its checked failure cannot be hidden.
			if binding != nil && (status.mode == contractConsumerRequired || len(binding.views) > 0 || binding.lazyErr != nil) {
				if err := binding.validate(ctx); err != nil {
					res = s.metadataReadError(ctx, req, err)
				}
			}
		}
		for view != nil && view.sourceFallback != nil {
			view = view.sourceFallback
			ctx = withRequestView(ctx, view)
		}
		// require_exact, a second time. The gate above runs before the handler
		// and can only see the substitutions SELECTION made; an answer that
		// was selected exactly can still stop being exact while it is being
		// assembled, and until this ran that outcome was answered with
		// exact:false + a fallback_reason to a caller that had asked never to
		// receive one. See refuseWithdrawnExactness.
		if hErr == nil {
			s.markWorktreeRouteBehind(ctx, req.Params.Name, view)
			if refused := s.refuseWithdrawnExactness(req.Params.Name, requireExactView, view); refused != nil {
				noteFreshSymbolWithdrawal(ctx, view, res)
				// A late refusal is still a call that RAN, unlike every other
				// refusal in this middleware, so the two ledgers that count
				// calls rather than answers are booked here before the return.
				// Without this a refused call vanishes from usage telemetry and
				// from the query log, both of which counted it before the gate
				// existed. The retrieval savings ledger and the response ring
				// are deliberately not booked: there is no answer to save
				// against and nothing to re-cut, exactly as for the
				// pre-handler gate above.
				s.recorder.Record("mcp_tool_call", req.Params.Name)
				if logQuery {
					// hErr is nil and the result carries IsError, which is what
					// queryLogger.record reads to log the call as not-OK.
					s.queryLog.record(s, ctx, req, refused, nil, qStart)
				}
				return refused, nil
			}
		}
		if hErr == nil && res != nil && !res.IsError && !auditedProjectionRead {
			res, hErr = s.commitFreshSymbolPage(ctx, res, req.Params.Name, view)
			if state, _ := ctx.Value(freshSymbolAttemptKey{}).(*freshSymbolAttempt); state != nil && state.withdrawn {
				s.recorder.Record("mcp_tool_call", req.Params.Name)
				if logQuery {
					s.queryLog.record(s, ctx, req, res, hErr, qStart)
				}
				return res, hErr
			}
		}
		// Book the retrieval half of the savings ledger for a DIRECT legacy
		// call. Facade calls do not reach here under their legacy name — the
		// facade holds the unwrapped handler (prepareTool) and books in
		// invokeFacadeSpec — and facade names are not in the allow-list, so
		// the two paths cannot double-count.
		if hErr == nil {
			if auditedProjectionRead {
				retrieved := res
				afterFreshSymbolAcceptance(ctx, func() { s.recordRetrievalSavings(ctx, req.Params.Name, retrieved) })
			} else {
				s.recordRetrievalSavings(ctx, req.Params.Name, res)
			}
		}
		// Opt-in usage telemetry: count this tool invocation by name only —
		// never arguments or results. nil-safe, consent-gated, and fail-silent,
		// so a disabled or absent recorder adds nothing to the dispatch path.
		s.recorder.Record("mcp_tool_call", req.Params.Name)
		if logQuery {
			s.queryLog.record(s, ctx, req, res, hErr, qStart)
		}
		if hErr == nil {
			res = ensureExplicitJSONPayload(ctx, req.Params.Name, req, res)
		}
		var isTextReadResp bool
		if warming && hErr == nil {
			fitReqForWarming := s.normalizeFacadeFitRequest(req)
			activeWarmView := requestViewFromContext(ctx)
			if activeWarmView == nil {
				activeWarmView = view
			}
			isTextReadResp = res != nil && !res.IsError && ((activeWarmView != nil && activeWarmView.textReadResponse) ||
				((fitReqForWarming.Params.Name == "read_file" || fitReqForWarming.Params.Name == "search_text") &&
					s.useTextReadFormat(ctx, fitReqForWarming) && looksLikeRenderedTextReadOrSearch(res)))
			if cappedExploreTaskMarked(ctx) {
				// Marked capped task: keep the warming envelope typed in
				// meta instead of wrapping/escaping or merging it into
				// content, which would break the caller's byte cap.
				res = mergeResultMeta(res, map[string]any{"warming": env})
			} else if isTextReadResp {
				res = decorateTextResultWithWarming(res, env)
			} else {
				res = decorateResultWithWarming(res, env)
			}
		}
		// Inline freshness: when a file-reading tool returns content for a
		// file that has changed on disk since it was indexed, attach a
		// small `freshness` block so the agent knows the graph view may lag
		// the working tree. Omitted (zero cost) for the common fresh case.
		if hErr == nil {
			if auditedProjectionRead && res != nil && !res.IsError && !requireExactView {
				if pending, err := terminalPending(ctx, req, nil); pending != nil || err != nil {
					return pending, err
				}
			}
			if auditedProjectionRead && res != nil && !res.IsError && retryAfterCheckedProjectionChange(ctx) {
				return nil, errProjectedSourceMoved
			}
			var freshnessErr error
			res, freshnessErr = s.decorateToolFreshnessChecked(ctx, req.Params.Name, req, res)
			if freshnessErr != nil {
				if auditedProjectionRead && !requireExactView {
					if pending, err := terminalPending(ctx, req, freshnessErr); pending != nil || err != nil {
						return pending, err
					}
				}
				if auditedProjectionRead && (retryAfterCheckedProjectionChange(ctx) || s.retryAfterLateFileReadProjectionChange(ctx, req, freshnessErr)) {
					return nil, errProjectedSourceMoved
				}
				res = s.metadataReadError(ctx, req, freshnessErr)
			}
			// Which view answered rides in that same block: a response that
			// came from somewhere other than the base — or fell back to it —
			// must say so where the caller already looks for provenance.
			res = s.attachViewRider(ctx, res)
			res = s.attachCheckoutControlScope(ctx, res)
			res = decorateContractConsumerResult(ctx, res)
		}
		// These nonpaginated reads commit their existing bookkeeping buffer
		// only after the last ownership check, including decorator-time I/O.
		if auditedProjectionRead && hErr == nil && res != nil && !res.IsError {
			if view != nil && view.linkedSymbolSource != nil && !s.validateLinkedSymbolSource(ctx, view) {
				return linkedSymbolSourcePending(), nil
			}
			if err := validateRequestProjections(ctx); err != nil {
				if !requireExactView {
					if pending, pendingErr := terminalPending(ctx, req, err); pending != nil || pendingErr != nil {
						return pending, pendingErr
					}
				}
				if retryAfterCheckedProjectionChange(ctx) || s.retryAfterLateFileReadProjectionChange(ctx, req, err) {
					return nil, errProjectedSourceMoved
				}
				res = s.metadataReadError(ctx, req, annotateProjectionReadRefusal(projectionReadFinal, projectionOwnerLive, err))
			} else if replaceGuard != nil && replaceAudited &&
				replaceGuard.overlapped(s.freshReadDependencyFiles(ctx, replaceIDs, replaceFiles)) {
				// The answer passed every ownership check but a replace window
				// overlapped it: replay through the allowance, which also
				// discards this attempt's accepted projections. The replay
				// waits for the re-index under a projection window of its own.
				rearmProjectedReadBudget(ctx)
				return nil, errProjectedSourceMoved
			} else {
				res, hErr = s.commitFreshSymbolPage(ctx, res, req.Params.Name, view)
			}
		}
		// The arg guard's warn rider lands here — after the warming and
		// freshness decorators, both of which rebuild the text result from
		// Content[0] and would drop a rider block attached any earlier. This
		// is what keeps the unknown-option signal alive on the case it
		// exists for: a drifted file mid-edit carrying both riders.
		if hErr == nil {
			if explicitJSONRequested(req) {
				res = s.attachExplicitJSONCorrectnessSignals(ctx, res)
			} else {
				res = s.attachPendingArgGuardRider(ctx, res)
				res = attachBareOwnerExclusionNote(ctx, res)
			}
		}
		// Capture large successful responses into the session ring so
		// the post-filter tools can re-cut them without re-querying.
		if hErr == nil {
			s.captureResponse(ctx, req.Params.Name, res)
		}
		// One-shot momentum note: after many read calls in one session,
		// remind the agent that what it already holds is citeable
		// (momentum.go). No-op for non-read tools and error results.
		if hErr == nil {
			// Keep facade counting, but route both file-read entry points alike.
			momentumTool := req.Params.Name
			if legacyName == "read_file" {
				momentumTool = legacyName
			}
			res = s.maybeAttachMomentumNote(ctx, momentumTool, res)
			res = separateExplicitJSONDiagnostics(req, res)
			fitReq := s.normalizeFacadeFitRequest(req)
			_, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget)
			activeView := requestViewFromContext(ctx)
			if activeView == nil {
				activeView = view
			}
			if reserved || reviewPackWithTiers(fitReq) || (activeView != nil && activeView.rider != nil && (isRoutedPaginatedTool(fitReq.Params.Name) || activeView.textReadResponse)) || (warming && isTextReadResp) {
				res = s.fitToolFreshnessBudgetForServer(ctx, fitReq, res)
			}
			res = fitExplicitWrappedTextBudget(ctx, req, res)
			res = guardExploreTaskExplicitBudget(ctx, req, res)
		}
		return res, hErr
	}))))
}

// ExplicitJSONRequestedArgs reports whether args explicitly asks for JSON
// output without overriding it via compact: true. Facade calls resolve compact
// and format across facade containers in normalizeFacadeArguments order;
// legacy (non-facade) calls inspect top-level keys only.
func ExplicitJSONRequestedArgs(args map[string]any, facade bool) bool {
	if len(args) == 0 {
		return false
	}
	var (
		compact bool
		format  string
	)
	apply := func(m map[string]any) {
		if m == nil {
			return
		}
		if v, ok := m["compact"].(bool); ok {
			compact = v
		}
		if v, ok := m["format"].(string); ok {
			format = v
		}
	}
	if facade {
		for _, key := range []string{"arguments", "options", "source", "context", "guard", "output"} {
			if sub, ok := args[key].(map[string]any); ok {
				apply(sub)
			}
		}
	}
	apply(args)
	if compact {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(format), "json")
}

// MetaKeyDefaultFormat marks a tools/call params._meta envelope when the CLI
// injected format:"json" from its flag/relay default rather than from an
// explicit user request. Handlers that default to JSON still receive
// format:"json", while explicit-JSON enforcement ignores the implicit default.
const MetaKeyDefaultFormat = "gortex_default_format"

func hasDefaultFormatMeta(req mcp.CallToolRequest) bool {
	if req.Params.Meta == nil || len(req.Params.Meta.AdditionalFields) == 0 {
		return false
	}
	v, _ := req.Params.Meta.AdditionalFields[MetaKeyDefaultFormat].(bool)
	return v
}

func explicitJSONRequested(req mcp.CallToolRequest) bool {
	if hasDefaultFormatMeta(req) {
		return false
	}
	return ExplicitJSONRequestedArgs(req.GetArguments(), isFacadeToolName(req.Params.Name))
}

type explicitBudgetKey struct{}

func explicitBudgetFromReq(req mcp.CallToolRequest) int {
	// Resolve explicit max_bytes / max_tokens across top-level and facade output
	// container so outer facade middleware sees output:{max_bytes:...} before
	// reserveToolFreshnessBudget mutates req["max_bytes"].
	if isFacadeToolName(req.Params.Name) {
		if output, ok := req.GetArguments()["output"].(map[string]any); ok {
			_, bytesInOut := output["max_bytes"]
			_, tokensInOut := output["max_tokens"]
			if bytesInOut || tokensInOut {
				merged := maps.Clone(output)
				if v, exists := req.GetArguments()["max_bytes"]; exists {
					merged["max_bytes"] = v
				}
				if v, exists := req.GetArguments()["max_tokens"]; exists {
					merged["max_tokens"] = v
				}
				probe := req
				probe.Params.Arguments = merged
				probe.Params.RawArguments = nil
				req = probe
			}
		}
	}
	source, _ := resolveBudgetSource(req)
	if source != budgetSourceBytes && source != budgetSourceTokens {
		return 0
	}
	return effectiveBudget(req)
}

func withExplicitBudget(ctx context.Context, req mcp.CallToolRequest) context.Context {
	return context.WithValue(ctx, explicitBudgetKey{}, explicitBudgetFromReq(req))
}

// explicitBudget returns the effective byte cap only when the caller
// explicitly supplied max_bytes or max_tokens. Reads the pre-reservation cap
// captured in ctx so reserveToolFreshnessBudget's temporary reduction does not
// prematurely truncate or misclassify default-budget calls as explicit.
func explicitBudget(ctx context.Context, req mcp.CallToolRequest) int {
	if recorded, ok := ctx.Value(explicitBudgetKey{}).(int); ok {
		return recorded
	}
	return explicitBudgetFromReq(req)
}

// exploreTaskBudgetMarkerKey carries the request-local *bool set only by a
// capped non-localize explore(task) leaf; replays/localize never set it.
type exploreTaskBudgetMarkerKey struct{}

func withExploreTaskBudgetMarker(ctx context.Context) context.Context {
	return context.WithValue(ctx, exploreTaskBudgetMarkerKey{}, new(bool))
}

func markCappedExploreTask(ctx context.Context) {
	if marker, ok := ctx.Value(exploreTaskBudgetMarkerKey{}).(*bool); ok && marker != nil {
		*marker = true
	}
}

func cappedExploreTaskMarked(ctx context.Context) bool {
	marker, ok := ctx.Value(exploreTaskBudgetMarkerKey{}).(*bool)
	return ok && marker != nil && *marker
}

// ensureExplicitJSONPayload guarantees Content[0] is valid JSON on non-error
// results when JSON was explicitly requested. When StructuredContent is already
// present, it is marshaled directly instead of wrapping visible prose; prose-
// only handlers fall back to {"tool":...,"format":"text","text":...} fitted to
// any caller-supplied byte budget.
func ensureExplicitJSONPayload(ctx context.Context, toolName string, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError || !explicitJSONRequested(req) {
		return res
	}
	text, ok := singleTextContent(res)
	if !ok || json.Valid([]byte(text)) {
		return res
	}
	var body []byte
	if res.StructuredContent != nil {
		if raw, ok := res.StructuredContent.(json.RawMessage); ok && json.Valid(raw) {
			body = raw
		} else if encoded, err := json.Marshal(res.StructuredContent); err == nil && json.Valid(encoded) {
			body = encoded
		}
	}
	if len(body) == 0 {
		envelope := map[string]any{
			"tool":   toolName,
			"format": "text",
			"text":   text,
		}
		if budget := explicitBudget(ctx, req); budget > 0 {
			if fitted, ok := fitWrappedTextJSON(envelope, budget); ok {
				body = fitted
			} else {
				// Even an empty "text" value exceeds the caller's cap; emit
				// the minimal truncated skeleton instead of the full untrimmed text.
				envelope["text"] = ""
				envelope[budgetTruncatedKey] = true
				if minimal, err := json.Marshal(envelope); err == nil {
					body = minimal
				}
			}
		}
		if len(body) == 0 {
			encoded, err := json.Marshal(envelope)
			if err != nil {
				return res
			}
			body = encoded
		}
	}
	out := *res
	out.Content = append([]mcp.Content(nil), res.Content...)
	out.Content[0] = mcp.NewTextContent(string(body))
	return &out
}

// fitWrappedTextJSON trims the string "text" field of a {"format":"text",...}
// JSON envelope so its marshaled bytes fit within budget without dropping the
// entire answer. Returns (nil, false) when fields is not a text wrapper or even
// an empty "text" value exceeds budget.
func fitWrappedTextJSON(fields map[string]any, budget int) ([]byte, bool) {
	if budget <= 0 || fields == nil {
		return nil, false
	}
	if format, _ := fields["format"].(string); format != "text" {
		return nil, false
	}
	rawText, ok := fields["text"].(string)
	if !ok {
		return nil, false
	}
	if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
		return encoded, true
	}
	cloned := maps.Clone(fields)
	cloned[budgetTruncatedKey] = true
	cloned["text"] = ""
	emptyBytes, err := json.Marshal(cloned)
	if err != nil || len(emptyBytes) > budget {
		return nil, false
	}
	lo, hi := 0, len(rawText)
	best := emptyBytes
	for lo < hi {
		mid := (lo + hi + 1) / 2
		for mid > lo && !utf8.RuneStart(rawText[mid]) {
			mid--
		}
		if mid == lo {
			break
		}
		cloned["text"] = rawText[:mid]
		candidate, mErr := json.Marshal(cloned)
		if mErr == nil && len(candidate) <= budget {
			lo = mid
			best = candidate
		} else {
			hi = mid - 1
		}
	}
	return best, true
}

// attachExplicitJSONCorrectnessSignals merges arg-guard ignored options and
// bare-owner repository exclusions directly into the visible Content[0] JSON
// payload so agents see incompleteness and ignored-option warnings even on
// MCP hosts that never surface _meta.
func (s *Server) attachExplicitJSONCorrectnessSignals(ctx context.Context, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError {
		return res
	}
	pending := pendingArgGuardRider(ctx)
	hasIgnored := pending != nil && (pending.ignored != "" || pending.text != "")
	excluded := bareOwnerExclusions(ctx)
	if !hasIgnored && len(excluded) == 0 {
		return res
	}
	if cappedExploreTaskMarked(ctx) && hasIgnored {
		// Marked capped task: only the ignored-option rider moves to
		// diagnostics (screened inside attachPendingArgGuardRider);
		// exclusions below still merge visibly into the JSON body.
		res = s.attachPendingArgGuardRider(ctx, res)
		if pending.text == "" {
			res = appendResultDiagnostics(res, pending.ignored)
		}
		hasIgnored = false
		if len(excluded) == 0 {
			return res
		}
	}
	text, ok := singleTextContent(res)
	if !ok || !json.Valid([]byte(text)) {
		// Defensive fallback if Content[0] is unexpectedly non-JSON.
		res = s.attachPendingArgGuardRider(ctx, res)
		return attachBareOwnerExclusionNote(ctx, res)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(text), &obj); err != nil || obj == nil {
		var decoded any
		if uErr := json.Unmarshal([]byte(text), &decoded); uErr != nil {
			return res
		}
		obj = map[string]any{"results": decoded}
	}
	if hasIgnored {
		if _, taken := obj["ignored_options"]; !taken {
			if pending.ignored != "" {
				obj["ignored_options"] = pending.ignored
			} else {
				obj["ignored_options"] = pending.text
			}
		}
	}
	applyBareOwnerExclusionsJSON(obj, excluded)
	body, err := json.Marshal(obj)
	if err != nil {
		return res
	}
	out := rebuildTextResult(res, string(body))
	if hasIgnored && s.sanitizeInjection {
		if hits := detectInjection(pending.text); len(hits) > 0 {
			if out.Meta == nil || out.Meta.AdditionalFields["gortex_security"] == nil {
				if out.Meta != nil {
					cloned := &mcp.Meta{
						ProgressToken:    out.Meta.ProgressToken,
						AdditionalFields: maps.Clone(out.Meta.AdditionalFields),
					}
					out.Meta = cloned
				}
				annotateSecurityMeta(out, nil, hits)
			}
		}
	}
	return out
}

// fitExplicitWrappedTextBudget re-fits a wrapped {"format":"text",...} JSON
// response if post-handler decorators (warming, freshness, correctness signals)
// pushed it past a caller-supplied max_bytes / max_tokens cap.
func fitExplicitWrappedTextBudget(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError || !explicitJSONRequested(req) {
		return res
	}
	budget := explicitBudget(ctx, req)
	if budget <= 0 {
		return res
	}
	text, ok := singleTextContent(res)
	if !ok || len(text) <= budget {
		return res
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(text), &fields); err != nil || fields == nil {
		return res
	}
	if wrapped, ok := fitWrappedTextJSON(fields, budget); ok {
		return rebuildTextResult(res, string(wrapped))
	}
	return res
}

// guardExploreTaskExplicitBudget refuses a marked capped task reply whose
// decorated content bytes exceed the caller's cap, at its actual size.
func guardExploreTaskExplicitBudget(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError || !cappedExploreTaskMarked(ctx) {
		return res
	}
	budget := explicitBudget(ctx, req)
	if budget <= 0 {
		return res
	}
	total := 0
	for _, item := range res.Content {
		if tc, ok := mcp.AsTextContent(item); ok {
			total += len(tc.Text)
		}
	}
	if total <= budget {
		return res
	}
	return responseBudgetError(total, budget)
}

// separateExplicitJSONDiagnostics moves ephemeral appended diagnostic text
// blocks (such as session momentum notes in Content[1:]) into _meta.diagnostics
// on explicit-JSON responses so Content remains a single valid JSON block for
// multi-block consumers.
func separateExplicitJSONDiagnostics(req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError || len(res.Content) <= 1 || !explicitJSONRequested(req) {
		return res
	}
	kept := make([]mcp.Content, 0, len(res.Content))
	kept = append(kept, res.Content[0])
	var extracted []string
	removed := false
	for _, item := range res.Content[1:] {
		if tc, ok := mcp.AsTextContent(item); ok {
			removed = true
			if strings.TrimSpace(tc.Text) != "" {
				extracted = append(extracted, tc.Text)
			}
			continue
		}
		kept = append(kept, item)
	}
	if !removed {
		return res
	}
	out := *res
	out.Content = kept
	return appendResultDiagnostics(&out, extracted...)
}

func appendResultDiagnostics(res *mcp.CallToolResult, diagnostics ...string) *mcp.CallToolResult {
	if len(diagnostics) == 0 {
		return res
	}
	var combined []string
	if res.Meta != nil && res.Meta.AdditionalFields != nil {
		switch prev := res.Meta.AdditionalFields["diagnostics"].(type) {
		case []string:
			combined = append(combined, prev...)
		case []any:
			for _, v := range prev {
				if s, ok := v.(string); ok {
					combined = append(combined, s)
				}
			}
		}
	}
	combined = append(combined, diagnostics...)
	return mergeResultMeta(res, map[string]any{"diagnostics": combined})
}

// refuseWithdrawnExactness is require_exact's post-handler half: it refuses an
// answer whose exactness claim was withdrawn while the handler assembled it.
//
// The pre-handler gate (requireExactView, above) reads the rider selection
// built, so it sees every substitution selection made — a fallback view, a
// stale route, an expired freshness bound — and refuses those. It cannot see
// the two demotions that happen later, because neither has happened yet:
//
//   - the route the view pinned moved under the read. The byte lane
//     (view_files.go refViewFilesFor) and the text lane (view_search_text.go
//     searchTextInView) discover it mid-handler and call markWorktreeRouteMoved
//     (view_paths.go), which clears Exact and sets fallback_reason
//     "route_moved".
//   - the base corpus underneath moved under the read. markBaseCorpusChange
//     (view_request.go) asks the request's base pin once the whole read is
//     over and sets fallback_reason "base_changed" the same way.
//
// Both were answered rather than refused: a require_exact caller received
// exact:false with a reason on a response it had asked never to receive. They
// are refused here together, in the strict direction and on the same terms —
// require_exact refuses ANY non-exact answer, and which half of the stack moved
// is not the caller's distinction to make.
//
// It refuses only a call that left nothing behind (lateExactnessRefusalIsSafe).
// The pre-handler gate refuses a call that never ran, so "no fallback was
// served" is the whole truth there; here the handler HAS run, and telling a
// client that a call it already applied did not happen is how a write lands
// twice.
//
// The base-corpus question is asked here rather than left to attachViewRider,
// which is where it normally lands, because a refusal returns before any rider
// is rendered. Asking twice is cheap rather than free: markBaseCorpusChange
// evaluates noteBaseCorpusChange FIRST (view_request.go), so BasePin.ValidateCurrent
// does run a second time — a mutex plus an in-memory witness compare, no I/O
// and no graph read — and the second call then finds the rider already inexact
// and leaves it alone. It is idempotent, not elided.
func (s *Server) refuseWithdrawnExactness(tool string, requireExact bool, view *requestView) *mcp.CallToolResult {
	if !requireExact || view == nil || view.rider == nil {
		return nil
	}
	if !lateExactnessRefusalIsSafe(tool) {
		return nil
	}
	s.markBaseCorpusChange(view)
	// The rider read takes the view's own mutex: markWorktreeRouteMoved writes
	// it from inside the handler, and a handler that fanned out may still have
	// a lane in flight when this runs.
	view.mu.Lock()
	exact, reason := view.rider.Exact, view.rider.FallbackReason
	view.mu.Unlock()
	if exact {
		return nil
	}
	// Deliberately no counter: every series in viewmetrics' catalog enumerates
	// its label values, and a refusal reason invented here would either widen
	// one of those enumerations or ride under a label that does not describe
	// it. The refusal is legible in the response, which is where the caller
	// reads it.
	return mcp.NewToolResultError(exactnessWithdrawnRefusal(reason).Error())
}

// lateExactnessRefusalIsSafe reports whether a tool's ANSWER may still be
// withdrawn after its handler has already run.
//
// The distinction is not about exactness, it is about what the refusal claims.
// Every other refusal in wrapToolHandler returns before the handler, so the
// error it hands back — "no fallback was served" — is the whole truth: nothing
// ran, nothing landed, and a client that retries repeats nothing. The
// post-handler gate is the one place where that sentence would be false. The
// handler has run; a tool that wrote a memory, a note, a config row, an index,
// a subscription or a file has already done so, and a client reading an error
// result as "nothing happened" and resubmitting applies that write twice.
//
// So the late gate is read-only by construction. daemon.ToolEffects is the
// canonical effect registry and states outright that a tool absent from it is
// read-only from the permission system's point of view
// (internal/daemon/mutating.go); IsEffectful is the same judgement the
// planning-mode write gate makes, widened here to session-only effects as well,
// because a doubled subscribe or overlay_push is a doubled side effect even
// when nothing durable moved. The two conditional writers that registry
// documents as DELIBERATELY unclassified — analyze's durable enrichers (blame,
// coverage, sql_rebuild, temporal_verify) and change_contract's ack=true risk
// acknowledgement — are named here so this gate does not inherit an exception
// written for tools/list visibility.
//
// An effectful tool is not left lying about its exactness: it answers, and its
// rider still carries exact:false and the fallback_reason. The caller learns
// the same fact, on a response that admits the work happened — which is the
// honest shape for a call that did.
func lateExactnessRefusalIsSafe(tool string) bool {
	switch tool {
	case "analyze", "change_contract":
		// Conditional writers daemon.ToolEffects leaves unclassified on
		// purpose. Named, not derived, because the registry cannot express
		// "writes only for some argument shapes" and this gate must assume the
		// writing shape.
		return false
	}
	return !daemon.IsEffectful(tool)
}

// errBaseSHADrift is the structured drift error returned by the
// disk-write edit tools (edit_file / edit_symbol / write_file) when
// the caller-supplied base_sha does not match the current on-disk
// blob SHA. The message mirrors daemon.ErrOverlayDrift so callers
// can pattern-match on a single substring across overlay-push and
// plain-write paths: "re-read and resubmit".
const errBaseSHADrift = "base_sha mismatch — re-read and resubmit"

// errTargetFileChanged is returned when the target file changes on disk
// between being read/inspected by edit_file or write_file (without a
// caller-supplied base_sha) and the final guarded commit.
const errTargetFileChanged = "file changed since it was read — re-read and resubmit"

// gitBlobSHA computes the git blob SHA-1 of the given content. The
// hash matches `git ls-files -s` / `git hash-object` output (i.e.
// sha1 of "blob <len>\0<content>"), so editors can pass the SHA they
// already have without any client-side reformatting. The returned
// string is lowercase hex. This is the canonical drift-anchor helper
// shared by overlay_push and the disk-write edit tools.
func gitBlobSHA(data []byte) string {
	h := sha1.New()
	// hash.Hash.Write never errors; fmt.Fprintf returns (n, err)
	// because it's the io.Writer interface, but the underlying
	// hash.Hash's Write contract forbids non-nil errors. Discard
	// both to keep the linter happy without inventing fake error
	// handling.
	fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// normalizeExpectedSHA lowercases and trims a caller-supplied
// base_sha so comparisons are case- and whitespace-insensitive.
func normalizeExpectedSHA(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// overlaySHAMatches re-computes the git blob SHA of an on-disk file
// and compares it to the SHA the editor recorded at didOpen time.
// Returns false on any read error: the safer default is "drift" —
// the client re-reads and resubmits.
func overlaySHAMatches(absPath, expected string) bool {
	expected = normalizeExpectedSHA(expected)
	if expected == "" {
		return true
	}
	data, err := readRegularFile(absPath)
	if err != nil {
		return false
	}
	return gitBlobSHA(data) == expected
}

// _ keeps sync.Mutex referenced by the package even after future
// refactors strip a field — the import lints flagged a phantom
// dependency in the prior iteration; harmless guard.
var _ sync.Mutex

// requestViewPin is one piece of detached work's own hold on the view its
// request read.
//
// The request's view is released by `defer view.close()` above, on handler
// return. Work that deliberately outlives the handler — an admitted
// publication, a detached first index, a handler the deadline firewall
// stopped waiting for — therefore used to run over a payload the retirement
// sweep was free to collect the moment the response went out. A pin is the
// joined-consumer half of that lifetime (graphview.RepoView.Handoff): the
// generations stay pinned, retirement keeps refusing them and
// LeaseManager.WaitDrain keeps blocking, until the detached worker releases
// its own handle.
//
// release is mandatory and idempotent, and every method is nil-safe: a
// request that materialized no view hands out a nil pin and the call sites
// stay branch-free.
type requestViewPin struct {
	handoff *graphview.ViewHandoff
	// base carries the two halves a routed request's base pin holds:
	// generation zero, and the registered owner that speaks for it. Both used
	// to die at `defer view.close()` — requestView.close releases the base pin
	// unconditionally — so a detached worker kept the derived stack pinned and
	// lost the corpus underneath it.
	base *graphview.BasePinHandoff
	// owner is the request's own repository admission, which exists even when
	// no view was materialized at all.
	owner    *graphview.RepositoryReadHandoff
	consumer string
	once     sync.Once
}

// requestRepositoryScopeKey carries the repository admission one `tools/call`
// holds. Unexported for the same reason the view key is: nothing outside this
// package may smuggle a lifetime onto an unrelated context.
type requestRepositoryScopeKey struct{}

// withRequestRepositoryScope publishes the request's repository admission so
// detached work started inside the handler can join it.
func withRequestRepositoryScope(ctx context.Context, scope *graphview.RepositoryReadLease) context.Context {
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, requestRepositoryScopeKey{}, scope)
}

// requestRepositoryScopeFromContext returns the admission this request holds,
// nil when it holds none.
func requestRepositoryScopeFromContext(ctx context.Context) *graphview.RepositoryReadLease {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(requestRepositoryScopeKey{}).(*graphview.RepositoryReadLease)
	return scope
}

// acquireServingRepositoryScope admits this request to every repository owner
// it may read, for the request's lifetime.
//
// Nil for a server with no view catalog wired (the embedded and test surfaces)
// and for a process where nothing has registered an owner yet: there is no
// repository lifetime to hold, which is exactly the state every request was in
// before this existed. Release and Handoff are nil-safe, so no call site
// branches on it.
func (s *Server) acquireServingRepositoryScope() *graphview.RepositoryReadLease {
	if s == nil || s.materializer == nil || s.materializer.Leases == nil {
		return nil
	}
	return s.materializer.Leases.AcquireServingRepositoryRead()
}

// payloadRepositories names the repositories whose payload a worker detached
// from this request keeps reading: the repository the materialized stack
// belongs to.
//
// It is deliberately the stack's repository and not the request's whole
// admitted scope — see handoffRequest — and it deliberately omits the base
// corpus's owner, which the base pin carries its own half of and hands off
// with it (BasePin.Handoff). A view that materialized no stack names nothing,
// so a detached worker is admitted to nothing rather than to everything.
func payloadRepositories(view *requestView) []string {
	if view == nil || view.materialized == nil {
		return nil
	}
	prefix := view.materialized.ID.RepoPrefix
	if prefix == "" {
		return nil
	}
	return []string{prefix}
}

// handoffRequestView joins consumer to what the request answering ctx reads:
// the view's generation stack, the base corpus beneath it, and the repository
// owners that speak for them.
//
// It returns nil in two different situations, which the counters separate:
//
//   - there is nothing to pin, because this request materialized no payload
//     at all — neither a generation stack nor a base pin. That is the
//     unrouted base-corpus request, the shape most tool calls have: a worker
//     it leaves behind inherits no payload, so there is no lifetime to
//     extend and nothing is recorded.
//   - the view exists and at least one hold it offered could not be joined,
//     because its holders have already released. That is recorded as a
//     refusal, whether the drained hold is one of three or all three: the
//     payload that hold covered may already be gone and the caller would be
//     running unpinned against it. It is not reachable from inside a live
//     handler — close() is deferred to handler return — so a non-zero refusal
//     count means a pin was asked for on the way out of a request or after it
//     had already ended.
//
// A caller must never read a nil pin as a successful handoff.
func handoffRequestView(ctx context.Context, consumer string) *requestViewPin {
	return handoffRequest(requestViewFromContext(ctx), requestRepositoryScopeFromContext(ctx), consumer)
}

// handoffRequest is handoffRequestView for a caller that already holds what
// the request read rather than a context carrying it — the deadline firewall,
// which resolved nothing itself and was handed both by the middleware it
// bounds.
//
// Three holds travel together, because they protect three different ways the
// payload a worker is reading can disappear underneath it: the derived
// generation stack (retirement), the base corpus generation (retirement of
// generation zero), and the repository owner (finalization, then a physical
// purge of that repository's rows).
//
// The owner hold is taken for the repositories this request's payload belongs
// to (payloadRepositories below), NOT for the whole scope the request itself
// is admitted to. A serving request cannot know which repositories its handler
// will read, so it is admitted to all of them — safe for one request lifetime,
// and NOT safe to hand to work of unbounded duration, which would make one
// repository's background job block every other repository's drain and the
// physical purge behind it. A worker names what it reads.
//
// "Nothing to pin" and "refused" stay distinct: a request that materialized no
// payload at all offers nothing and records nothing, while one that offered a
// hold which could not be joined records a refusal. The join is never partial —
// every hold this request holds joins, or none is handed out at all — because a
// pin that covers two of three disappearances is not a weaker guarantee, it is
// an unpinned worker reported as a joined one.
func handoffRequest(view *requestView, scope *graphview.RepositoryReadLease, consumer string) *requestViewPin {
	if view == nil || (view.materialized == nil && view.basePin == nil) {
		// The unrouted base-corpus request: it materialized nothing, so a
		// worker it leaves behind inherits no payload to keep alive. Its own
		// repository admission covers it for as long as it is being served
		// and is deliberately not extended past that.
		return nil
	}
	pin := &requestViewPin{consumer: consumer}
	if view.materialized != nil {
		pin.handoff = view.materialized.Handoff()
	}
	if view.basePin != nil {
		pin.base = view.basePin.Handoff()
	}
	pin.owner = scope.HandoffFor(payloadRepositories(view)...)
	// A join is all of the halves this request holds or it is a refusal. The
	// three protect three different disappearances, so a pin carrying two of
	// them is not two-thirds of a guarantee — it is a worker running unpinned
	// against whichever payload the missing half covered, reported to the
	// counters and to retainedLeaseNote as joined.
	//
	// It is reachable on the very race this handoff exists for. The middleware
	// registers `defer scope.Release()` before `defer view.close()`, so defers
	// run the other way round: a handler on its way out has already released
	// the view's generation stack and its base pin while its repository
	// admission is still held. The deadline firewall's retain() runs on the
	// firewall goroutine and can land inside exactly that window, and before
	// this it came back "joined" holding nothing but the owner — no
	// generations, so retainedLeaseNote says "nothing retained" while
	// views_handoff_total says the opposite.
	//
	// Only the halves the request actually holds are required: a view that
	// materialized no stack asks for no stack handle, and a request with no
	// base pin asks for no base handle. The owner half is asked of the scope
	// itself rather than of the join's result, because HandoffFor comes back
	// nil for two unlike reasons — the admission has drained (a refusal), and
	// the stack's repository is simply not in the admitted set or has no
	// registered owner at all (a no-op, exactly as BasePin.Handoff documents
	// one level down). Holders() separates them, and it is read only when the
	// join produced nothing, so a scope released concurrently with a
	// SUCCESSFUL join is not retroactively turned into a refusal.
	//
	// Which clause fires first is an accident of the unwind order, not part of
	// the rule. Today the middleware's LIFO defers always drop the generation
	// stack and the base pin before the repository admission, so a shipped call
	// site reaches the STACK clause; the base-pin and owner clauses hold the
	// same rule for the windows that order does not produce, and a
	// re-registration of those defers must not be able to turn a half-joined
	// pin back into a reported success. All three are pinned individually in
	// view_lease_handoff_test.go, each by a window built at the half it names.
	if (view.materialized != nil && pin.handoff == nil) ||
		(view.basePin != nil && pin.base == nil) ||
		(scope != nil && pin.owner == nil && scope.Holders() == 0) {
		// Release whatever did join: nothing was handed to the caller, and the
		// pin never reached the outstanding gauge, so it cannot be released
		// through pin.release().
		pin.handoff.Close()
		pin.base.Release()
		pin.owner.Release()
		viewmetrics.Count(viewmetrics.HandoffTotal, consumer, viewmetrics.HandoffRefused)
		return nil
	}
	// The pre-item "all three came back nil" refusal used to stand here. It is
	// now unreachable and was removed rather than left as reassurance: the
	// entry guard above has already established that materialized or basePin is
	// non-nil, and the disjunction refuses whenever the held half's handle came
	// back nil — so any path that reaches this line holds at least one joined
	// handle by construction.
	viewmetrics.Count(viewmetrics.HandoffTotal, consumer, viewmetrics.HandoffJoined)
	viewmetrics.AddGauge(viewmetrics.HandoffsOutstanding, 1, consumer)
	return pin
}

// release drops this worker's hold. Idempotent and nil-safe; the generations
// are unpinned once the request and every other joined consumer have released
// too.
func (p *requestViewPin) release() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.handoff.Close()
		p.base.Release()
		p.owner.Release()
		viewmetrics.AddGauge(viewmetrics.HandoffsOutstanding, -1, p.consumer)
	})
}

// generations lists the payload generations this pin keeps alive, bottom
// first. Nil for a pin that was never taken, which is what lets a diagnosis
// say "nothing is retained" without a second flag.
//
// It is the derived stack only, exactly as RepoView.Generations reports it:
// the base corpus generation the pin may also hold is shared, unretirable and
// named by nothing, so listing it in an operator-facing "retirement is refused
// for them" sentence would be noise rather than information.
func (p *requestViewPin) generations() []int64 {
	if p == nil {
		return nil
	}
	return p.handoff.Generations()
}

// reader is the composed stack the pinning worker may keep reading through
// after the request that materialized it has returned.
func (p *requestViewPin) reader() graph.Reader {
	if p == nil || p.handoff == nil {
		return nil
	}
	return p.handoff.Reader
}
