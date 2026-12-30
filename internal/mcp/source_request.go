package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search/rerank"
)

// Source operations prove the bytes they serve rather than wait for unrelated
// relationship publication. Explicit graph capabilities and immutable selectors
// retain whole-view selection and its freshness contract.
func (s *Server) resolveSourceRequestView(ctx context.Context, selector graphview.Selector, req *mcp.CallToolRequest, name string, freshness requestFreshness, capabilities capabilityRequest) (*requestView, error) {
	if s.contractAnalysisRuntime != nil && contractConsumerForRequest(s.contractConsumerRequest(*req), capabilities) == contractConsumerRequired {
		return nil, nil // Explicit contracts need the selected graph ancestry.
	}
	policyReq := *req
	if isFacadeToolName(req.Params.Name) {
		spec, ok := s.viewFacadeOperation(req)
		if !ok {
			return nil, nil
		}
		policyReq.Params.Name = spec.Legacy
		policyReq.Params.Arguments = normalizeFacadeArguments(spec, req.GetArguments())
		req = &policyReq
	}
	scope := ""
	fq := fieldQuery{}
	switch name {
	case "get_symbol_source":
		return s.resolvePendingLinkedSymbolSource(ctx, selector, req, freshness, capabilities), nil
	case "read_file":
		if req.GetString("keep", "") != "" || installedSkillPath(req.GetString("path", "")) {
			return nil, nil
		}
		scope = "file"
	case "search_text":
		scope = "text"
	case "search_symbols":
		if capabilities.requireComplete {
			return nil, nil
		}
		fq = parseFieldQuery(req.GetString("query", ""))
		for _, char := range fq.Text {
			if !unicode.IsLetter(char) && !unicode.IsDigit(char) && !strings.ContainsRune("_.$:", char) {
				return nil, nil
			}
		}
		class := rerank.ClassifyQuery(fq.Text)
		if pinned := strings.TrimSpace(req.GetString("query_class", "")); pinned != "" {
			parsed, ok := rerank.ParseQueryClass(pinned)
			if !ok {
				return nil, nil
			}
			if parsed != rerank.QueryClassUnknown {
				class = parsed
			}
		}
		corpus, err := parseCorpus(*req)
		if err != nil || corpus != corpusCode || class != rerank.QueryClassSymbol || strings.TrimSpace(fq.Text) == "" || parseAssistMode(*req) == assistDeep || parseAssistMode(*req) == assistOn || req.GetBool("debug", false) || isCompact(*req) || s.isGCX(ctx, *req) {
			return nil, nil
		}
		scope = "declarations"
		policyReq = requestWithInlineScopeClauses(*req, fq)
		req = &policyReq
	default:
		return nil, nil
	}
	for _, cap := range capabilities.required {
		if cap != graphview.CapSourceSnapshot && (scope != "text" || cap != graphview.CapSearchText) && (scope != "declarations" || cap != graphview.CapSearchSymbols) {
			return nil, nil
		}
	}
	if selector.Kind != graphview.SelectorAuto && selector.Kind != graphview.SelectorWorktree {
		return nil, nil
	}
	if selector.Kind == graphview.SelectorWorktree {
		checkout, err := s.registeredWorktreeSelector(ctx, selector)
		if err != nil {
			return nil, err
		}
		if checkout.State != store_sqlite.CheckoutStateReady {
			// Preserve the original state-specific whole-view refusal rather
			// than letting a source scope lookup change its ordering.
			return nil, nil
		}
	}
	control, err := s.resolveCheckoutControlScope(ctx, selector, req)
	if selector.Kind == graphview.SelectorAuto && (errors.Is(err, indexer.ErrCheckoutMutationBusy) || errors.Is(err, indexer.ErrCheckoutMutationStale) || errors.Is(err, indexer.ErrCheckoutRefreshStopped)) {
		return s.viewForCWDLookupError("", err)
	}
	if err != nil || control == nil {
		return nil, err
	}
	checkout := control.Checkout
	if selector.Kind == graphview.SelectorAuto && !graphview.ServesAutomaticView(checkout) {
		return nil, nil
	}
	if scope == "file" && selector.Kind == graphview.SelectorAuto && s.readsSiblingRepo(ctx, req.GetString("path", ""), checkout.RootPath, control.RepoPrefix) {
		return nil, nil
	}
	if checkout.State != store_sqlite.CheckoutStateReady {
		return nil, graphview.NewViewError(graphview.CodeCheckoutInaccessible, fmt.Sprintf("checkout %q is %s", checkout.CheckoutID, checkout.State))
	}
	if _, err := s.familyPrimary(ctx, checkout.FamilyID); err != nil {
		return nil, err
	}
	resolvedRoot, err := pathguard.EvalLinks(checkout.RootPath)
	if err != nil {
		return nil, err
	}
	rootInfo, err := indexer.SourceRootFileInfo(checkout.RootPath)
	if err != nil {
		return nil, err
	}
	rider := graphview.NewViewRider(selector)
	rider.MarkExact(control.Selector.String())
	rider.CheckoutID, rider.GraphID = checkout.CheckoutID, control.GraphID
	paths := s.pendingSourcePaths(checkout.CheckoutID, checkout.Incarnation)
	for i, path := range paths {
		if relative, err := filepath.Rel(checkout.RootPath, path); err == nil {
			paths[i] = filepath.ToSlash(relative)
		}
	}
	graphPending := len(paths) > 0 || control.Route == nil || control.Route.State != store_sqlite.RouteActive || control.Route.DirtyGenerationID == 0
	view := &requestView{
		sourceRootInfo: rootInfo, sourceResolvedRoot: resolvedRoot,
		kind: requestViewKindWorktree, selectedAutomatically: selector.Kind == graphview.SelectorAuto,
		sourceRequestFreshness: freshness, sourceCapabilities: capabilities, rider: rider, viewRoot: checkout.RootPath,
		sourceScope: scope, sourceCheckoutIncarnation: checkout.Incarnation, sourceRepoPrefix: control.RepoPrefix, sourcePendingPaths: paths,
		sourceGraphPending: graphPending,
		declared:           graphview.Completeness{graphview.CapSourceSnapshot: graphview.StateComplete},
	}
	viewCtx := withRequestView(ctx, view)
	// A file read names its file directly. Only searches take a path filter, so
	// a read (an edit's read-back among them) skips its catalog lookups.
	if scope != "file" {
		pf := s.resolvePathFilter(viewCtx, *req, fq)
		if pf.err != nil {
			// The primary answers for an unrouted cwd checkout, so its handler decides.
			if selector.Kind == graphview.SelectorAuto && (control.Route == nil || !graphview.RouteReady(*control.Route)) {
				return nil, nil
			}
			return nil, pf.err
		}
		if !graphPending && len(pf.paths) == 0 {
			return nil, nil
		}
		resolved, err := s.resolveScopeForRequest(viewCtx, *req, IntentLocate, pf.hasForeign)
		if err != nil {
			return nil, err
		}
		if applyPinnedRepo(&resolved, pf.pinnedRepo) || !s.sourceSearchDomainContained(view, resolved) {
			return nil, nil
		}
		if scope == "text" {
			view.declared[graphview.CapSearchText] = graphview.StateComplete
		} else {
			view.declared[graphview.CapSearchSymbols] = graphview.StateComplete
		}
	}
	// An in-scope read of an unrouted checkout is a selection, as on the graph
	// lane: kick its coordinator so later requests leave the source scan. Fire
	// and forget; the answer and what it proves are unchanged. Pending paths on
	// an active route are not a reason, and a retired route declines as byte
	// admission does.
	if route := control.Route; route == nil || (route.State != store_sqlite.RouteRetired && !graphview.RouteReady(*route)) {
		s.activateSelectedCheckout(checkout.CheckoutID, "source read of an unrouted checkout")
	}
	if freshness.requested() {
		view.freshness = &requestFreshnessOutcome{deadline: freshness.effectiveDeadline(time.Now(), ctx)}
	}
	return view, nil
}

