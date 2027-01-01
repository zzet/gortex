package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func sourceOnlyEdit(freshness requestFreshness, caps capabilityRequest) bool {
	if freshness.requireFresh || freshness.hasDeadline || caps.requireComplete {
		return false
	}
	for _, list := range [][]graphview.CapabilityID{caps.required, caps.optional} {
		for _, capability := range list {
			if capability != graphview.CapSourceSnapshot {
				return false
			}
		}
	}
	return true
}

// byteEditRequest admits single-file byte and symbol edits (edit_file /
// write_file / edit_symbol, including dry-run previews) that verify their
// target directly on disk and do not request explicit graph freshness or
// graph capabilities.
func (s *Server) byteEditRequest(req *mcp.CallToolRequest, freshness requestFreshness, caps capabilityRequest) (*mcp.CallToolRequest, bool) {
	if s == nil || s.lifecycle == nil || req == nil || !sourceOnlyEdit(freshness, caps) {
		return nil, false
	}
	lowered := *req
	if isFacadeToolName(req.Params.Name) {
		spec, ok := s.viewFacadeOperation(req)
		if !ok || (spec.Legacy != "edit_file" && spec.Legacy != "write_file" && spec.Legacy != "edit_symbol") {
			return nil, false
		}
		lowered.Params.Name = spec.Legacy
		lowered.Params.Arguments = normalizeFacadeArguments(spec, req.GetArguments())
	} else if req.Params.Name != "edit_file" && req.Params.Name != "write_file" && req.Params.Name != "edit_symbol" {
		return nil, false
	}
	if lowered.Params.Name == "edit_symbol" {
		id, err := lowered.RequireString("id")
		if err != nil {
			return nil, false
		}
		filePart, diskFile, _, localPart, ok := parsePhysicalSymbolID(id)
		if !ok || len(filePart) > 4096 || strings.ContainsAny(filePart, "\x00*?\n\r") {
			return nil, false
		}
		slash := filepath.ToSlash(diskFile)
		candidate := slash
		if !filepath.IsAbs(diskFile) && s.multiIndexer != nil {
			if prefix := matchedRepoPrefix(s.multiIndexer, slash); prefix != "" {
				candidate = strings.TrimPrefix(slash, prefix+"/")
				if candidate == "" {
					return nil, false
				}
			}
		}
		if canonicalContractTarget(id) || canonicalContractTarget(candidate+"::"+localPart) {
			return nil, false
		}
		if !filepath.IsAbs(diskFile) && !strings.Contains(candidate, "/") && !strings.Contains(filepath.Base(candidate), ".") && s.detectLanguageForContent(candidate, nil) == "" {
			return nil, false
		}
		old, err := lowered.RequireString("old_source")
		if err != nil || old == "" {
			return nil, false
		}
		if _, err := lowered.RequireString("new_source"); err != nil {
			return nil, false
		}
		return &lowered, true
	}
	path := lowered.GetString("path", "")
	if path == "" || len(path) > 4096 || strings.ContainsAny(path, "\x00*?\n\r") || strings.Contains(path, "::") {
		return nil, false
	}
	if lowered.Params.Name == "write_file" {
		// The handler still owns path serialization, optional SHA/idempotency,
		// UTF-16, parse, and evidence checks. Whole-file bytes need no graph ranges.
		if _, err := lowered.RequireString("content"); err != nil {
			return nil, false
		}
		return &lowered, true
	}
	old, err := lowered.RequireString("old_string")
	if err != nil || old == "" {
		return nil, false
	}
	if _, err := lowered.RequireString("new_string"); err != nil {
		return nil, false
	}
	return &lowered, true
}

func parsePhysicalSymbolID(rawID string) (filePart, diskFile, virtualScope, localPart string, ok bool) {
	filePart, localPart, ok = strings.Cut(rawID, "::")
	if !ok || filePart == "" || localPart == "" {
		return "", "", "", "", false
	}
	diskFile, virtualScope = splitVirtualSymbolScope(filePart)
	if diskFile == "" {
		return "", "", "", "", false
	}
	return filePart, diskFile, virtualScope, localPart, true
}

func newPhysicalSourceView(
	selector graphview.Selector,
	control *checkoutControlScope,
	info os.FileInfo,
	resolved string,
	graphPending bool,
	dryRun bool,
) *requestView {
	rider := graphview.NewViewRider(selector)
	rider.MarkExact(control.Selector.String())
	rider.CheckoutID, rider.GraphID = control.Checkout.CheckoutID, control.GraphID
	return &requestView{
		kind:                      requestViewKindWorktree,
		selectedAutomatically:     selector.Kind == graphview.SelectorAuto,
		rider:                     rider,
		viewRoot:                  control.Checkout.RootPath,
		sourceScope:               "file",
		sourceRootInfo:            info,
		sourceResolvedRoot:        resolved,
		sourceCheckoutIncarnation: control.Checkout.Incarnation,
		sourceRepoPrefix:          control.RepoPrefix,
		sourceGraphPending:        graphPending,
		sourceDryRun:              dryRun,
		physicalEditAuthority:     true,
		declared:                  graphview.Completeness{graphview.CapSourceSnapshot: graphview.StateComplete},
	}
}

