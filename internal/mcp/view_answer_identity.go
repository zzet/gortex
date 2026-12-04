package mcp

import (
	"context"
	"sort"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// worktreeAnswerIdentity is the exact stack a worktree-view answer was read
// from. A ref view names its content with view_fingerprint alone, because a
// committed tree is immutable; a worktree route moves with every edit, so a
// client that wants to prove two answers came from the same snapshot — or that
// an answer came from the generation an edit's receipt names — needs the
// route's own coordinates: the epoch the view pinned, the commit and dirty
// generations it composed, the incarnation of the checkout, and the source
// fingerprint the dirty generation was built from.
//
// Every value is read from the materialized view itself or from the catalog
// rows it leases, never from a later route read, so it describes the stack
// that answered even if the route moved while the request ran (which
// noteWorktreeRouteDrift reports separately).
type worktreeAnswerIdentity struct {
	routeEpoch         int64
	commitGenerationID int64
	dirtyGenerationID  int64
	incarnation        string
	viewFingerprint    string
	sourceFingerprint  string
	// layerFiles are the files the worktree's own generations claim. See
	// worktreeLayerFiles.
	layerFiles []string
}

// worktreeLayerNote tells a client what layer_files means for the answer.
const worktreeLayerNote = "These files differ from the base, or depend on files that do, and this checkout's " +
	"own layers serve them. Their links were re-derived here by Gortex's own passes, and by the Go type " +
	"checker for Go files. Links from other semantic providers (a language server, a SCIP index) are not " +
	"re-derived here, so for these files they may be missing or the base's. Links in every other file " +
	"are the base's."

// worktreeLayerFilesShown bounds the file list a rider carries.
const worktreeLayerFilesShown = 16

// worktreeAnswerIdentity derives the identity of a materialized checkout view.
//
// The view pinned the route at CheckoutRouteEpoch, and every route write bumps
// the epoch (FlipCheckoutRoute / FlipCheckoutRouteSlot), so a route row read
// back at that same epoch names exactly the two generations the view composed.
// When the route has moved since, the generations are recovered from the view
// itself instead: the dirty generation is its working-tree layer, and the
// commit generation is the first non-dirty generation below it — a dirty
// layer may sit on a chain of this checkout's earlier working-tree
// generations, so its immediate base is not necessarily the commit layer. A
// catalog read that fails leaves the affected fields out rather than guessing.
func (s *Server) worktreeAnswerIdentity(ctx context.Context, checkout store_sqlite.Checkout, view *graphview.RepoView) *worktreeAnswerIdentity {
	if view == nil {
		return nil
	}
	identity := &worktreeAnswerIdentity{
		routeEpoch:      view.CheckoutRouteEpoch,
		incarnation:     checkout.Incarnation,
		viewFingerprint: view.ID.Fingerprint(),
	}
	for _, layer := range view.ID.Layers {
		if layer.Kind == graphview.LayerDirty && layer.Generation > 0 {
			identity.dirtyGenerationID = layer.Generation
		}
	}
	if s == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return identity
	}
	defer func() { identity.layerFiles = s.worktreeLayerFiles(ctx, view.Generations()) }()
	catalog := s.materializer.Catalog
	if route, found, err := catalog.GetCheckoutRoute(ctx, checkout.CheckoutID); err == nil && found &&
		route.RouteEpoch == view.CheckoutRouteEpoch && route.DirtyGenerationID == identity.dirtyGenerationID {
		identity.commitGenerationID = route.CommitGenerationID
	}
	if identity.dirtyGenerationID == 0 {
		if identity.commitGenerationID == 0 {
			if generations := view.Generations(); len(generations) > 0 {
				identity.commitGenerationID = generations[len(generations)-1]
			}
		}
		return identity
	}
	row, found, err := catalog.GetViewGeneration(ctx, identity.dirtyGenerationID)
	if err != nil || !found {
		return identity
	}
	identity.sourceFingerprint = row.LowerViewFingerprint
	for depth := 0; identity.commitGenerationID == 0 && depth < graphview.MaxGenerationAncestryDepth; depth++ {
		if row.BaseGenerationID <= 0 {
			break
		}
		base, found, err := catalog.GetViewGeneration(ctx, row.BaseGenerationID)
		if err != nil || !found {
			break
		}
		if base.GenerationKind != worktreeDirtyGenerationKind {
			identity.commitGenerationID = base.GenerationID
			break
		}
		row = base
	}
	return identity
}