// readsSiblingRepo reports whether a cwd-bound file read names a file in
// another tracked repository of the session's workspace. The source lane
// proves bytes of its own checkout only, so such a read takes the ordinary
// path — the one a session in the primary checkout reads the same file
// through. A repository outside the session workspace stays on the lane and
// keeps its refusal.
func (s *Server) readsSiblingRepo(ctx context.Context, rawPath, checkoutRoot, ownPrefix string) bool {
	// Without its own prefix the checkout cannot tell its primary from a
	// sibling, so the lane keeps the read and its existing refusal.
	if s.multiIndexer == nil || rawPath == "" || ownPrefix == "" {
		return false
	}
	abs := filepath.Clean(rawPath)
	if !filepath.IsAbs(abs) {
		c := classifyViewPath(s.repoPrefixesSnapshot(), viewPathRoot{repoPrefix: ownPrefix}, "", "", filepath.ToSlash(abs), false, true)
		if c.kind != viewPathTrackedForeign || c.repoPrefix == "" || c.repoPrefix == ownPrefix {
			return false
		}
		root, ok := s.multiIndexer.RepoRoot(c.repoPrefix)
		if !ok {
			return false
		}
		abs = filepath.Join(root, filepath.FromSlash(c.rel))
	}
	// Ownership is the physical target's: an alias beneath a sibling that
	// resolves into this checkout's family stays on the lane and its refusal.
	// EvalLinks also follows Windows directory junctions.
	resolved, err := pathguard.EvalLinks(abs)
	if err != nil {
		return false
	}
	if pathContainedIn(abs, checkoutRoot) || pathContainedIn(resolved, resolveNearestExistingAncestor(checkoutRoot)) {
		return false
	}
	return s.siblingRepoOwnsPath(ctx, abs, resolved, ownPrefix)
}

