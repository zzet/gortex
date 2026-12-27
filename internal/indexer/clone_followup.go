package indexer

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A follow-up is the one place a working-tree delta may pay the full clone
// corpus read. Its parent is a composition of immutable generations, while
// each clone sidecar belongs to one generation. The selected row for a visible
// body must come from the generation that owns that node, never from a stale
// ancestor with the same ID.
type cloneFollowupProjection struct {
	repo  string
	rows  []cloneFollowupSignature
	stale []*graph.Edge // obsolete sparse-pass rows in the private generation
}

type cloneFollowupSignature struct {
	row      graph.CloneCorpusRow
	filePath string
}

type cloneFollowupEdgeKey struct {
	from, to, file string
	kind           graph.EdgeKind
	line           int
}

func cloneFollowupKey(e *graph.Edge) cloneFollowupEdgeKey {
	return cloneFollowupEdgeKey{e.From, e.To, e.FilePath, e.Kind, e.Line}
}

// The direct and diffused clone relations are both emitted by clones.go with
// this provenance and numeric similarity metadata. Other edge producers must
// keep their rows even if they use the semantically_related kind in future.
func cloneFollowupDerivedEdge(e *graph.Edge) bool {
	if e == nil || (e.Kind != graph.EdgeSimilarTo && e.Kind != graph.EdgeSemanticallyRelated) ||
		e.Origin != graph.OriginASTInferred || e.Meta == nil {
		return false
	}
	_, ok := e.Meta["similarity"]
	return ok
}

func cloneFollowupEdges(r graph.Reader, visible map[string]*graph.Node) map[cloneFollowupEdgeKey]*graph.Edge {
	out := make(map[cloneFollowupEdgeKey]*graph.Edge)
	for _, kind := range []graph.EdgeKind{graph.EdgeSimilarTo, graph.EdgeSemanticallyRelated} {
		for e := range r.EdgesByKind(kind) {
			if cloneFollowupDerivedEdge(e) && visible[e.From] != nil {
				out[cloneFollowupKey(e)] = e
			}
		}
	}
	return out
}

func cloneFollowupEdgeDiff(dw *graph.DeltaWriter, scratch *graph.Graph, visible map[string]*graph.Node) []*graph.Edge {
	prior := cloneFollowupEdges(dw.View(), visible)
	fresh := cloneFollowupEdges(scratch, visible)
	var remove, add []*graph.Edge
	for key, before := range prior {
		if after := fresh[key]; after == nil || !reflect.DeepEqual(before, after) {
			remove = append(remove, before)
		}
	}
	for key, after := range fresh {
		if before := prior[key]; before == nil || !reflect.DeepEqual(before, after) {
			add = append(add, after)
		}
	}
	less := func(a, b *graph.Edge) bool {
		ka, kb := cloneFollowupKey(a), cloneFollowupKey(b)
		if ka.from != kb.from {
			return ka.from < kb.from
		}
		if ka.to != kb.to {
			return ka.to < kb.to
		}
		if ka.kind != kb.kind {
			return ka.kind < kb.kind
		}
		if ka.file != kb.file {
			return ka.file < kb.file
		}
		return ka.line < kb.line
	}
	sort.Slice(remove, func(i, j int) bool { return less(remove[i], remove[j]) })
	sort.Slice(add, func(i, j int) bool { return less(add[i], add[j]) })
	if len(remove) > 0 {
		dw.RemoveEdgesExact(remove)
	}
	if len(add) > 0 {
		dw.AddBatch(nil, add)
	}
	return remove
}

func (b *SparseGenerationBuilder) needsCloneFollowup(req BuildRequest, report *BuildReport) bool {
	return req.followup && (len(req.RecomputeDerivedPaths) > 0 || len(report.ChangedBodyFiles) > 0) &&
		b.Config.Coverage.IsEnabled("clones")
}

