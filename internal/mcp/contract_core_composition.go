package mcp

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/search/rerank"
)

// A contract analysis owns identities and derived edges, never source files.
// Thus a fresh route cannot hide the handler's current core declarations.
type contractIdentityLayer struct{ *graph.OverlayLayer }

func (*contractIdentityLayer) HasFile(string) bool      { return false }
func (*contractIdentityLayer) IsTombstone(string) bool  { return false }
func (*contractIdentityLayer) FilePaths() []string      { return nil }
func (*contractIdentityLayer) CoversNodeID(string) bool { return false }

// contractCoreEdges retains core adjacency except the component replaced by
// the selected analysis. Provides/Consumes are removed only for contract
// endpoints; SQL/table dataflow using those same kinds remains core data.
type contractCoreEdges struct {
	graph.Reader
	ctx         context.Context
	contractIDs map[string]bool
	edgeTiming  *rerank.CoreEdgeTiming
	// exclusions shares the selected reader's contract-owned identity set
	// across batches and requests; nil reads every checked batch's endpoints.
	exclusions *contractCoreExclusionCache
}

// Base is the selected reader whose adjacency r filters.
func (r *contractCoreEdges) Base() graph.Reader { return r.Reader }

func (r *contractCoreEdges) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	return readSelectedReviewFileVersions(ctx, r.Reader, keys)
}

// SearchMutationRevision forwards the selected reader's invalidation token.
// Filtering adjacency changes no node identity, so the inner revision stays
// authoritative; a reader without one stays unknown.
func (r *contractCoreEdges) SearchMutationRevision() (uint64, bool) {
	return readerSearchMutationRevision(r.Reader)
}

// readerSearchMutationRevision reports reader's optional mutation revision
// without inventing one: a wrapper must not claim a revision its inner reader
// lacks, or a cursor would continue across an unobserved mutation.
func readerSearchMutationRevision(reader graph.Reader) (uint64, bool) {
	if revisioned, ok := reader.(interface{ SearchMutationRevision() (uint64, bool) }); ok {
		return revisioned.SearchMutationRevision()
	}
	if revisioned, ok := reader.(interface{ MutationRevision() uint64 }); ok {
		return revisioned.MutationRevision(), true
	}
	return 0, false
}

func (r *contractCoreEdges) visible(edge *graph.Edge) bool {
	if edge == nil || r.contractIDs[edge.From] || r.contractIDs[edge.To] {
		return false
	}
	switch edge.Kind {
	case graph.EdgeMatches, graph.EdgeBridges, graph.EdgeHandlesRoute, graph.EdgeReadsConfig:
		return false
	}
	return edge.Meta["via"] != "spring.Bean"
}

func (r *contractCoreEdges) filter(rows []*graph.Edge) []*graph.Edge {
	// Classify existing endpoint metadata in one local batch; this never
	// captures contract inputs or opens an analysis attachment.
	var ids []string
	for _, edge := range rows {
		if r.visible(edge) {
			ids = append(ids, edge.From, edge.To)
		}
	}
	var kinds map[string]graph.NodeKindRow
	var excluded map[string]struct{}
	if r.contractIDs == nil && len(ids) > 0 {
		var started time.Time
		if hasContractCoreReadErrors(r.ctx) {
			if r.edgeTiming != nil {
				r.edgeTiming.CheckedClassifiers++
				started = time.Now()
			}
			var read bool
			var err error
			excluded, read, err = r.checkedOwnedEndpoints(r.ctx, ids)
			if t := r.edgeTiming; t != nil {
				t.EndpointLookup += time.Since(started)
				if read {
					countContractCoreEndpointRead(t, ids)
				} else {
					t.EndpointCacheHits++
				}
			}
			if err != nil {
				recordContractCoreReadError(r.ctx, err)
				return nil
			}
		} else {
			// Potential writers keep the previous errorless classifier. A late
			// read refusal must never discard their committed mutation receipt.
			if r.edgeTiming != nil {
				countContractCoreEndpointRead(r.edgeTiming, ids)
				r.edgeTiming.LegacyClassifiers++
				started = time.Now()
			}
			nodes := r.GetNodesByIDs(ids)
			if r.edgeTiming != nil {
				r.edgeTiming.EndpointLookup += time.Since(started)
			}
			kinds = make(map[string]graph.NodeKindRow, len(nodes))
			for id, node := range nodes {
				if node != nil {
					kinds[id] = graph.NodeKindRow{Kind: node.Kind}
				}
			}
		}
	}
	owned := func(id string) bool {
		if excluded != nil {
			_, found := excluded[id]
			return found
		}
		row, found := kinds[id]
		return found && (row.Kind == graph.KindContract || row.Kind == graph.KindContractBridge || row.Kind == graph.KindConfigKey)
	}
	result := make([]*graph.Edge, 0, len(rows))
	for _, edge := range rows {
		if r.visible(edge) && !owned(edge.From) && !owned(edge.To) {
			result = append(result, edge)
		}
	}
	return result
}