// A separately tracked repo can be nested under the primary. Check the
// innermost owner of both spellings: a link back into the primary is not
// permission to serve that checkout's bytes through a sibling.
func (s *Server) siblingRepoOwnsPath(ctx context.Context, abs, resolved, ownPrefix string) bool {
	if s.multiIndexer == nil || ownPrefix == "" {
		return false
	}
	allowed, bound := s.sessionWorkspaceRepoSet(ctx)
	for _, path := range []string{abs, resolved} {
		prefix := s.multiIndexer.RepoForFile(path)
		if prefix == "" || prefix == ownPrefix || (bound && !allowed[prefix]) {
			return false
		}
	}
	return true
}

func sourceRequestView(ctx context.Context) *requestView {
	view := requestViewFromContext(ctx)
	if view != nil && view.sourceScope != "" {
		return view
	}
	return nil
}

// The request pins one editor cohort. Include tombstones and new files rather
// than accidentally falling through to older on-disk bytes.
func (s *Server) sourceOverlayFile(ctx context.Context, absPath string) (content string, present, deleted bool, baseSHA string) {
	if sourceRequestView(ctx) == nil {
		return
	}
	if file := s.requestOverlayFile(ctx, absPath); file != nil {
		return file.Content, true, file.Deleted, file.BaseSHA
	}
	return
}