// A manifest still needs the sparse builder's whole-index derivation. Compose
// its private, enriched output over the pinned parent before running the same
// detector as an edit delta. The delta here changes only clone adjacency;
// the sparse generation already owns its files and their sidecars.
func (b *SparseGenerationBuilder) projectSparseClones(ctx context.Context, req BuildRequest, handle *store_sqlite.Store, withdrawn map[string]struct{}, report *BuildReport) error {
	layer, err := graphview.NewGenerationLayerContext(ctx, handle)
	if err != nil {
		return err
	}
	dw := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(req.Base, layer), nil)
	projection, err := prepareCloneFollowup(ctx, req.Base, dw, handle, layer, req.RepoPrefix, b.Config.Coverage.ClonesThreshold())
	if err != nil {
		return err
	}
	payload := dw.Payload(nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	// The delta restates a changed source's whole outgoing set, including
	// unrelated edges. A source mask hides old rows below, but not the
	// sparse pass's own obsolete pairs in this generation.
	if removed := handle.RemoveEdgesExact(projection.stale); removed != len(projection.stale) {
		return fmt.Errorf("%w: removed %d of %d sparse clone edges", errCloneProjectionIntegrity, removed, len(projection.stale))
	}
	// Restating a partner's calls can materialize builtin sentinels. Keep
	// their stamped identities without taking over their own adjacency.
	var builtins []*graph.Node
	var claims []string
	for _, stub := range graph.BuiltinStubNodes(payload.Edges) {
		if layer.OwnsNodeIdentity(stub.ID) {
			continue
		}
		if stamped := req.Base.GetNode(stub.ID); stamped != nil {
			stub = stamped
		}
		builtins = append(builtins, stub)
		claims = append(claims, stub.ID)
	}
	if err := handle.AddBatchCheckedContext(ctx, builtins, payload.Edges); err != nil {
		return err
	}
	if err := handle.SetNodeIdentityReplacements(claims); err != nil {
		return err
	}
	markers := make([]store_sqlite.EdgeSourceMask, 0, len(payload.EdgeSources))
	for _, id := range payload.EdgeSources {
		if !layer.OwnsOutEdges(id) {
			markers = append(markers, store_sqlite.EdgeSourceMask{SourceID: id, Mode: store_sqlite.OwnershipReplace})
		}
		delete(withdrawn, builderMaskKey(id))
	}
	if err := handle.SetEdgeSourceMasks(markers); err != nil {
		return err
	}
	report.EdgeSourceMarkers += len(markers)
	if len(report.ContextPaths) > 0 {
		for _, edge := range payload.Edges {
			delete(withdrawn, edge.FilePath)
		}
		for _, change := range projection.rows {
			delete(withdrawn, change.filePath)
		}
		report.ContextPaths = slices.DeleteFunc(report.ContextPaths, func(path string) bool {
			_, readOnly := withdrawn[path]
			return !readOnly
		})
		report.ContextMasks = len(report.ContextPaths)
		masks := make([]store_sqlite.FileMask, 0, report.ContextMasks)
		for _, path := range report.ContextPaths {
			masks = append(masks, store_sqlite.FileMask{RepoPrefix: req.RepoPrefix, FilePath: path, Mode: store_sqlite.OwnershipContext})
		}
		if err := handle.SetFileMasks(masks); err != nil {
			return err
		}
	}
	return b.applyCloneFollowup(ctx, req, handle, projection, report)
}

// Reconcile the final generation counts after enrichment and partner
// overrides, not the pass counters. Only a successful projection can complete
// similarity.
func (b *SparseGenerationBuilder) applyCloneFollowup(ctx context.Context, req BuildRequest, handle *store_sqlite.Store, projection *cloneFollowupProjection, report *BuildReport) error {
	started := time.Now()
	detached, err := projection.apply(ctx, handle, req.Base)
	if err != nil {
		return fmt.Errorf("indexer: project clone follow-up: %w", err)
	}
	counts, err := handle.ScanRepoMemoryEstimates(ctx)
	if err != nil {
		return fmt.Errorf("indexer: count clone follow-up repo rows: %w", err)
	}
	report.NodeCount, report.EdgeCount = counts[req.RepoPrefix].NodeCount, counts[req.RepoPrefix].EdgeCount
	state, found, err := handle.GetRepoIndexState(req.RepoPrefix)
	if err != nil {
		return fmt.Errorf("indexer: read clone follow-up index state: %w", err)
	}
	if found {
		state.NodeCount, state.EdgeCount = report.NodeCount, report.EdgeCount
		if err := handle.SetRepoIndexState(state); err != nil {
			return fmt.Errorf("indexer: record clone follow-up repo counts: %w", err)
		}
	}
	if b.Logger != nil {
		b.Logger.Info("indexer: clone follow-up projection",
			zap.Int("signature_rows", len(projection.rows)),
			zap.Int("detached_nodes", detached),
			zap.Int("repo_nodes", report.NodeCount),
			zap.Float64("ms", float64(time.Since(started).Microseconds())/1000))
	}
	report.Work.mark("clone_followup_projection")
	report.cloneFollowupComplete = true
	return nil
}