// checkedOwnedEndpoints answers which of ids the contract analysis owns, and
// whether answering read the selected reader: a current cached identity set
// answers without a statement, otherwise one membership read of ids does.
func (r *contractCoreEdges) checkedOwnedEndpoints(ctx context.Context, ids []string) (map[string]struct{}, bool, error) {
	owned, read, err := r.exclusions.owned(ctx, r.Reader)
	if err != nil {
		return nil, read, err
	}
	if owned != nil {
		if !read {
			// A cached answer still ends with the request, as the read would.
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		return owned, read, nil
	}
	owned, err = graph.GetNodeIDsByKindsContext(ctx, r.Reader, ids, contractCoreOwnedKinds)
	return owned, true, err
}

// countContractCoreEndpointRead counts one endpoint lookup that read the
// selected reader, with its input and distinct IDs.
func countContractCoreEndpointRead(t *rerank.CoreEdgeTiming, ids []string) {
	t.EndpointReads++
	t.EndpointIDs += len(ids)
	unique := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id != "" {
			unique[id] = struct{}{}
		}
	}
	t.EndpointDistinctIDs += len(unique)
}

func (r *contractCoreEdges) GetOutEdges(id string) []*graph.Edge {
	return r.filter(r.Reader.GetOutEdges(id))
}
func (r *contractCoreEdges) GetInEdges(id string) []*graph.Edge {
	return r.filter(r.Reader.GetInEdges(id))
}
func (r *contractCoreEdges) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	if r.edgeTiming == nil {
		return r.filterBatch(r.Reader.GetOutEdgesByNodeIDs(ids))
	}
	t := r.edgeTiming
	if t.RawReads == 0 {
		t.ReaderType = fmt.Sprintf("%T", r.Reader)
	}
	started := time.Now()
	rows := r.Reader.GetOutEdgesByNodeIDs(ids)
	t.RawRead += time.Since(started)
	t.RawReads++
	for _, edges := range rows {
		t.RawRows += len(edges)
	}
	started = time.Now()
	filtered := r.filterBatch(rows)
	t.Filter += time.Since(started)
	for _, edges := range filtered {
		t.KeptRows += len(edges)
	}
	return filtered
}
func (r *contractCoreEdges) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return r.filterBatch(r.Reader.GetInEdgesByNodeIDs(ids))
}

// GetInEdgesByNodeIDsFromRepos applies the same edge mask to the selected
// reader's repository-narrowed incoming read. A selected reader without one,
// such as an overlay, declines, and the caller reads every incoming edge.
func (r *contractCoreEdges) GetInEdgesByNodeIDsFromRepos(ids, repos []string) (map[string][]*graph.Edge, bool, error) {
	scoped, ok := r.Reader.(graph.RepoScopedInEdgeReader)
	if !ok {
		return nil, false, nil
	}
	rows, handled, err := scoped.GetInEdgesByNodeIDsFromRepos(ids, repos)
	if err != nil || !handled {
		return nil, handled, err
	}
	return r.filterBatch(rows), true, nil
}

// ReadImpactEdges uses the walk's deadline for both adjacency and endpoint
// classification. Even light queries need metadata to withhold spring.Bean.
func (r *contractCoreEdges) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if r.ctx != nil && r.ctx.Err() != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, r.ctx.Err()
	}
	q.WithMeta = true
	return graph.ReadImpactEdges(ctx, r.Reader, ids, q.WithVisibility(r.visibleImpactEdges))
}