func (s *Server) requestOverlayFile(ctx context.Context, absPath string) *daemon.OverlayFile {
	snapshot, ok := overlayRequestSnapshotFromContext(ctx)
	if !ok || snapshot == nil || !snapshot.canonical {
		return nil
	}
	absPath = filepath.Clean(absPath)
	leaf := filepath.Base(absPath)
	var targetKey string
	for i := range snapshot.files {
		file := &snapshot.files[i]
		// MutationKey resolves parent directories only. Distinct leaf names
		// can't match, so skip unrelated buffers before touching disk.
		name := filepath.Base(file.Path)
		if !strings.ContainsRune(name, '\\') && !pathkey.EqualPaths(name, leaf) {
			continue
		}
		resolved, err := s.resolveOverlayRequestAbsPath(ctx, file.Path)
		if err != nil || resolved == "" {
			continue
		}
		if pathkey.EqualPaths(resolved, absPath) {
			return file
		}
		if targetKey == "" {
			targetKey = pathkey.MutationKey(absPath)
		}
		if pathkey.MutationKey(resolved) == targetKey {
			return file
		}
	}
	return nil
}

type sourceSearchFallbackDeadlineKey struct{}

func withSourceSearchFallbackDeadline(ctx context.Context, deadline time.Time) context.Context {
	if deadline.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, sourceSearchFallbackDeadlineKey{}, deadline)
}

// Broad source queries that exceed the scanner's resource budget retain the
// existing indexed path. Waiting here uses the original request budget.
func (s *Server) fallbackSourceSearch(ctx context.Context, req mcp.CallToolRequest, source *requestView, handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) (*mcp.CallToolResult, error) {
	freshness := source.sourceRequestFreshness
	freshness.requireFresh = true
	if deadline, ok := ctx.Value(sourceSearchFallbackDeadlineKey{}).(time.Time); ok && !deadline.IsZero() {
		freshness.deadline = deadline
		freshness.hasDeadline = true
	} else if source.freshness != nil {
		freshness.deadline = source.freshness.deadline
		freshness.hasDeadline = true
	}
	selector := graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: source.rider.CheckoutID}
	view, err := s.resolveRequestView(ctx, selector, requestViewPolicy{freshness: freshness})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return s.answerThroughView(ctx, req, source, view, handler)
}

// answerThroughView runs handler through view, which takes the place of first,
// the view the request was given. The middleware finds it behind
// sourceFallback, labels the answer with it and closes it with first.
func (s *Server) answerThroughView(
	ctx context.Context,
	req mcp.CallToolRequest,
	first, view *requestView,
	handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error),
) (*mcp.CallToolResult, error) {
	if view != nil {
		view.selectedAutomatically = first.selectedAutomatically
		view.sourceCapabilities = first.sourceCapabilities
	}
	first.sourceFallback = view
	ctx = withRequestView(ctx, view)
	noteRetainedRequest(ctx, view, requestRepositoryScopeFromContext(ctx))
	if refused := s.evaluateRequestCapabilities(ctx, &req, first.sourceCapabilities); refused != nil {
		return refused, nil
	}
	ctx, _, err := s.prepareOverlayRequest(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return handler(ctx, req)
}

func (s *Server) sourceSearchDomainContained(view *requestView, resolved ResolvedScope) bool {
	if resolved.RepoAllow != nil {
		for prefix, allowed := range resolved.RepoAllow {
			if allowed && prefix != view.sourceRepoPrefix {
				return false
			}
		}
		return resolved.RepoAllow[view.sourceRepoPrefix]
	}
	if s.multiIndexer == nil {
		idx := s.sourceSearchIndexer(view)
		return idx != nil && (resolved.WorkspaceID == "" || resolved.WorkspaceID == idx.WorkspaceID()) && (resolved.ProjectID == "" || resolved.ProjectID == idx.ProjectID())
	}
	found := false
	for _, prefix := range s.multiIndexer.RepoPrefixes() {
		idx := s.multiIndexer.GetIndexer(prefix)
		if idx == nil {
			continue
		}
		if resolved.WorkspaceID != "" && resolved.WorkspaceID != idx.WorkspaceID() {
			continue
		}
		if resolved.ProjectID != "" && resolved.ProjectID != idx.ProjectID() {
			continue
		}
		if prefix != view.sourceRepoPrefix {
			return false
		}
		found = true
	}
	return found
}
