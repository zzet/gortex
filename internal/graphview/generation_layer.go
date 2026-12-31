package graphview

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// GenerationLayer reads one persisted payload generation as an overlay
// layer, so a generation composes over the layer beneath it through the
// same graph.OverlaidView the in-memory editor-buffer layer uses.
//
// The handle is pinned to the generation, and every read it serves
// already binds that generation, so the layer never has to filter what
// storage hands back: what the handle returns IS what this layer
// carries. The three ownership questions the composition asks on top of
// the payload — which paths the generation claims, which identities it
// removed, whose outgoing edge set it replaced — come from the
// generation's masks.
//
// # What the masks mean here
//
//   - A file mask covers a path when it says replace or delete;
//     either way the layer below stops showing through for the nodes
//     that live at the path and the edges recorded there. Edges the
//     layer below recorded in OTHER paths keep showing through even
//     when they leave a symbol at a claimed one — the generation did
//     not re-derive the file that holds them. A delete mask
//     additionally reports the path as a tombstone, so the composition
//     answers it as empty rather than from the layer's own payload.
//   - A CONTEXT mask covers nothing. It is the generation saying it
//     read the path to resolve its own change set and claims nothing
//     about it, so the layer below answers for the file whole —
//     identity, adjacency and every derived output it carries. The
//     layer treats such a path as if the generation had no payload for
//     it at all: not claimed, not a tombstone, absent from FilePaths,
//     and — should a row nevertheless be carried at one — never served
//     from this layer, so a carried context row can no more shadow the
//     layer below than duplicate it. Publish validation refuses the
//     mask over payload (store_sqlite.ValidateGenerationMasks), which
//     makes that last defence a second lock rather than the only one.
//   - A node tombstone removes one identity the generation did not
//     re-emit and whose file it does not claim.
//   - An edge-source marker replaces one node's outgoing edge set
//     without claiming the node: a rename in one file retargets the
//     calls made from an untouched one, and re-deriving the whole
//     untouched file to say so would defeat the sparse generation.
//     Such a source owns its adjacency and nothing else — the node
//     itself keeps coming from the layer below.
//
// # Cost model
//
// The composition asks two kinds of question: membership probes, which
// it runs per node or per edge, and content reads, which it runs per
// key the caller named. They are served differently on purpose.
//
//   - Prefetched whole, once, at construction: covered paths, node-identity
//     masks, edge-source markers, and summaries fetched ONLY for mask IDs.
//     Membership probes run per lower node/edge without per-row SQL; ordinary
//     file deltas perform no upper-node enumeration for identity membership.
//   - Point reads, memoized for the layer's lifetime: NodeByID (misses
//     included, so a repeated absence costs one query too) and FileNodes
//     (prefetched per touched file, since a file's nodes are always
//     wanted together). OwnsNodeIdentity is the one probe that is not
//     answered from memory alone — it falls through to NodeByID — and it
//     is asked only about identities whose file the generation claims,
//     which the prefetched mask set settles first.
//   - Bounded indexed queries, not memoized: NodeByQualName, NodesByName,
//     OutEdges and InEdges. Each is one indexed seek and the composition
//     asks each at most once per distinct key.
//   - Materialized once: Nodes, NamedNodes and Edges. Their callers are
//     the bulk readers, which are already walking the whole graph, and a
//     generation is by construction sparse — the materialization is
//     bounded by what the generation re-derived, not by the corpus.
//
// The caches live exactly as long as the layer and are shared with
// nothing else. That is what makes them safe to hold without an
// invalidation path: a published generation is immutable, and the lease
// a materialized view holds refuses its retirement, so nothing the layer
// memoized can change underneath it. A generation rebuilt after
// retirement is a new id read through a new layer with an empty cache.
//
// # Precondition
//
// A stored node at a masked path participates in whole-file replacement.
// An explicit node-identity mask speaks for its ID outside masked files.
// Identity-only replacement preserves adjacency; legacy tombstones retain
// their old outgoing-set ownership with or without a carried node row.
// Payload and masks must be immutable before construction; this cached layer
// is not a live BUILDING-generation reader.
//
// A GenerationLayer is safe for concurrent reads from one request.
type GenerationLayer struct {
	handle *store_sqlite.Store
	// Checked projections reject masks materialized before a row correction.
	inputRevision store_sqlite.PayloadInputRevision
	// Set by the materializer before publication. A healthy checkout must
	// not inherit filesystem failures from its designated primary.
	failureRepoPrefix string
	failureRepoScoped bool

	// covered maps a covered graph path to what the generation claims
	// about it. Both modes hide the layer below; only delete tombstones.
	// A mask also carries the repo prefix, which is not part of this key:
	// every path in the graph is already repo-prefixed, so the prefix
	// column repeats what the path says rather than qualifying it.
	covered map[string]store_sqlite.OwnershipMode
	// paths is covered's key set in sorted order, built once because
	// FilePaths promises that order.
	paths []string
	// contextPaths are the paths the generation declared read-only
	// context. They are deliberately NOT in covered: the generation
	// states no claim over them, so every ownership question about one
	// answers "the layer below". contextList is the sorted key set.
	contextPaths map[string]struct{}
	contextList  []string
	// removed is the node-tombstone set, and removedIDs its sorted form.
	removed   map[string]struct{}
	removedID []string
	// edgeSources is the set of nodes whose outgoing edge set this
	// generation replaces without claiming their file.
	edgeSources map[string]struct{}

	// Explicit mask-backed rows at unclaimed paths carry node identity. The
	// checked marker-ID projection is captured once for this immutable layer;
	// lower-row membership probes never turn into per-row SQL.
	detachedIDs map[string]struct{}
	// claimedIDs are identity-claimed rows carried at a covered path whose
	// identity names no covered path (a shared registry row a file emits
	// under an identity of its own). The file mask serves the row with its
	// file; the claim is what makes the generation speak for the identity.
	claimedIDs          map[string]struct{}
	detachedNodes       []graph.Node
	detachedFileIndexes map[string][]int
	detachedPaths       map[string]struct{}
	detachedRepos       map[string]struct{}

	mu        sync.Mutex
	nodeByID  map[string]*graph.Node
	fileNodes map[string][]*graph.Node

	nodesOnce sync.Once
	nodes     []*graph.Node
	named     map[string][]*graph.Node

	edgesOnce sync.Once
	edges     []*graph.Edge

	// presenceOnce caches whether the generation holds node and edge rows of
	// its own. A generation is immutable once a layer is opened over it, so a
	// layer without rows answers its row reads without SQL — its masks still
	// apply through the composed view. The live chain carries such levels
	// (a clean commit generation, an unchanged dirty layer).
	presenceOnce sync.Once
	hasNodes     bool
	hasEdges     bool

	// rowsRef is the generation's shared row slot (generation_layer_rows.go):
	// when a small generation's rows are preloaded, the layer answers its
	// point and batch row reads from them instead of SQL.
	rowsRef *generationRowsRef
}

