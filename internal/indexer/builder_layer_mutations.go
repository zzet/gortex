package indexer

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// lowerLayerMutations lets a sparse layer (commit or dirty) capability pass
// follow receiver-call chains and field lookups into the layer below when the
// layer itself did not read the rest of a package or a field's declaring file.
// Changed and deleted files (superseded) always read from the layer alone;
// unchanged files (including read-only context files whose calls were left
// unresolved or pointed at a moved callee in the sparse pass) prefer the
// base's resolved facts.
type lowerLayerMutations struct {
	ctx        context.Context
	base       LayerBase
	repo       string
	superseded map[string]struct{}
	declared   map[string]struct{}
	failed     atomic.Pointer[error]
}

func layerMutationLookupBelow(ctx context.Context, req BuildRequest, plan buildPlan) *lowerLayerMutations {
	if req.Base == nil || layerBaseIsEmpty(req.Base) {
		return nil
	}
	var declared map[string]struct{}
	if len(plan.declared) > 0 {
		declared = make(map[string]struct{}, len(plan.declared))
		for rel := range plan.declared {
			declared[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
		}
	}
	return &lowerLayerMutations{
		ctx:        ctx,
		base:       req.Base,
		repo:       req.RepoPrefix,
		superseded: supersededPaths(req, plan),
		declared:   declared,
	}
}

func (l *lowerLayerMutations) compose(layer graph.Store, seedDirs map[string]struct{}) receiverMutationReader {
	if l == nil {
		return layer
	}
	dirs := make(map[string]struct{}, len(seedDirs))
	for d := range seedDirs {
		dirs[d] = struct{}{}
	}
	return &composedMutationReader{
		layer:      layer,
		lower:      l,
		resolved:   make(map[string]*graph.Node),
		fromBase:   make(map[string]bool),
		inLayer:    make(map[string]bool),
		methodDirs: dirs,
	}
}

func (l *lowerLayerMutations) err() error {
	if l == nil {
		return nil
	}
	if failed := l.failed.Load(); failed != nil {
		return *failed
	}
	return nil
}

// composedMutationReader lives for one synchronous indirectMutationEdgesWithLower
// pass, so its per-ID node caches need no locking.
type composedMutationReader struct {
	layer      graph.Store
	lower      *lowerLayerMutations
	resolved   map[string]*graph.Node // nil entry records a confirmed miss
	fromBase   map[string]bool
	inLayer    map[string]bool
	methodDirs map[string]struct{}
}

func (c *composedMutationReader) isSuperseded(node *graph.Node) bool {
	if node == nil {
		return false
	}
	_, gone := c.lower.superseded[node.FilePath]
	return gone
}

func (c *composedMutationReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	var missing []string
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, cached := c.resolved[id]; cached {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		inLayer := c.layer.GetNodesByIDs(missing)
		var baseMissing []string
		for _, id := range missing {
			if layerNode := inLayer[id]; layerNode != nil {
				c.inLayer[id] = true
				if c.isSuperseded(layerNode) && strings.HasPrefix(id, layerNode.FilePath+"::") {
					c.resolved[id] = layerNode
					if layerNode.Kind == graph.KindMethod {
						c.methodDirs[nodePackageDir(layerNode.ID)] = struct{}{}
					}
					continue
				}
			}
			baseMissing = append(baseMissing, id)
		}
		var inBase map[string]*graph.Node
		if len(baseMissing) > 0 {
			inBase = receiverMutationNodes(lowerLayerReader(c.lower.base), baseMissing)
		}
		for _, id := range baseMissing {
			if baseNode := inBase[id]; baseNode != nil && !c.isSuperseded(baseNode) {
				c.resolved[id] = baseNode
				c.fromBase[id] = true
				if baseNode.Kind == graph.KindMethod {
					c.methodDirs[nodePackageDir(baseNode.ID)] = struct{}{}
				}
				continue
			}
			c.resolved[id] = inLayer[id]
			if inLayer[id] != nil && inLayer[id].Kind == graph.KindMethod {
				c.methodDirs[nodePackageDir(inLayer[id].ID)] = struct{}{}
			}
		}
	}
	out := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if node := c.resolved[id]; node != nil {
			out[id] = node
		}
	}
	return out
}

