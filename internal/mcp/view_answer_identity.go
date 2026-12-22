package mcp

import (
	"context"
	"slices"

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
	// layerFiles are the first worktreeLayerFilesShown files the worktree's
	// own generations serve, in path order, and layerFileCount is how many
	// there are in all. See worktreeLayerFiles.
	layerFiles     []string
	layerFileCount int
}

// worktreeLayerNote tells a client what layer_files means for the answer.
//
// Whether a semantic provider ran over a layer depends on the build: a commit
// layer runs the Go type checker, a working-tree build runs its enrichment
// unless it deferred it to a follow-up, and a whole-repository provider (a
// SCIP index) runs on none of them. The note therefore says only that one may
// not have run, which holds for every layer.
//
// The list is file coverage only. A sparse generation can replace the
// outgoing links of files it does not claim, so the note promises nothing
// about where links in other files come from.
const worktreeLayerNote = "layer_files is file coverage: the files this checkout's own layers serve, which " +
	"differ from the base or depend on files that do. Gortex's own passes re-derived them here. A semantic " +
	"provider (the Go type checker, a language server, a SCIP index) may not have run over them in these " +
	"layers, so its links for these files may be missing or the base's. The list says nothing about links " +
	"in other files."

// worktreeLayerNoteTruncated is added to the note when layer_files lists only
// some of the layers' files, so a client does not take an unlisted file for
// one the base serves.
const worktreeLayerNoteTruncated = " layer_files lists only the first of them in path order (layer_file_count " +
	"has the total), so a file it does not list may still be one of them."

// worktreeLayerFilesShown bounds the file list a rider carries.
const worktreeLayerFilesShown = 16

// worktreeAnswerIdentity derives the identity of a materialized checkout view.
//
// The view pinned the route at CheckoutRouteEpoch and keeps the row it pinned,
// so the commit generation comes from that snapshot. That holds for a view of
// the working tree a checkout mutation withdrew too: its pinned route is the
// pending one, which names the commit generation but not the working-tree
// layer the view composed. A view with no pinned route falls back to a route
// row read back at the same epoch, since every route write bumps the epoch
// (FlipCheckoutRoute / FlipCheckoutRouteSlot). When the route has moved since,
// the generations are recovered from the view itself instead: the dirty
// generation is its working-tree layer, and the commit generation is the first
// non-dirty generation below it — a dirty layer may sit on a chain of this
// checkout's earlier working-tree generations, so its immediate base is not
// necessarily the commit layer. A catalog read that fails leaves the affected
// fields out rather than guessing.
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
	identity.layerFiles, identity.layerFileCount = worktreeLayerFiles(view.GenerationSources())
	if pinned, ok := view.CheckoutMutationRoute(); ok && pinned.CommitGenerationID > 0 {
		identity.commitGenerationID = pinned.CommitGenerationID
	}
	if s == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return identity
	}
	catalog := s.materializer.Catalog
	if identity.commitGenerationID == 0 {
		if route, found, err := catalog.GetCheckoutRoute(ctx, checkout.CheckoutID); err == nil && found &&
			route.RouteEpoch == view.CheckoutRouteEpoch && route.DirtyGenerationID == identity.dirtyGenerationID {
			identity.commitGenerationID = route.CommitGenerationID
		}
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
// serve: the paths whose highest claiming layer is the commit layer or a
// working-tree layer, and which that layer serves rather than deletes. It
// returns the first worktreeLayerFilesShown paths in path order and how many
// there are in all.
//
// The committed base the view composes over is a generation too, and it claims
// every file of the repository. It sits below every one of the checkout's own
// layers, so it can never be the highest claim on a path one of them claims,
// and a path only it claims is not listed. Everything below the lowest own
// layer is therefore skipped before any path is read: walking the base cloned
// and compared every file of the repository on each answer, only to discard
// them.
//
// "exact" on a worktree answer means the view that answered is the one that
// was asked for; it says nothing about how its links were derived. A worktree
// is its base plus these layers, which Gortex's own passes re-derive and over
// which a semantic provider may not have run (worktreeLayerNote). Without this
// a client could not tell that a who-calls answer touching a changed C# file
// was a guess while the same question one file over came from the compiler.
//
// It reads only the layers the view already holds. Their masks come from the
// materializer's layer cache, so an answer costs no store or catalog read for
// this.
func worktreeLayerFiles(sources []graphview.GenerationSource) ([]string, int) {
	lowestOwn := slices.IndexFunc(sources, func(source graphview.GenerationSource) bool {
		return source.Layer != nil && worktreeOwnGenerationKind(source.Kind)
	})
	if lowestOwn < 0 {
		return nil, 0
	}
	layers := make([]worktreeLayer, 0, len(sources)-lowestOwn)
	for _, source := range sources[lowestOwn:] {
		if source.Layer == nil {
			continue
		}
		layers = append(layers, worktreeLayer{paths: source.Layer, own: worktreeOwnGenerationKind(source.Kind)})
	}
	return mergeLayerFiles(layers, worktreeLayerFilesShown)
}

// worktreeOwnGenerationKind reports whether a generation kind is one of the
// checkout's own layers (its commit layer or a working-tree layer) rather than
// the committed base.
func worktreeOwnGenerationKind(kind string) bool {
	return kind == worktreeCommitGenerationKind || kind == worktreeDirtyGenerationKind
}

// worktreeLayerPaths is the part of a generation's ownership contract the
// file list reads (graph.OverlayLayerReader).
type worktreeLayerPaths interface {
	FilePaths() []string
	IsTombstone(graphPath string) bool
}

// worktreeLayer is one generation of the stack, and whether it is one of the
// checkout's own layers rather than the committed base.
type worktreeLayer struct {
	paths worktreeLayerPaths
	own   bool
}

// mergeLayerFiles walks the layers' sorted path lists together, so the union
// is counted without a set and only the first limit paths are kept. The
// layers are bottom first, as GenerationSources lists them, and the highest
// layer that claims a path decides it, as the composed reader does: the path
// counts when that layer is one of the checkout's own and serves the path
// rather than deleting it. A working-tree layer that deletes a file the commit
// layer replaced hides it; one that restores a file a lower layer deleted
// serves it.
func mergeLayerFiles(layers []worktreeLayer, limit int) (shown []string, count int) {
	lists := make([][]string, len(layers))
	for i, layer := range layers {
		lists[i] = layer.paths.FilePaths()
	}
	next := make([]int, len(lists))
	for {
		path, found := "", false
		for i, list := range lists {
			if next[i] < len(list) && (!found || list[next[i]] < path) {
				path, found = list[next[i]], true
			}
		}
		if !found {
			return shown, count
		}
		served := false
		for i, list := range lists {
			if next[i] < len(list) && list[next[i]] == path {
				served = layers[i].own && !layers[i].paths.IsTombstone(path)
				next[i]++
			}
		}
		if !served || path == "" {
			continue
		}
		count++
		if len(shown) < limit {
			shown = append(shown, path)
		}
	}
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
	if i.layerFileCount > 0 {
		fields["layer_file_count"] = i.layerFileCount
		fields["layer_files"] = i.layerFiles
		note := worktreeLayerNote
		if i.layerFileCount > len(i.layerFiles) {
			fields["layer_files_truncated"] = true
			note += worktreeLayerNoteTruncated
		}
		fields["layer_note"] = note
	}
}