// prepareCloneFollowup recomputes the exact repo-wide CMS, LSH and diffusion
// result on a private minimal graph. Only clone-derived differences are
// applied to the DeltaWriter; the signature projection waits until after
// semantic enrichment and is small enough to retain across that stage.
func prepareCloneFollowup(
	ctx context.Context, below LayerBase, dw *graph.DeltaWriter, current *store_sqlite.Store,
	sparse *graphview.GenerationLayer, repo string, threshold float64,
) (*cloneFollowupProjection, error) {
	if repo == "" {
		return nil, fmt.Errorf("clone follow-up requires a non-empty repository prefix")
	}
	base, ok := below.(commitLayerBase)
	if !ok {
		return nil, fmt.Errorf("clone follow-up requires a pinned composed ancestry, got %T", below)
	}
	type source struct {
		handle *store_sqlite.Store
		layer  graph.OverlayLayerReader
		rows   map[string]graph.CloneCorpusRow
	}
	// Base corpus participates only in corpus-backed views. Dedicated full
	// roots deliberately omit it, even if generation zero has matching IDs.
	sources := make([]source, 0, len(base.cloneSources)+2)
	baseIndex := -1
	if base.cloneCorpusBase != nil {
		baseIndex = len(sources)
		sources = append(sources, source{handle: base.cloneCorpusBase, rows: map[string]graph.CloneCorpusRow{}})
	}
	for _, generation := range base.cloneSources {
		if generation.Handle == nil || generation.Layer == nil {
			return nil, fmt.Errorf("clone follow-up has an unpinned generation source")
		}
		sources = append(sources, source{handle: generation.Handle, layer: generation.Layer, rows: map[string]graph.CloneCorpusRow{}})
	}
	currentIndex := len(sources)
	sources = append(sources, source{handle: current, rows: map[string]graph.CloneCorpusRow{}})
	visible := make(map[string]*graph.Node)
	wanted := make(map[string]*graph.Node)
	bodyless := make(map[string]int)
	owners := make(map[string]int)
	// Only functions and methods carry clone bodies, about a tenth of a
	// repository's nodes. The follow-up holds the lane every worktree build
	// waits for, so it reads no others and a cancel ends the read.
	bodies, err := dw.NodesInScopeContext(ctx, []string{repo}, nil, graph.KindFunction, graph.KindMethod)
	if err != nil {
		return nil, err
	}
	for _, n := range bodies {
		visible[n.ID] = n
		body, _ := n.Meta[cloneBodyMetaKey].(string)
		owner := -1
		if dw.CoversPath(n.FilePath) || (sparse != nil && sparse.HasFile(n.FilePath)) {
			owner = currentIndex
		} else {
			for i := len(base.cloneSources) - 1; i >= 0; i-- {
				layer := base.cloneSources[i].Layer
				if layer.HasFile(n.FilePath) || layer.OwnsNodeIdentity(n.ID) {
					owner = i + baseIndex + 1
					break
				}
			}
			if owner < 0 {
				owner = baseIndex
			}
		}
		if owner < 0 {
			return nil, fmt.Errorf("%w: no clone-corpus owner for visible body %s", errCloneProjectionIntegrity, n.ID)
		}
		if body == "" {
			if sig, _ := n.Meta[cloneSigMetaKey].(string); sig != "" {
				return nil, fmt.Errorf("%w: visible clone body %s has a signature without body identity", errCloneProjectionIntegrity, n.ID)
			}
			bodyless[n.ID] = owner
			continue
		}
		if strings.HasPrefix(body, "t") {
			continue // too short to have clone shingles
		}
		wanted[n.ID] = n
		owners[n.ID] = owner
	}

	// Page the pinned sources once each. An upper metadata-only identity
	// override may have no clone sidecar, but a file-owning layer must own its
	// own corpus. Never borrow an older token count for a zero-count row:
	// clone_body hashes unique shingles, not the repetition-sensitive length.
	for i := range sources {
		src := &sources[i]
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			page, err := src.handle.CloneCorpusPage(repo, after, cloneCorpusFinalizeBatch)
			if err != nil {
				return nil, fmt.Errorf("page clone corpus after %q: %w", after, err)
			}
			for _, row := range page {
				if wanted[row.NodeID] != nil {
					src.rows[row.NodeID] = row
				} else if _, check := bodyless[row.NodeID]; check {
					src.rows[row.NodeID] = row
				}
			}
			if len(page) < cloneCorpusFinalizeBatch {
				break
			}
			after = page[len(page)-1].NodeID
		}
	}
	for id, owner := range bodyless {
		path := visible[id].FilePath
		for i := owner; i >= 0; i-- {
			if _, exists := sources[i].rows[id]; exists {
				return nil, fmt.Errorf("%w: visible clone body %s has corpus without body identity", errCloneProjectionIntegrity, id)
			}
			if i == currentIndex || i == baseIndex ||
				(sources[i].layer != nil && sources[i].layer.HasFile(path)) {
				break // lower sidecars are hidden by this file owner
			}
		}
	}
	rows := make(map[string]graph.CloneCorpusRow, len(wanted))
	for id, n := range wanted {
		body, _ := n.Meta[cloneBodyMetaKey].(string)
		var selected graph.CloneCorpusRow
		found := false
		for i := owners[id]; i >= 0; i-- {
			if i < owners[id] {
				lower := sources[i].handle.GetNode(id)
				if lower == nil {
					if layer := sources[i].layer; layer != nil &&
						(layer.HasFile(n.FilePath) || layer.OwnsNodeIdentity(id)) {
						break // deletion or identity tombstone bars older rows
					}
					continue
				}
				lowerBody, _ := lower.Meta[cloneBodyMetaKey].(string)
				if lowerBody != body {
					break
				}
			}
			row, ok := sources[i].rows[id]
			if !ok {
				if i == currentIndex || i == baseIndex ||
					(sources[i].layer != nil && sources[i].layer.HasFile(n.FilePath)) {
					break // a file owner without its row cannot use stale ancestry
				}
				continue
			}
			if len(row.Shingles) == 0 {
				return nil, fmt.Errorf("%w: visible clone body %s has an empty shingle row", errCloneProjectionIntegrity, id)
			}
			selected, found = row, true
			break
		}
		if !found {
			return nil, fmt.Errorf("%w: visible shingled clone body %s has no owner corpus row", errCloneProjectionIntegrity, id)
		}
		if selected.TokenCount <= 0 && owners[id] == currentIndex {
			// The current parsed node still has its exact normalized length;
			// SQLite strips that transient Meta key from persisted nodes.
			selected.TokenCount = tokensFromMeta(n)
		}
		if selected.TokenCount <= 0 {
			return nil, fmt.Errorf("%w: visible clone body %s has no token count", errCloneProjectionIntegrity, id)
		}
		selected.RepoPrefix = repo
		rows[id] = selected
	}

	scratch := graph.New()
	nodes := make([]*graph.Node, 0, len(visible))
	for _, n := range visible {
		// No parent Meta map or mutable pointer enters the detector.
		nodes = append(nodes, &graph.Node{
			ID: n.ID, Kind: n.Kind, RepoPrefix: n.RepoPrefix,
			FilePath: n.FilePath, StartLine: n.StartLine,
		})
	}
	scratch.AddBatch(nodes, nil)
	pending := make([]graph.CloneCorpusRow, 0, len(rows))
	for _, row := range rows {
		row.Finalized, row.Signature = false, ""
		pending = append(pending, row)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].NodeID < pending[j].NodeID })
	for start := 0; start < len(pending); start += cloneCorpusFinalizeBatch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+cloneCorpusFinalizeBatch, len(pending))
		if err := scratch.BulkSetCloneCorpus(repo, pending[start:end]); err != nil {
			return nil, err
		}
	}
	_, baseline := detectClonesAndEmitEdgesWithBaselineCtx(ctx, scratch, repo, threshold, nil)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if baseline == nil || !baseline.complete {
		return nil, fmt.Errorf("clone follow-up did not finalize the composed corpus")
	}
	projection := &cloneFollowupProjection{repo: repo}
	after := ""
	for {
		page, err := scratch.CloneCorpusPage(repo, after, cloneCorpusFinalizeBatch)
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			prior := rows[row.NodeID]
			n := visible[row.NodeID]
			oldSig, _ := n.Meta[cloneSigMetaKey].(string)
			if !prior.Finalized || oldSig != row.Signature || prior.TokenCount != row.TokenCount {
				projection.rows = append(projection.rows, cloneFollowupSignature{row: row, filePath: n.FilePath})
			}
		}
		if len(page) < cloneCorpusFinalizeBatch {
			break
		}
		after = page[len(page)-1].NodeID
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	removed := cloneFollowupEdgeDiff(dw, scratch, visible)
	if sparse != nil {
		projection.stale = slices.DeleteFunc(removed, func(e *graph.Edge) bool {
			return !sparse.HasFile(e.FilePath) && !sparse.OwnsOutEdges(e.From)
		})
	}
	if unsupported := dw.Unsupported(); len(unsupported) > 0 {
		return nil, fmt.Errorf("clone follow-up edge changes unsupported: %s", strings.Join(unsupported, ", "))
	}
	return projection, nil
}