// payloadPresence reports, once per layer, whether the generation carries
// node rows and edge rows.
func (l *GenerationLayer) payloadPresence() (nodes, edges bool) {
	l.presenceOnce.Do(func() {
		l.hasNodes, l.hasEdges = l.handle.GenerationPayloadPresence()
	})
	return l.hasNodes, l.hasEdges
}

func (l *GenerationLayer) noNodeRows() bool {
	nodes, _ := l.payloadPresence()
	return !nodes
}

func (l *GenerationLayer) noEdgeRows() bool {
	_, edges := l.payloadPresence()
	return !edges
}

// Compile-time assertion that the persisted layer answers the same
// contract the in-memory one does.
var _ graph.OverlayLayerReader = (*GenerationLayer)(nil)

// NewGenerationLayer reads a generation's masks and returns the layer
// over them. handle must be pinned to the generation being read; a base
// handle states no ownership claims and would compose as a layer that
// covers nothing, so it is refused rather than silently serving an empty
// overlay.
// ProjectionHandle borrows the exact physical input of this immutable layer.
// The caller must already own the view/lease; it is not a new selection.
func (l *GenerationLayer) ProjectionHandle() *store_sqlite.Store { return l.handle }

// ProjectionRevision is the input revision at which this layer materialized its
// masks. It carries no store ownership and never substitutes for checked reads.
func (l *GenerationLayer) ProjectionRevision() store_sqlite.PayloadInputRevision {
	return l.inputRevision
}