func (c *composedMutationReader) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	// Ensure node ownership (base vs layer vs absent) is resolved once per ID.
	c.GetNodesByIDs(ids)

	var layerIDs, baseIDs []string
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if c.inLayer[id] {
			layerIDs = append(layerIDs, id)
		}
		if c.fromBase[id] {
			baseIDs = append(baseIDs, id)
		}
	}

	var layerOut map[string][]*graph.Edge
	if len(layerIDs) > 0 {
		layerOut = filterReceiverMutationEdges(c.layer.GetOutEdgesByNodeIDs(layerIDs))
	}
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range layerIDs {
		if !c.fromBase[id] {
			out[id] = layerOut[id]
		}
	}
	if len(baseIDs) == 0 {
		return out
	}

	baseOut := receiverMutationOutEdges(lowerLayerReader(c.lower.base), baseIDs)
	var targetIDs []string
	for _, id := range baseIDs {
		for _, e := range baseOut[id] {
			// Only non-superseded receiver calls are followed by indirectMutationEdgesForRoots;
			// skip ordinary and superseded calls so lower-layer target lookups stay bounded.
			if e == nil {
				continue
			}
			if _, gone := c.lower.superseded[e.FilePath]; gone {
				continue
			}
			if !isReceiverCallEdge(e) || graph.IsUnresolvedTarget(e.To) {
				continue
			}
			targetIDs = append(targetIDs, e.To)
		}
	}
	var liveTargets map[string]*graph.Node
	if len(targetIDs) > 0 {
		liveTargets = c.GetNodesByIDs(targetIDs)
	}
	for _, id := range baseIDs {
		out[id] = mergeUnchangedOutEdges(baseOut[id], layerOut[id], c.lower.superseded, liveTargets)
	}
	return out
}

func receiverMutationNodes(r graph.Reader, ids []string) map[string]*graph.Node {
	if fast, ok := r.(graph.ReceiverMutationReader); ok {
		return fast.GetReceiverMutationNodesByIDs(ids)
	}
	return r.GetNodesByIDs(ids)
}

func receiverMutationOutEdges(r graph.Reader, ids []string) map[string][]*graph.Edge {
	if fast, ok := r.(graph.ReceiverMutationReader); ok {
		return fast.GetReceiverMutationOutEdgesByNodeIDs(ids)
	}
	return filterReceiverMutationEdges(graph.OutEdgesByNodeIDsOfKinds(r, ids, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeWrites}))
}

func filterReceiverMutationEdges(in map[string][]*graph.Edge) map[string][]*graph.Edge {
	if in == nil {
		return nil
	}
	out := make(map[string][]*graph.Edge, len(in))
	for id, edges := range in {
		var kept []*graph.Edge
		for _, e := range edges {
			if e != nil && (e.Kind == graph.EdgeWrites || isReceiverCallEdge(e)) {
				kept = append(kept, e)
			}
		}
		out[id] = kept
	}
	return out
}

func isReceiverCallEdge(e *graph.Edge) bool {
	rf, rs := receiverCallMeta(e)
	return rf != "" || rs
}

type mutationCallSite struct {
	line      int
	name      string
	recvField string
	recvSelf  bool
}

func callSiteOf(e *graph.Edge) mutationCallSite {
	rf, rs := receiverCallMeta(e)
	return mutationCallSite{line: e.Line, name: bareCallName(e.To), recvField: rf, recvSelf: rs}
}

// mergeUnchangedOutEdges keeps base's whole-repo resolved edges for an
// unchanged file, while allowing layer's unique matching resolved call to
// replace a base call that was unresolved (including repo-prefixed placeholders)
// or pointed at a deleted/moved target absent from the composed graph.
func mergeUnchangedOutEdges(
	baseEdges, layerEdges []*graph.Edge,
	superseded map[string]struct{},
	liveTargets map[string]*graph.Node,
) []*graph.Edge {
	type candidate struct {
		edge  *graph.Edge
		count int
	}
	resolvedInLayer := make(map[mutationCallSite]candidate)
	for _, e := range layerEdges {
		if !isReceiverCallEdge(e) || graph.IsUnresolvedTarget(e.To) {
			continue
		}
		site := callSiteOf(e)
		cur := resolvedInLayer[site]
		cur.count++
		if cur.count == 1 {
			cur.edge = e
		} else {
			cur.edge = nil
		}
		resolvedInLayer[site] = cur
	}
	var out []*graph.Edge
	for _, e := range baseEdges {
		if e == nil {
			continue
		}
		if _, gone := superseded[e.FilePath]; gone {
			continue
		}
		if isReceiverCallEdge(e) {
			deadTarget := graph.IsUnresolvedTarget(e.To) || liveTargets[e.To] == nil
			if deadTarget {
				if cand := resolvedInLayer[callSiteOf(e)]; cand.count == 1 && cand.edge != nil {
					out = append(out, cand.edge)
					continue
				}
			}
		}
		out = append(out, e)
	}
	return out
}