// worktreeLayerFiles lists the files a worktree answer's own generations
// claim: the replace masks of every generation the view composed over its
// base — the commit layer and the working-tree layers.
//
// "exact" on a worktree answer means the view that answered is the one that
// was asked for; it says nothing about how its links were derived. A worktree
// is its base plus these layers, and a layer is re-derived by Gortex's own
// passes over the checkout, plus the Go type checker for Go files. A
// whole-repository semantic provider (a language server, a SCIP index) does
// not run there. Without this a client could not tell that a who-calls answer
// touching a changed C# file was a guess while the same question one file over
// came from the compiler. A store or catalog read that fails leaves the list
// out.
func (s *Server) worktreeLayerFiles(ctx context.Context, generations []int64) []string {
	if s == nil || s.materializer == nil || s.materializer.Store == nil {
		return nil
	}
	seen := map[string]struct{}{}
	for _, generation := range generations {
		if generation <= 0 {
			continue
		}
		// Only the checkout's own layers. The committed base a view composes
		// over is a generation too, and it claims every file.
		if s.materializer.Catalog != nil {
			row, found, err := s.materializer.Catalog.GetViewGeneration(ctx, generation)
			if err != nil {
				return nil
			}
			if found && row.GenerationKind != worktreeCommitGenerationKind && row.GenerationKind != worktreeDirtyGenerationKind {
				continue
			}
		}
		masks, err := s.materializer.Store.AtGeneration(generation).FileMasksContext(ctx)
		if err != nil {
			return nil
		}
		for _, mask := range masks {
			if mask.Mode == store_sqlite.OwnershipReplace && mask.FilePath != "" {
				seen[mask.FilePath] = struct{}{}
			}
		}
	}
	files := make([]string, 0, len(seen))
	for file := range seen {
		files = append(files, file)
	}
	sort.Strings(files)
	return files
}

// worktreeDirtyGenerationKind is the catalog's generation kind for a
// working-tree layer (indexer.DirtyLayerGenerationKind).
const worktreeDirtyGenerationKind = "dirty"

// worktreeCommitGenerationKind is the catalog's generation kind for a commit
// layer (the base tree to the checkout's HEAD).
const worktreeCommitGenerationKind = "commit"

// riderFields renders the identity onto a response rider. A nil identity —
// every view that is not a materialized worktree — renders nothing, so those
// riders stay byte-identical.
func (i *worktreeAnswerIdentity) riderFields(fields map[string]any) {
	if i == nil || fields == nil {
		return
	}
	fields["route_epoch"] = i.routeEpoch
	if i.commitGenerationID > 0 {
		fields["commit_generation_id"] = i.commitGenerationID
	}
	if i.dirtyGenerationID > 0 {
		fields["dirty_generation_id"] = i.dirtyGenerationID
	}
	if i.incarnation != "" {
		fields["checkout_incarnation"] = i.incarnation
	}
	if i.viewFingerprint != "" {
		fields["view_fingerprint"] = i.viewFingerprint
	}
	if i.sourceFingerprint != "" {
		fields["source_fingerprint"] = i.sourceFingerprint
	}
	if len(i.layerFiles) > 0 {
		fields["layer_file_count"] = len(i.layerFiles)
		fields["layer_files"] = i.layerFiles[:min(worktreeLayerFilesShown, len(i.layerFiles))]
		fields["layer_note"] = worktreeLayerNote
	}
}