func NewGenerationLayer(handle *store_sqlite.Store) (*GenerationLayer, error) {
	return NewGenerationLayerContext(context.Background(), handle)
}

// NewGenerationLayerContext builds one immutable generation layer while
// honoring cancellation across every mask read. NewGenerationLayer preserves
// the historical background-context behavior for callers without a request
// lifetime to propagate.
func NewGenerationLayerContext(ctx context.Context, handle *store_sqlite.Store) (*GenerationLayer, error) {
	if handle == nil {
		return nil, fmt.Errorf("graphview: generation layer needs a store handle")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	generation := handle.ViewGeneration()
	if generation <= 0 {
		return nil, fmt.Errorf("graphview: generation layer needs a derived generation, got %d", generation)
	}

	inputRevision := handle.PayloadInputRevision()
	fileMasks, err := handle.FileMasksContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("graphview: read file masks of generation %d: %w", generation, err)
	}
	// Read the node masks once. Derive legacy removals from the same checked
	// enumeration rather than adding a second query for identity-only masks.
	identityMasks, err := handle.NodeIdentityMasksContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("graphview: read node identity masks of generation %d: %w", generation, err)
	}
	var tombstones []string
	for _, mask := range identityMasks {
		if mask.Kind == store_sqlite.NodeIdentityMaskLegacy {
			tombstones = append(tombstones, mask.NodeID)
		}
	}
	edgeSources, err := handle.EdgeSourceMasksContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("graphview: read edge-source masks of generation %d: %w", generation, err)
	}
	// Fetch only explicit marker IDs, never enumerate the upper payload.
	// An empty marker set performs no node query.
	summaries, err := handle.NodeIdentityMaskSummariesContext(ctx, identityMasks)
	if err != nil {
		return nil, fmt.Errorf("graphview: read node identities of generation %d: %w", generation, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l := &GenerationLayer{
		inputRevision: inputRevision,
		handle:        handle,
		covered:       make(map[string]store_sqlite.OwnershipMode, len(fileMasks)),
		removed:       make(map[string]struct{}, len(tombstones)),
		removedID:     slices.Clone(tombstones),
		edgeSources:   make(map[string]struct{}, len(edgeSources)),
		nodeByID:      make(map[string]*graph.Node),
		fileNodes:     make(map[string][]*graph.Node),
		rowsRef:       &generationRowsRef{},
	}
	for _, mask := range fileMasks {
		switch mask.Mode {
		case store_sqlite.OwnershipReplace, store_sqlite.OwnershipDelete:
			l.covered[mask.FilePath] = mask.Mode
		case store_sqlite.OwnershipContext:
			if l.contextPaths == nil {
				l.contextPaths = make(map[string]struct{})
			}
			l.contextPaths[mask.FilePath] = struct{}{}
		default:
			// A mode this reader does not know cannot be composed: every
			// arm below would have to guess whether it hides the layer
			// beneath. Refusing is the same answer the store's publish
			// validation gives such a row.
			return nil, fmt.Errorf(
				"graphview: generation %d claims %q on %q with an unknown ownership mode",
				generation, mask.Mode, mask.FilePath)
		}
	}
	l.paths = slices.Sorted(maps.Keys(l.covered))
	l.contextList = slices.Sorted(maps.Keys(l.contextPaths))
	for _, id := range tombstones {
		l.removed[id] = struct{}{}
	}
	slices.Sort(l.removedID)
	for _, mask := range edgeSources {
		l.edgeSources[mask.SourceID] = struct{}{}
	}
	for _, node := range summaries {
		if node == nil || node.ID == "" {
			return nil, fmt.Errorf("graphview: invalid node identity in generation %d", generation)
		}
		if l.HasFile(node.FilePath) || l.isContextPath(node.FilePath) {
			if l.HasFile(node.FilePath) && !l.CoversNodeID(node.ID) {
				if l.claimedIDs == nil {
					l.claimedIDs = make(map[string]struct{})
				}
				l.claimedIDs[node.ID] = struct{}{}
			}
			continue
		}
		if l.detachedIDs == nil {
			l.detachedIDs = make(map[string]struct{})
			l.detachedPaths = make(map[string]struct{})
			l.detachedRepos = make(map[string]struct{})
			l.detachedFileIndexes = make(map[string][]int)
		}
		l.detachedIDs[node.ID] = struct{}{}
		l.detachedFileIndexes[node.FilePath] = append(l.detachedFileIndexes[node.FilePath], len(l.detachedNodes))
		l.detachedNodes = append(l.detachedNodes, *node)
		l.detachedPaths[node.FilePath] = struct{}{}
		l.detachedRepos[node.RepoPrefix] = struct{}{}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.inputRevision != handle.PayloadInputRevision() {
		return nil, graph.ErrContractProjectionStale
	}
	return l, nil
}

// HasFile reports whether the generation claims a path, under either
// ownership mode.
func (l *GenerationLayer) HasFile(graphPath string) bool {
	_, ok := l.covered[graphPath]
	return ok
}

// IsTombstone reports whether the generation's claim on a path is a
// deletion, so nothing below shows through and the layer itself carries
// nothing for it either.
func (l *GenerationLayer) IsTombstone(graphPath string) bool {
	return l.covered[graphPath] == store_sqlite.OwnershipDelete
}

// FilePaths lists every claimed path in sorted order. A context path is not
// claimed and is deliberately absent: a caller walking this list is walking
// what the generation speaks for.
func (l *GenerationLayer) FilePaths() []string { return slices.Clone(l.paths) }

// ContextPaths lists, in sorted order, the paths the generation declared it
// read as context and claims nothing about. It is the audit surface for the
// separation — a reader can tell "the generation was silent about this path"
// from "the generation read it and decided the layer below still answers".
func (l *GenerationLayer) ContextPaths() []string { return slices.Clone(l.contextList) }

// isContextPath reports whether the generation declared a path read-only
// context. The nil-map fast path keeps every per-row probe below free for the
// ordinary generation, which declares none.
func (l *GenerationLayer) isContextPath(graphPath string) bool {
	if len(l.contextPaths) == 0 || graphPath == "" {
		return false
	}
	_, ok := l.contextPaths[graphPath]
	return ok
}

// servesNode reports whether a row this layer's handle returned may be served
// from this layer. Payload at a context path may not: the generation carries
// it only as the by-product of a pass it ran for other files, and the layer
// below is the one that speaks for the path.
func (l *GenerationLayer) servesNode(node *graph.Node) bool {
	return node != nil && !l.isContextPath(node.FilePath)
}

// servesEdge is servesNode for the adjacency side, keyed by the file the edge
// was recorded in — the same key the file masks settle edges by.
func (l *GenerationLayer) servesEdge(edge *graph.Edge) bool {
	return edge != nil && !l.isContextPath(edge.FilePath)
}

// serveNodes filters a batch answer, returning the input untouched when the
// generation declares no context at all.
func (l *GenerationLayer) serveNodes(nodes []*graph.Node) []*graph.Node {
	if len(l.contextPaths) == 0 || len(nodes) == 0 {
		return nodes
	}
	out := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		if l.servesNode(node) {
			out = append(out, node)
		}
	}
	return out
}

// serveEdges is serveNodes for edges.
func (l *GenerationLayer) serveEdges(edges []*graph.Edge) []*graph.Edge {
	if len(l.contextPaths) == 0 || len(edges) == 0 {
		return edges
	}
	out := make([]*graph.Edge, 0, len(edges))
	for _, edge := range edges {
		if l.servesEdge(edge) {
			out = append(out, edge)
		}
	}
	return out
}

// CoversNodeID reports whether the generation claims the file an ID
// belongs to. A symbol ID carries its file before the "::" separator; a
// file node's ID is the bare path, which IDFile reports as no file, so
// the ID itself is checked against the covered set.
func (l *GenerationLayer) CoversNodeID(id string) bool {
	if id == "" {
		return false
	}
	if file := graph.IDFile(id); file != "" {
		return l.HasFile(file)
	}
	return l.HasFile(id)
}

// OwnsNodeIdentity reports whether the generation speaks for an ID.
// An explicit identity-only marker replaces a node without owning outgoing
// adjacency. Legacy tombstones preserve their independent outgoing claim.
func (l *GenerationLayer) OwnsNodeIdentity(id string) bool {
	if id == "" {
		return false
	}
	if l.IsRemovedID(id) {
		return true
	}
	if _, replaced := l.detachedIDs[id]; replaced {
		return true
	}
	if _, claimed := l.claimedIDs[id]; claimed {
		return true
	}
	return l.CoversNodeID(id) && l.NodeByID(id) != nil
}

// OwnsOutEdges reports whether the generation replaces a node's whole
// outgoing edge set wherever the layer below recorded it. Claiming the
// node's file is deliberately NOT such a claim: re-deriving a file
// re-derives the edges recorded in it, and the composition settles
// those against the generation's file masks, edge by edge. What is left
// here is the adjacency no file mask reaches — a tombstoned identity,
// and an edge-source replacement marker, which is the case a
// file-granular layer cannot express: the node stays where it was and
// only what it points at moved.
//
// An explicit marker is honoured for a source at a claimed path too. The
// sparse builder never writes one there (its markers cover unclaimed sources
// only), but a per-file delta does when an evicted symbol's edges recorded in
// OTHER files changed: the marker replaces exactly that symbol's adjacency,
// where claiming the other files instead would hide their side tables.
func (l *GenerationLayer) OwnsOutEdges(id string) bool {
	if id == "" {
		return false
	}
	if _, marked := l.edgeSources[id]; marked {
		return true
	}
	if l.CoversNodeID(id) {
		return false
	}
	// Identity-only masks do not own adjacency. Legacy tombstones retain
	// outgoing ownership, whether or not they also carry a node row.
	return l.IsRemovedID(id)
}

// IsRemovedID reports whether the generation tombstoned an identity.
func (l *GenerationLayer) IsRemovedID(id string) bool {
	_, ok := l.removed[id]
	return ok
}

// RemovedIDs iterates the tombstoned identities.
func (l *GenerationLayer) RemovedIDs() iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, id := range l.removedID {
			if !yield(id) {
				return
			}
		}
	}
}