// apply runs after semantic enrichment. A partner's node is copied from the
// generation if enrichment wrote one, otherwise from the pinned parent; only
// clone_sig changes. Identity claims publish those rows without claiming the
// partner's file or its unrelated outgoing adjacency.
func (p *cloneFollowupProjection) apply(ctx context.Context, handle *store_sqlite.Store, below LayerBase) (int, error) {
	if p == nil {
		return 0, nil
	}
	var detached []*graph.Node
	var claims []string
	rows := make([]graph.CloneCorpusRow, 0, len(p.rows))
	masks, err := handle.FileMasksContext(ctx)
	if err != nil {
		return 0, err
	}
	coveredPaths := make(map[string]struct{}, len(masks))
	for _, mask := range masks {
		if mask.Mode == store_sqlite.OwnershipReplace {
			coveredPaths[mask.FilePath] = struct{}{}
		}
	}
	for _, change := range p.rows {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		id := change.row.NodeID
		_, covered := coveredPaths[change.filePath]
		n := handle.GetNode(id)
		if n == nil {
			if covered {
				return 0, fmt.Errorf("covered clone body %s is missing from the generation", id)
			}
			n = below.GetNode(id)
			if n == nil {
				return 0, fmt.Errorf("clone partner %s is missing from the parent", id)
			}
			copyNode := *n
			copyNode.Meta = make(map[string]any, len(n.Meta)+1)
			for key, value := range n.Meta {
				copyNode.Meta[key] = value
			}
			if change.row.Signature == "" {
				delete(copyNode.Meta, cloneSigMetaKey)
			} else {
				copyNode.Meta[cloneSigMetaKey] = change.row.Signature
			}
			detached = append(detached, &copyNode)
		}
		if !covered {
			claims = append(claims, id)
		}
		rows = append(rows, change.row)
	}
	if len(detached) > 0 {
		if err := handle.AddBatchChecked(detached, nil); err != nil {
			return 0, err
		}
	}
	for start := 0; start < len(rows); start += cloneCorpusFinalizeBatch {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := min(start+cloneCorpusFinalizeBatch, len(rows))
		if err := handle.BulkSetCloneCorpus(p.repo, rows[start:end]); err != nil {
			return 0, err
		}
	}
	if len(claims) > 0 {
		sort.Strings(claims)
		if err := handle.SetNodeIdentityReplacements(claims); err != nil {
			return 0, err
		}
	}
	return len(detached), ctx.Err()
}