func (c *composedMutationReader) FindNodesByNames(names []string) map[string][]*graph.Node {
	return c.FindNodesByNamesInRepo(names, c.lower.repo)
}

func (c *composedMutationReader) FindNodesByNamesInRepo(names []string, repoPrefix string) map[string][]*graph.Node {
	var out map[string][]*graph.Node
	if finder, ok := c.layer.(graph.RepoNamesNodeFinder); ok {
		out = finder.FindNodesByNamesInRepo(names, repoPrefix)
	} else {
		out = c.layer.FindNodesByNames(names)
	}
	if out == nil {
		out = make(map[string][]*graph.Node, len(names))
	}
	existing := make(map[string]struct{})
	for _, nodes := range out {
		for _, node := range nodes {
			if node != nil {
				existing[node.ID] = struct{}{}
			}
		}
	}
	reader := lowerLayerReader(c.lower.base)
	var ids []string
	err := graph.VisitNodeDeclarationsByNamesInRepoContext(c.lower.ctx, reader, names, repoPrefix, func(n *graph.Node) bool {
		if n == nil || n.Kind != graph.KindField || c.isSuperseded(n) {
			return true
		}
		// Relies on receiverFieldsByName running after the forward walk so methodDirs is complete.
		if len(c.methodDirs) > 0 {
			if _, ok := c.methodDirs[nodePackageDir(n.ID)]; !ok {
				return true
			}
		}
		if _, seen := existing[n.ID]; seen {
			return true
		}
		ids = append(ids, n.ID)
		return true
	})
	if err != nil {
		c.lower.failed.CompareAndSwap(nil, &err)
		return out
	}
	if len(ids) == 0 {
		return out
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Hydrate Meta["receiver"] without decoding full node metadata.
	for _, node := range receiverMutationNodes(reader, ids) {
		if node == nil || node.Kind != graph.KindField || c.isSuperseded(node) {
			continue
		}
		out[node.Name] = append(out[node.Name], node)
	}
	return out
}

func (c *composedMutationReader) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	// Layer pass never expands backwards (expandFrom is always empty); delegate to layer.
	return c.layer.GetInEdgesByNodeIDs(ids)
}

// skippableDeclaredPaths returns declared context paths whose indirect
// mutation edges can be skipped as seeds because context separation withholds
// them unconditionally. Matches declaredCloneFilter.prepare: superseded paths
// and paths carrying a canonical contract or content node are kept.
func skippableDeclaredPaths(ctx context.Context, g graph.Store, lower *lowerLayerMutations) map[string]struct{} {
	if ctx == nil || len(lower.declared) == 0 {
		return nil
	}
	eligible := make(map[string]struct{}, len(lower.declared))
	for p := range lower.declared {
		if _, sup := lower.superseded[p]; sup {
			continue
		}
		eligible[p] = struct{}{}
	}
	if len(eligible) == 0 {
		return nil
	}
	if batch, ok := g.(interface {
		NodesByKindsContext(context.Context, []graph.NodeKind) ([]*graph.Node, error)
	}); ok {
		blockers, err := batch.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract, graph.KindDoc})
		if err != nil {
			return nil
		}
		for _, n := range blockers {
			if n != nil && (n.Kind == graph.KindContract || graph.IsContentNode(n)) {
				delete(eligible, n.FilePath)
			}
		}
		return eligible
	}
	for _, kind := range []graph.NodeKind{graph.KindContract, graph.KindDoc} {
		for n := range g.NodesByKind(kind) {
			if n != nil && (n.Kind == graph.KindContract || graph.IsContentNode(n)) {
				delete(eligible, n.FilePath)
			}
		}
	}
	return eligible
}

func indirectMutationEdgesWithLower(g graph.Store, lower *lowerLayerMutations) []indirectMutSpec {
	skipDeclared := skippableDeclaredPaths(lower.ctx, g, lower)
	var seeds []*graph.Node
	seedDirs := make(map[string]struct{})
	for n := range g.NodesByKind(graph.KindMethod) {
		if n == nil || n.Meta == nil {
			continue
		}
		if rt, _ := n.Meta["receiver"].(string); rt != "" {
			if _, skip := skipDeclared[n.FilePath]; skip && !resolver.IsObserverRegistrar(n.Name) {
				// Observer-channel synthesis reads declared registrars' indirect field edges before separation.
				continue
			}
			seeds = append(seeds, n)
			seedDirs[nodePackageDir(n.ID)] = struct{}{}
		}
	}
	if len(seeds) == 0 {
		return nil
	}
	specs, _ := indirectMutationEdgesForRoots(lower.compose(g, seedDirs), seeds, map[string]struct{}{})
	return specs
}