// IsNameRemoved reports whether the generation hid the ID a lower layer
// carries under this short name. The tombstone table records identities,
// not names, and hiding a tombstoned identity is right under whatever
// name it was found by, so the name is not consulted.
func (l *GenerationLayer) IsNameRemoved(_, id string) bool { return l.IsRemovedID(id) }

// RemovedIDsForName lists the identities the generation can hide from a
// name lookup. It is the whole tombstone set rather than a per-name
// slice, for the same reason IsNameRemoved ignores the name: the
// persisted tombstones are identities. The set is used to compensate a
// bounded page for rows that may vanish, so naming an identity that this
// particular lookup could not have returned costs a slot in that
// compensation and changes no answer.
//
// The cost is a slot, not nothing: the bounded exact-name projection
// budgets its inspection over this set, so a generation carrying more
// tombstones than that budget makes the projection refuse with its
// typed limit error for every name, not only for the removed ones.
// Narrowing the set would mean guessing which name a removed identity
// was known by, and a wrong guess leaves a row in the page that the
// generation removed — a stale answer instead of a refused one.
func (l *GenerationLayer) RemovedIDsForName(name string) []string {
	if name == "" || len(l.removedID) == 0 {
		return nil
	}
	return slices.Clone(l.removedID)
}

// NodeByID returns the generation's node for an ID, or nil when it
// carries none. Misses are memoized too: an ID the composition probes
// repeatedly costs one query whether or not the generation has it.
func (l *GenerationLayer) NodeByID(id string) *graph.Node {
	node, _ := l.nodeByIDRead(context.Background(), id, false)
	return node
}