func openPhysicalSourceView(
	selector graphview.Selector,
	control *checkoutControlScope,
	graphPending bool,
	dryRun bool,
) (*requestView, error) {
	root := control.Checkout.RootPath
	info, err := indexer.SourceRootFileInfo(root)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("%s: checkout root is unavailable", graphview.CodeViewReadOnly)
		}
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return newPhysicalSourceView(selector, control, info, resolved, graphPending, dryRun), nil
}

// prepareByteEditAuthority runs after all tool/session/repository-scope gates,
// before awaitMutationRoute or graph materialization. Its view is explicitly a
// physical file-scoped authority, never an anchored graph reader.
func (s *Server) prepareByteEditAuthority(ctx context.Context, req *mcp.CallToolRequest, selector graphview.Selector, freshness requestFreshness, caps capabilityRequest, batch *batchRequest) (context.Context, *requestView, func(), *mcp.CallToolResult) {
	noop := func() {}
	if checkoutMutationFromContext(ctx) != nil {
		return ctx, nil, noop, nil
	}
	if selector.Kind != graphview.SelectorAuto && selector.Kind != graphview.SelectorWorktree {
		return ctx, nil, noop, nil
	}
	lowered := req
	var dryRun bool
	if batch != nil {
		if !batch.textOnly || !sourceOnlyEdit(freshness, caps) {
			return ctx, nil, noop, nil
		}
		dryRun = batch.mode == batchPreview
	} else {
		var ok bool
		lowered, ok = s.byteEditRequest(req, freshness, caps)
		if !ok {
			return ctx, nil, noop, nil
		}
		dryRun = lowered.GetBool("dry_run", false)
	}
	if s.materializer == nil || s.materializer.Catalog == nil {
		return ctx, nil, noop, nil
	}
	if OverlayViewFromContext(ctx) != nil {
		return ctx, nil, noop, nil
	}
	snapshot, err := s.snapshotOverlayRequestForCtx(ctx)
	if err != nil || (snapshot != nil && len(snapshot.files) != 0) {
		return ctx, nil, noop, nil
	}
	if selector.Kind == graphview.SelectorWorktree {
		checkout, err := s.registeredWorktreeSelector(ctx, selector)
		if err != nil {
			return ctx, nil, noop, mcp.NewToolResultError(err.Error())
		}
		if checkout.State != store_sqlite.CheckoutStateReady || checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
			return ctx, nil, noop, nil
		}
	}
	control, err := s.resolveCheckoutControlScope(ctx, selector, lowered)
	if selector.Kind == graphview.SelectorAuto && (errors.Is(err, indexer.ErrCheckoutMutationBusy) || errors.Is(err, indexer.ErrCheckoutMutationStale) || errors.Is(err, indexer.ErrCheckoutRefreshStopped)) {
		_, viewErr := s.viewForCWDLookupError("", err)
		return ctx, nil, noop, mcp.NewToolResultError(viewErr.Error())
	}
	if err != nil {
		return ctx, nil, noop, mcp.NewToolResultError(err.Error())
	}
	if control == nil || !control.CheckoutScoped || control.Checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return ctx, nil, noop, nil
	}
	if control.Checkout.State != store_sqlite.CheckoutStateReady {
		return ctx, nil, noop, mcp.NewToolResultError(graphview.NewViewError(
			graphview.CodeCheckoutInaccessible,
			fmt.Sprintf("checkout %q is %s", control.Checkout.CheckoutID, control.Checkout.State),
		).Error())
	}
	if control.Route != nil && control.Route.State == store_sqlite.RouteRetired {
		return ctx, nil, noop, nil
	}
	if _, err := s.familyPrimary(ctx, control.Checkout.FamilyID); err != nil {
		return ctx, nil, noop, mcp.NewToolResultError(err.Error())
	}
	root := control.Checkout.RootPath
	if dryRun {
		if control.Checkout.DesiredMode != store_sqlite.CheckoutModeAutomatic ||
			control.Checkout.ActiveIntentTransitionID != "" ||
			control.Checkout.UnavailableSince != 0 ||
			control.Checkout.RemovalDetectedAt != 0 {
			return ctx, nil, noop, mcp.NewToolResultError(fmt.Sprintf(
				"%s: checkout identity or availability changed", graphview.CodeViewReadOnly))
		}
		graphPending := control.Route == nil || !graphview.RouteReady(*control.Route)
		view, err := openPhysicalSourceView(selector, control, graphPending, true)
		if err != nil {
			return ctx, nil, noop, mcp.NewToolResultError(err.Error())
		}
		stored, hasEvidence, err := s.materializer.Catalog.GetCheckoutPathEvidence(ctx, control.Checkout.CheckoutID)
		if err != nil {
			view.close()
			return ctx, nil, noop, mcp.NewToolResultError(err.Error())
		}
		if hasEvidence && stored.RootPathIdentity != "" {
			ev := gitstate.SamplePathEvidence(root)
			if !ev.RootExists || (ev.RootIdentity != "" && ev.RootIdentity != stored.RootPathIdentity) {
				view.close()
				return ctx, nil, noop, mcp.NewToolResultError(fmt.Sprintf(
					"%s: checkout root was replaced", graphview.CodeViewReadOnly))
			}
		}
		ctx = withRequestView(ctx, view)
		ctx = withCheckoutControl(ctx, control)
		if snapshot != nil {
			ctx = withOverlayRequestSnapshot(ctx, snapshot)
		}
		if batch == nil && lowered.Params.Name != "edit_symbol" {
			abs, _, err := s.resolveFilePath(ctx, lowered.GetString("path", ""))
			if err == nil {
				err = guardCheckoutMutationRootPath(root, abs)
			}
			if err != nil {
				view.close()
				return ctx, nil, noop, mcp.NewToolResultError(err.Error())
			}
		}
		if batch == nil && graphPending {
			s.activateSelectedCheckout(control.Checkout.CheckoutID, "source dry-run of an unrouted checkout")
		}
		return ctx, view, noop, nil
	}

	if batch != nil {
		s.physicalStep("before_admission", batch.id)
		lease, err := s.lifecycle.BeginCheckoutPhysicalBatch(ctx, control.Checkout.CheckoutID, root, control.Checkout.Incarnation)
		if err != nil {
			// Never mint single-file native fallback permission for a batch.
			return ctx, nil, noop, mcp.NewToolResultError(fmt.Sprintf(
				"%s: physical batch admission refused; no files were changed: %v", graphview.CodeViewReadOnly, err))
		}
		view, err := openPhysicalSourceView(selector, control, true, false)
		if err != nil {
			lease.Close()
			return ctx, nil, noop, mcp.NewToolResultError(err.Error())
		}
		ctx = withCheckoutControl(ctx, control)
		ctx = withCheckoutMutation(ctx, lease, root)
		if snapshot != nil {
			ctx = withOverlayRequestSnapshot(ctx, snapshot)
		}
		return withRequestView(ctx, view), view, lease.Close, nil
	}

	var preverified *preverifiedPhysicalSymbol
	if lowered.Params.Name == "edit_symbol" {
		if rawID, idErr := lowered.RequireString("id"); idErr == nil && rawID != "" {
			preverified = s.preverifyPhysicalEditSymbol(ctx, selector, control, rawID)
		}
		if s.physicalSymbolAfterPreverify != nil {
			s.physicalSymbolAfterPreverify()
		}
	}

	mutation, err := s.lifecycle.BeginCheckoutPhysicalMutation(ctx, control.Checkout.CheckoutID, root, control.Checkout.Incarnation)
	if errors.Is(err, indexer.ErrCheckoutMutationRouteRetired) {
		return ctx, nil, noop, nil
	}
	if err != nil {
		nativeAllowed := s.lifecycle.RecordCheckoutMutationRefusal(ctx, err)
		message := fmt.Sprintf("%s: physical mutation admission refused; no files were changed: %v", graphview.CodeViewReadOnly, err)
		return ctx, nil, noop, mcp.NewToolResultError(checkoutMutationRecoveryMessage(message, err, nativeAllowed))
	}
	view, err := openPhysicalSourceView(selector, control, true, false)
	if err != nil {
		mutation.Close()
		return ctx, nil, noop, mcp.NewToolResultError(err.Error())
	}
	ctx = withRequestView(ctx, view)
	ctx = withCheckoutMutation(ctx, mutation, root)
	// byteEditRequest admits only top-level single-file edit/write/symbol shapes.
	checkoutMutationFromContext(ctx).singleFile = true
	ctx = withCheckoutControl(ctx, control)
	if snapshot != nil {
		ctx = withOverlayRequestSnapshot(ctx, snapshot)
	}
	if lowered.Params.Name != "edit_symbol" {
		abs, _, err := s.resolveFilePath(ctx, lowered.GetString("path", ""))
		if err == nil {
			err = guardCheckoutMutationPath(ctx, abs)
		}
		if err != nil {
			mutation.Close()
			view.close()
			return ctx, nil, noop, mcp.NewToolResultError(err.Error())
		}
	}
	if preverified != nil {
		ctx = withPreverifiedPhysicalSymbol(ctx, preverified)
	}
	return ctx, view, mutation.Close, nil
}
