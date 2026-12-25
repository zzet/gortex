package mcp

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

type linkedSymbolSource struct {
	node        *graph.Node
	entry       *projectionEntry
	requestedID string
}

// resolvePendingLinkedSymbolSource admits only the exact file and symbol of
// an acknowledged linked edit. A miss leaves ordinary view selection in charge.
func (s *Server) resolvePendingLinkedSymbolSource(ctx context.Context, selector graphview.Selector, req *mcp.CallToolRequest, freshness requestFreshness, capabilities capabilityRequest) *requestView {
	// A cancelled caller has no response to serve. Leave it to ordinary
	// selection before touching shared projection state.
	if ctx.Err() != nil {
		return nil
	}
	sessionID := SessionIDFromContext(ctx)
	if sessionID == "" || selector.Kind != graphview.SelectorAuto || freshness.requireExact || freshness.requireFresh ||
		(freshness.scope != "" && freshness.scope != "file") || capabilities.requireComplete {
		return nil
	}
	for _, cap := range capabilities.required {
		if cap != graphview.CapSourceSnapshot {
			return nil
		}
	}
	// Keep the ordinary editor-overlay path when the session has buffers.
	if OverlayViewFromContext(ctx) != nil || (s.overlays != nil && s.overlays.Has(OverlayCohortIDFromContext(ctx))) {
		return nil
	}
	id := strings.TrimSpace(req.GetString("id", ""))
	_, diskFile, virtualScope, localPart, ok := parsePhysicalSymbolID(id)
	if !ok || diskFile == "ext" {
		return nil
	}
	if len(pendingFileProjections.snap.Load().entries) == 0 {
		return nil
	}
	control, err := s.resolveCheckoutControlScope(ctx, selector, req)
	if err != nil || control == nil || !graphview.ServesAutomaticView(control.Checkout) {
		return nil
	}
	route := control.Route
	if route == nil || !linkedPendingRoute(*route) {
		return nil
	}
	checkout := control.Checkout
	c := s.classifyViewPath(ctx, viewPathRoot{root: checkout.RootPath, repoPrefix: control.RepoPrefix}, diskFile, false)
	if c.kind == viewPathEscaped || c.kind == viewPathTrackedForeign || c.rel == "" || c.rel == "." || !filepath.IsLocal(filepath.FromSlash(c.rel)) {
		return nil
	}
	graphPath := joinRepoPrefix(control.RepoPrefix, c.rel)
	owner, rel := s.indexerForRelCtx(ctx, graphPath)
	if owner == nil || owner.RepoPrefix() != control.RepoPrefix {
		return nil
	}
	root := checkout.RootPath
	abs := filepath.Join(root, filepath.FromSlash(rel))
	key := pathkey.MutationKey(abs)
	entry := pendingFileProjections.snap.Load().entries[key]
	if entry == nil || entry.commitSeq == 0 || entry.tombstone || entry.graphPath != graphPath || entry.repoPrefix != control.RepoPrefix || entry.layer == nil {
		return nil
	}
	canonicalID := graphPath + virtualScope + "::" + localPart
	node := entry.layer.NodeByID(canonicalID)
	if node == nil || node.FilePath != graphPath || node.RepoPrefix != control.RepoPrefix || externalNode(node) ||
		node.StartLine <= 0 || node.EndLine < node.StartLine || !s.nodeInSessionScope(ctx, node) {
		return nil
	}
	if !s.mutationCommits.publishedLinkedSymbolProjection(entry, sessionID, checkout.CheckoutID, checkout.Incarnation) ||
		checkoutControlRootOwnsPath(root, abs) != nil || !liveProjectionForAcknowledgement(entry) {
		return nil
	}
	if _, err := s.familyPrimary(ctx, checkout.FamilyID); err != nil {
		return nil
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	rootInfo, err := indexer.SourceRootFileInfo(root)
	if err != nil {
		return nil
	}
	rider := graphview.NewViewRider(control.Selector)
	rider.MarkExact(control.Selector.String())
	rider.CheckoutID, rider.GraphID = checkout.CheckoutID, control.GraphID
	return &requestView{
		kind: requestViewKindWorktree, rider: rider, viewRoot: root,
		sourceScope: "file", sourceGraphPending: true, sourcePendingPaths: []string{rel},
		sourceRootInfo: rootInfo, sourceResolvedRoot: resolvedRoot,
		sourceCheckoutIncarnation: checkout.Incarnation, sourceRepoPrefix: control.RepoPrefix,
		linkedSymbolSource: &linkedSymbolSource{node: node, entry: entry, requestedID: id},
		declared:           graphview.Completeness{graphview.CapSourceSnapshot: graphview.StateComplete},
	}
}

func (s *Server) validateLinkedSymbolSource(ctx context.Context, view *requestView) bool {
	source := view.linkedSymbolSource
	return s.validateSourceCheckoutIdentity(ctx, view) == nil && s.nodeInSessionScope(ctx, source.node) &&
		pathkey.MutationKey(source.entry.absPath) == source.entry.key && liveProjectionForAcknowledgement(source.entry)
}

func linkedSymbolSourcePending() *mcp.CallToolResult {
	return metadataTransientResult(ErrCodeFileViewPending, "the linked symbol source could not be verified", "projection_deferred")
}