// NodeByIDContext uses the same generation, cache, and visibility mask with
// a request-aware SQLite read. Failed reads never become cached misses.
func (l *GenerationLayer) NodeByIDContext(ctx context.Context, id string) (*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return l.nodeByIDRead(ctx, id, true)
}

func (l *GenerationLayer) nodeByIDRead(ctx context.Context, id string, contextual bool) (*graph.Node, error) {
	if id == "" {
		return nil, nil
	}
	if rows := l.preloadedRows(); rows != nil {
		return l.rowsNode(rows, id), nil
	}
	l.mu.Lock()
	cached, ok := l.nodeByID[id]
	l.mu.Unlock()
	if ok {
		return cached, nil
	}
	var node *graph.Node
	if !l.noNodeRows() {
		if !contextual {
			node = l.handle.GetNode(id)
		} else {
			var err error
			node, err = l.handle.GetNodeContext(ctx, id)
			if err != nil {
				if graph.IsSymbolSearchRead(ctx) {
					err = l.handle.ClassifySymbolSearchReadError(ctx, err)
				}
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
	}
	if !l.servesNode(node) {
		node = nil
	}
	l.mu.Lock()
	l.nodeByID[id] = node
	l.mu.Unlock()
	return node, nil
}

// NodeByQualName returns the generation's node for a qualified name.
func (l *GenerationLayer) NodeByQualName(qualName string) *graph.Node {
	if qualName == "" {
		return nil
	}
	node := l.handle.GetNodeByQualName(qualName)
	if !l.servesNode(node) {
		return nil
	}
	return node
}

// GetNodesByQualNames reads only candidates for the requested qualified names.
// The handle binds the generation; context-only payload stays invisible just
// as it does in the point and whole-layer reads. This deliberately leaves the
// whole-generation node cache untouched.
func (l *GenerationLayer) GetNodesByQualNames(qualNames []string) map[string][]*graph.Node {
	hits := l.handle.GetNodesByQualNames(qualNames)
	for name, nodes := range hits {
		visible := l.serveNodes(nodes)
		if len(visible) == 0 {
			delete(hits, name)
		} else {
			hits[name] = visible
		}
	}
	return hits
}

// NodesByName returns the generation's nodes carrying one short name.
func (l *GenerationLayer) NodesByName(name string) []*graph.Node {
	if name == "" {
		return nil
	}
	return l.serveNodes(l.handle.FindNodesByName(name))
}

// NamedNodes iterates the generation's short names with the nodes
// carrying each, grouped from the one whole-generation scan Nodes uses.
func (l *GenerationLayer) NamedNodes() iter.Seq2[string, []*graph.Node] {
	return func(yield func(string, []*graph.Node) bool) {
		l.loadNodes()
		for name, bucket := range l.named {
			if !yield(name, bucket) {
				return
			}
		}
	}
}

// VisitNodesByNameContainingFolded streams matching payload rows through the
// generation's context mask. The Store applies the exact Unicode-folded name
// predicate; filtering context rows here lets the caller count only rows this
// layer is allowed to serve.
func (l *GenerationLayer) VisitNodesByNameContainingFolded(substr string, yield func(*graph.Node) bool) {
	l.handle.VisitNodesByNameContainingFolded(substr, func(node *graph.Node) bool {
		if !l.servesNode(node) {
			return true
		}
		return yield(node)
	})
}

// GetOutEdgesByNodeIDs is the batched sibling of OutEdges. It preserves an
// entry for every distinct non-empty requested ID and filters each adjacency
// through the same context-path predicate as the point read.
func (l *GenerationLayer) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	if len(ids) == 0 {
		return nil
	}
	var batch map[string][]*graph.Edge
	rows := l.preloadedRows()
	switch {
	case rows != nil:
		batch = rows.outBatch
	case !l.noEdgeRows():
		batch = l.handle.GetOutEdgesByNodeIDs(ids)
	}
	out := make(map[string][]*graph.Edge, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		if rows != nil {
			out[id] = l.copyServedEdges(batch[id])
			continue
		}
		out[id] = l.serveEdges(batch[id])
	}
	return out
}

// GetReceiverMutationOutEdgesByNodeIDs forwards un-preloaded layer reads to
// handle's compact ReceiverMutationReader while preserving serveEdges masking.
func (l *GenerationLayer) GetReceiverMutationOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	if len(ids) == 0 {
		return nil
	}
	var batch map[string][]*graph.Edge
	rows := l.preloadedRows()
	switch {
	case rows != nil:
		batch = rows.outBatch
	case !l.noEdgeRows():
		if fast, ok := any(l.handle).(graph.ReceiverMutationReader); ok {
			batch = fast.GetReceiverMutationOutEdgesByNodeIDs(ids)
		} else {
			batch = l.handle.GetOutEdgesByNodeIDs(ids)
		}
	}
	out := make(map[string][]*graph.Edge, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		if rows != nil {
			out[id] = l.copyServedEdges(batch[id])
			continue
		}
		out[id] = l.serveEdges(batch[id])
	}
	return out
}