func (r *contractCoreEdges) visibleImpactEdges(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
	visible := rows[:0]
	var ids []string
	for _, edge := range rows {
		if r.visible(edge) {
			visible = append(visible, edge)
			if r.contractIDs == nil {
				ids = append(ids, edge.From, edge.To)
			}
		}
	}
	if len(ids) == 0 {
		return visible, ctx.Err()
	}
	owned, _, err := r.checkedOwnedEndpoints(ctx, ids)
	if err != nil {
		return nil, err
	}
	kept := visible[:0]
	for _, edge := range visible {
		_, from := owned[edge.From]
		_, to := owned[edge.To]
		if !from && !to {
			kept = append(kept, edge)
		}
	}
	return kept, ctx.Err()
}

// ImpactReachStore supplies coordination only. The masked reader, not the
// store, must answer all node and edge reads, including grouped walks.
func (r *contractCoreEdges) ImpactReachStore() graph.Store {
	store, _ := r.Reader.(graph.Store)
	return store
}

// ImpactReachContext uses store topology fences, but all edge and kind
// evidence comes through the selected reader. Never reuse a base record.
// A non-store selection (including overlays) walks the same masks live.
func (r *contractCoreEdges) ImpactReachContext(ctx context.Context, seedIDs []string) (d1, d2, d3 []reach.Entry, hit bool, status reach.Status) {
	store := r.ImpactReachStore()
	if store == nil {
		return nil, nil, nil, false, reach.Status{}
	}
	return reach.LookupSelectedContext(ctx, store, seedIDs, r)
}

func (r *contractCoreEdges) filterBatch(rows map[string][]*graph.Edge) map[string][]*graph.Edge {
	var all []*graph.Edge
	for _, edges := range rows {
		all = append(all, edges...)
	}
	visible := make(map[*graph.Edge]bool)
	for _, edge := range r.filter(all) {
		visible[edge] = true
	}
	result := make(map[string][]*graph.Edge, len(rows))
	for id, edges := range rows {
		for _, edge := range edges {
			if visible[edge] {
				result[id] = append(result[id], edge)
			}
		}
	}
	return result
}
func (r *contractCoreEdges) AllEdges() []*graph.Edge { return r.filter(r.Reader.AllEdges()) }
func (r *contractCoreEdges) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		if r.ctx != nil && r.ctx.Err() != nil {
			return
		}
		batch := make([]*graph.Edge, 0, 256)
		flush := func() bool {
			if r.ctx != nil && r.ctx.Err() != nil {
				return false
			}
			for _, edge := range r.filter(batch) {
				if !yield(edge) {
					return false
				}
			}
			batch = batch[:0]
			return true
		}
		for edge := range r.Reader.EdgesByKind(kind) {
			batch = append(batch, edge)
			if len(batch) == cap(batch) && !flush() {
				return
			}
		}
		flush()
	}
}

func (binding *contractAnalysisContext) composedReader(ctx context.Context, core graph.Reader) (graph.Reader, error) {
	binding.composedOnce.Do(func() {
		analysis, err := binding.analysisReader(ctx)
		if err != nil {
			binding.composedErr = err
			return
		}
		layer := &contractIdentityLayer{graph.NewOverlayLayer()}
		ids := make(map[string]bool)
		for _, kind := range []graph.NodeKind{graph.KindContract, graph.KindContractBridge, graph.KindConfigKey} {
			for node := range core.NodesByKind(kind) {
				if err := ctx.Err(); err != nil {
					binding.composedErr = err
					return
				}
				ids[node.ID] = true
				if analysis.GetNode(node.ID) == nil {
					layer.MarkRemoved(node.Name, node.ID)
				}
			}
			for node := range analysis.NodesByKind(kind) {
				ids[node.ID] = true
				layer.AddNode(node.FilePath, node)
			}
		}
		// The analysis reader is the contract attachment, not the store: its
		// edges are exactly the overlay being composed, so all of them apply.
		for _, edge := range analysis.AllEdges() {
			layer.AddEdge(edge)
		}
		binding.composedLayer = layer
		binding.composed = graph.NewOverlaidViewWithLayer(newContractCoreEdges(core, ctx, ids), layer)
	})
	if binding.composedErr != nil {
		binding.recordReadError(binding.composedErr)
		return nil, binding.composedErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return binding.composed, nil
}
