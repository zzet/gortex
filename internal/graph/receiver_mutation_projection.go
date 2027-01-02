package graph

// ReceiverMutationMethod is the compact method declaration needed by the
// whole-graph receiver-mutation fixpoint.
type ReceiverMutationMethod struct {
	ID       string
	Receiver string
}

// ReceiverMutationField is the compact field declaration needed by the
// whole-graph receiver-mutation fixpoint.
type ReceiverMutationField struct {
	ID       string
	Name     string
	Receiver string
}

// ReceiverMutationWrite is the compact direct-write seed for the
// receiver-mutation fixpoint.
type ReceiverMutationWrite struct {
	From string
	To   string
}

// ReceiverMutationCall is an own-receiver call candidate. TargetMethodName is
// populated only when To currently resolves to a valid method node; callers
// otherwise derive the legacy bare target name from To.
type ReceiverMutationCall struct {
	From             string
	To               string
	TargetMethodName string
	RecvField        string
	RecvSelf         bool
	FilePath         string
	Line             int
}

// ReceiverMutationScanner streams the four compact input relations used by
// the whole-graph receiver-mutation fixpoint. Implementations must freeze a
// high-water mark for each scan, return bounded pages, and close a backend
// cursor before invoking yield so callbacks may safely re-enter the Store.
// Rows whose persisted metadata cannot be decoded must be omitted, matching
// the full-node/full-edge Store iterators.
type ReceiverMutationScanner interface {
	ScanReceiverMutationMethods(pageSize int, yield func([]ReceiverMutationMethod) bool)
	ScanReceiverMutationFields(pageSize int, yield func([]ReceiverMutationField) bool)
	ScanReceiverMutationWrites(pageSize int, yield func([]ReceiverMutationWrite) bool)
	ScanReceiverMutationCalls(pageSize int, yield func([]ReceiverMutationCall) bool)
}

// ReceiverMutationReader is an optional batched lookup projection for
// receiver-mutation walks over a lower layer. Returned nodes carry only ID,
// Name, Kind, FilePath and Meta["receiver"] (when non-empty). Outgoing edges
// retain only EdgeWrites (without Meta) and receiver EdgeCalls (recv_field or
// recv_self), skipping unrelated edges before allocation. Rows whose persisted
// metadata cannot be decoded are omitted.
type ReceiverMutationReader interface {
	GetReceiverMutationNodesByIDs(ids []string) map[string]*Node
	GetReceiverMutationOutEdgesByNodeIDs(ids []string) map[string][]*Edge
}

func keepReceiverMutationEdge(e *Edge) bool {
	if e == nil {
		return false
	}
	if e.Kind == EdgeWrites {
		return true
	}
	if e.Kind != EdgeCalls || e.Meta == nil {
		return false
	}
	rf, _ := e.Meta["recv_field"].(string)
	rs, _ := e.Meta["recv_self"].(bool)
	return rf != "" || rs
}

func filterReceiverMutationEdgesMap(in map[string][]*Edge) map[string][]*Edge {
	if in == nil {
		return nil
	}
	out := make(map[string][]*Edge, len(in))
	for id, edges := range in {
		var kept []*Edge
		for _, e := range edges {
			if keepReceiverMutationEdge(e) {
				kept = append(kept, e)
			}
		}
		out[id] = kept
	}
	return out
}

// GetReceiverMutationNodesByIDs preserves OverlaidView's masking while
// forwarding unmasked base IDs to ReceiverMutationReader when available.
func (v *OverlaidView) GetReceiverMutationNodesByIDs(ids []string) map[string]*Node {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]*Node, len(ids))
	baseIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if v.layer != nil && (v.nodeBelongsToOverlay(id) || v.layer.OwnsNodeIdentity(id)) {
			if node := v.layer.NodeByID(id); node != nil {
				out[id] = node
			}
			continue
		}
		baseIDs = append(baseIDs, id)
	}
	if len(baseIDs) == 0 || v.base == nil {
		return out
	}
	var base map[string]*Node
	if fast, ok := v.base.(ReceiverMutationReader); ok {
		base = fast.GetReceiverMutationNodesByIDs(baseIDs)
	} else {
		base = v.base.GetNodesByIDs(baseIDs)
	}
	for id, node := range base {
		if node != nil {
			out[id] = node
		}
	}
	return out
}

// GetReceiverMutationOutEdgesByNodeIDs preserves OverlaidView's edge visibility
// while forwarding base and layer reads through ReceiverMutationReader when
// supported, keeping stacked commit and dirty layers off full edge decoding.
func (v *OverlaidView) GetReceiverMutationOutEdgesByNodeIDs(ids []string) map[string][]*Edge {
	if v.adjacencyBatch != nil {
		return filterReceiverMutationEdgesMap(v.adjacencyBatch.edges(ids, false))
	}
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string][]*Edge, len(ids))
	seen := make(map[string]struct{}, len(ids))
	uniq := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
		out[id] = nil
	}
	if len(uniq) == 0 {
		return out
	}
	if v.base != nil {
		var base map[string][]*Edge
		if fast, ok := v.base.(ReceiverMutationReader); ok {
			base = fast.GetReceiverMutationOutEdgesByNodeIDs(uniq)
		} else {
			base = filterReceiverMutationEdgesMap(OutEdgesByNodeIDsOfKinds(v.base, uniq, []EdgeKind{EdgeCalls, EdgeWrites}))
		}
		for _, id := range uniq {
			for _, e := range base[id] {
				if (v.layer == nil || v.baseEdgeVisible(e)) && keepReceiverMutationEdge(e) {
					out[id] = append(out[id], e)
				}
			}
		}
	}
	if v.layer != nil {
		switch l := v.layer.(type) {
		case ReceiverMutationReader:
			extras := l.GetReceiverMutationOutEdgesByNodeIDs(uniq)
			for _, id := range uniq {
				for _, e := range extras[id] {
					if keepReceiverMutationEdge(e) {
						out[id] = append(out[id], e)
					}
				}
			}
		case interface {
			GetOutEdgesByNodeIDs([]string) map[string][]*Edge
		}:
			extras := l.GetOutEdgesByNodeIDs(uniq)
			for _, id := range uniq {
				for _, e := range extras[id] {
					if keepReceiverMutationEdge(e) {
						out[id] = append(out[id], e)
					}
				}
			}
		default:
			for _, id := range uniq {
				for _, e := range v.layer.OutEdges(id) {
					if keepReceiverMutationEdge(e) {
						out[id] = append(out[id], e)
					}
				}
			}
		}
	}
	return out
}