// Nodes iterates every node the generation carries.
func (l *GenerationLayer) Nodes() iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		l.loadNodes()
		for _, n := range l.nodes {
			if !yield(n) {
				return
			}
		}
	}
}

// NodesByKind iterates only payload rows of kind. Unlike Nodes, it does not
// populate the whole-generation node/name cache: composed kind readers need
// neither the other kinds nor the bulk-name index. The Store may materialize
// this bounded kind result before yielding it.
func (l *GenerationLayer) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		for n := range l.handle.NodesByKind(kind) {
			if n == nil || !l.servesNode(n) {
				continue
			}
			if !yield(n) {
				return
			}
		}
	}
}

// loadNodes materializes the generation's node set and its short-name
// index in one scan. Both are whole-layer reads, so paying for the scan
// twice would only add a second round trip for the same rows.
func (l *GenerationLayer) loadNodes() {
	l.nodesOnce.Do(func() {
		l.nodes = l.serveNodes(l.handle.AllNodes())
		l.named = make(map[string][]*graph.Node, len(l.nodes))
		for _, n := range l.nodes {
			if n == nil || n.Name == "" {
				continue
			}
			l.named[n.Name] = append(l.named[n.Name], n)
		}
	})
}

// FileNodes returns the generation's nodes for a claimed path — nil for
// a tombstone and for a path the generation does not claim, because
// neither is a file this layer answers from its own payload.
func (l *GenerationLayer) FileNodes(graphPath string) []*graph.Node {
	mode, claimed := l.covered[graphPath]
	if !claimed || mode == store_sqlite.OwnershipDelete {
		return nil
	}
	l.mu.Lock()
	cached, ok := l.fileNodes[graphPath]
	l.mu.Unlock()
	if ok {
		return cached
	}
	var nodes []*graph.Node
	if !l.noNodeRows() {
		nodes = l.serveNodes(l.handle.GetFileNodes(graphPath))
	}
	l.mu.Lock()
	l.fileNodes[graphPath] = nodes
	l.mu.Unlock()
	return nodes
}

// OutEdges returns the generation's edges leaving one node.
func (l *GenerationLayer) OutEdges(nodeID string) []*graph.Edge {
	if rows := l.preloadedRows(); rows != nil && nodeID != "" {
		return l.copyServedEdges(rows.outLine[nodeID])
	}
	if nodeID == "" || l.noEdgeRows() {
		return nil
	}
	return l.serveEdges(l.handle.GetOutEdges(nodeID))
}

// InEdges returns the generation's edges entering one node.
func (l *GenerationLayer) InEdges(nodeID string) []*graph.Edge {
	if rows := l.preloadedRows(); rows != nil && nodeID != "" {
		return l.copyServedEdges(rows.inKind[nodeID])
	}
	if nodeID == "" || l.noEdgeRows() {
		return nil
	}
	return l.serveEdges(l.handle.GetInEdges(nodeID))
}

// Edges iterates every edge the generation carries.
func (l *GenerationLayer) Edges() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		l.edgesOnce.Do(func() { l.edges = l.serveEdges(l.handle.AllEdges()) })
		for _, e := range l.edges {
			if !yield(e) {
				return
			}
		}
	}
}
