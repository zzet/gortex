package graph

import "sync/atomic"

// ProjectionCacheBudget tracks a shared process-wide byte ceiling across
// BaseProjectionCache instances and sibling edit-delta stack caches. All
// operations are lock-free so no cache mutex ever nests over the budget.
type ProjectionCacheBudget struct {
	limit          atomic.Int64
	used           atomic.Int64
	intraEvictions atomic.Int64
}

// NewProjectionCacheBudget creates a byte budget with limitBytes ceiling.
// Negative values are normalized to 0 (caching disabled).
func NewProjectionCacheBudget(limitBytes int64) *ProjectionCacheBudget {
	b := &ProjectionCacheBudget{}
	b.SetLimit(limitBytes)
	return b
}

// Limit returns the current budget ceiling in bytes (0 means disabled).
func (b *ProjectionCacheBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit.Load()
}

// Used returns the currently reserved bytes.
func (b *ProjectionCacheBudget) Used() int64 {
	if b == nil {
		return 0
	}
	return b.used.Load()
}

// Remaining returns the remaining headroom in bytes, clamped at >= 0.
func (b *ProjectionCacheBudget) Remaining() int64 {
	if b == nil {
		return 0
	}
	rem := b.limit.Load() - b.used.Load()
	if rem < 0 {
		return 0
	}
	return rem
}

// SetLimit updates the budget ceiling in bytes. Negative values normalize to 0.
func (b *ProjectionCacheBudget) SetLimit(limitBytes int64) {
	if b == nil {
		return
	}
	if limitBytes < 0 {
		limitBytes = 0
	}
	b.limit.Store(limitBytes)
}

// HasHeadroom reports whether n bytes currently fit within the budget without
// overflowing int64.
func (b *ProjectionCacheBudget) HasHeadroom(n int64) bool {
	if b == nil {
		return false
	}
	limit := b.limit.Load()
	if limit <= 0 {
		return false
	}
	if n <= 0 {
		return true
	}
	cur := b.used.Load()
	return cur < limit && n <= limit-cur
}

// TryReserve atomically reserves n bytes if the budget is enabled and has
// sufficient headroom. Reloads limit on every CAS retry so concurrent
// SetLimit(0) is observed immediately.
func (b *ProjectionCacheBudget) TryReserve(n int64) bool {
	if b == nil {
		return false
	}
	for {
		limit := b.limit.Load()
		if limit <= 0 {
			return false
		}
		if n <= 0 {
			return true
		}
		cur := b.used.Load()
		if cur >= limit || n > limit-cur {
			return false
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

// Release returns n previously reserved bytes back to the budget, clamping at 0.
func (b *ProjectionCacheBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	for {
		cur := b.used.Load()
		if cur <= 0 {
			return
		}
		next := cur - n
		if next < 0 {
			next = 0
		}
		if b.used.CompareAndSwap(cur, next) {
			return
		}
	}
}

// RecordIntraEviction increments the monotonic count of intra-stack cache
// entry evictions performed under this budget.
func (b *ProjectionCacheBudget) RecordIntraEviction() {
	if b != nil {
		b.intraEvictions.Add(1)
	}
}

// IntraEvictions returns the total number of intra-stack entry evictions
// recorded against this budget.
func (b *ProjectionCacheBudget) IntraEvictions() int64 {
	if b == nil {
		return 0
	}
	return b.intraEvictions.Load()
}

const (
	// CacheMapEntryOverhead is the minimum fixed byte charge per map entry
	// across BaseProjectionCache and sibling edit-delta caches so empty or
	// negative entries cannot compute zero cost or bypass a full budget.
	CacheMapEntryOverhead int64 = 64

	cacheNodeOverhead             int64 = 320
	cacheEdgeOverhead             int64 = 256
	cacheMetaEntryOverhead        int64 = 48
	cacheRefFactOverhead          int64 = 192
	cacheNodePlacementOverhead    int64 = 80
	cacheEdgeIdentityOverhead     int64 = 96
	cacheFileNodeIdentityOverhead int64 = 112
	cacheRepoNodeIdentityOverhead int64 = 48
	cacheScopedEdgeRowOverhead    int64 = 24
	cacheMetaMaxDepth                   = 2
)

// EstimateMapEntryBytes estimates the map bucket overhead plus key bytes for a
// single string-keyed map entry. Always >= CacheMapEntryOverhead.
func EstimateMapEntryBytes(keyLen int) int64 {
	if keyLen < 0 {
		keyLen = 0
	}
	return CacheMapEntryOverhead + int64(keyLen)
}

// EstimateMetaBytes conservatively estimates retained heap bytes for a
// metadata map, walking nested maps and slices up to depth 2.
func EstimateMetaBytes(m map[string]any) int64 {
	return estimateMetaMapBytes(m, 0)
}

func estimateMetaMapBytes(m map[string]any, depth int) int64 {
	if len(m) == 0 {
		return 0
	}
	var n int64
	for k, v := range m {
		n += cacheMetaEntryOverhead + int64(len(k))
		n += estimateMetaValueBytes(v, depth)
	}
	return n
}

func estimateMetaValueBytes(v any, depth int) int64 {
	switch x := v.(type) {
	case string:
		return int64(len(x))
	case []string:
		return EstimateStringSliceBytes(x)
	case []any:
		n := int64(len(x)) * 16
		if depth < cacheMetaMaxDepth {
			for _, elem := range x {
				n += estimateMetaValueBytes(elem, depth+1)
			}
		}
		return n
	case map[string]any:
		if depth >= cacheMetaMaxDepth {
			return int64(len(x)) * cacheMetaEntryOverhead
		}
		return estimateMetaMapBytes(x, depth+1)
	case []map[string]any:
		n := int64(len(x)) * 8
		for _, elem := range x {
			if depth >= cacheMetaMaxDepth {
				n += int64(len(elem)) * cacheMetaEntryOverhead
			} else {
				n += estimateMetaMapBytes(elem, depth+1)
			}
		}
		return n
	default:
		return 0
	}
}

// EstimateNodeBytes conservatively estimates retained heap bytes for one Node.
func EstimateNodeBytes(nd *Node) int64 {
	if nd == nil {
		return 0
	}
	return cacheNodeOverhead +
		int64(len(nd.ID)+len(nd.Name)+len(nd.QualName)+len(nd.FilePath)+
			len(string(nd.Kind))+len(nd.Language)+len(nd.RepoPrefix)+
			len(nd.WorkspaceID)+len(nd.ProjectID)+len(nd.AbsoluteFilePath)+
			len(nd.Origin)) +
		EstimateMetaBytes(nd.Meta)
}

// EstimateNodesBytes conservatively estimates retained heap bytes for a slice of Nodes.
func EstimateNodesBytes(nodes []*Node) int64 {
	var n int64
	for _, nd := range nodes {
		if nd == nil {
			n += 8
			continue
		}
		n += EstimateNodeBytes(nd)
	}
	return n
}

// EstimateEdgeBytes conservatively estimates retained heap bytes for one Edge.
func EstimateEdgeBytes(e *Edge) int64 {
	if e == nil {
		return 0
	}
	return cacheEdgeOverhead +
		int64(len(e.From)+len(e.To)+len(string(e.Kind))+len(e.FilePath)+
			len(e.ConfidenceLabel)+len(e.Origin)+len(e.Tier)+len(e.Context)+
			len(e.ReturnUsage)+len(e.Via)+len(e.Alias)) +
		EstimateMetaBytes(e.Meta)
}

// EstimateEdgesBytes conservatively estimates retained heap bytes for a slice of Edges.
func EstimateEdgesBytes(edges []*Edge) int64 {
	var n int64
	for _, e := range edges {
		if e == nil {
			n += 8
			continue
		}
		n += EstimateEdgeBytes(e)
	}
	return n
}

// EstimateScopedEdgeRowBytes conservatively estimates retained heap bytes for a ScopedEdgeRow.
func EstimateScopedEdgeRowBytes(r ScopedEdgeRow) int64 {
	return cacheScopedEdgeRowOverhead +
		EstimateEdgeBytes(r.Edge) +
		EstimateNodeBytes(r.Source) +
		EstimateNodeBytes(r.Target)
}

// EstimateScopedEdgeRowsBytes conservatively estimates retained heap bytes for a slice of ScopedEdgeRows.
func EstimateScopedEdgeRowsBytes(rows []ScopedEdgeRow) int64 {
	var n int64
	for _, r := range rows {
		n += EstimateScopedEdgeRowBytes(r)
	}
	return n
}

// EstimateRefFactBytes conservatively estimates retained heap bytes for a RefFact.
func EstimateRefFactBytes(f RefFact) int64 {
	return cacheRefFactOverhead +
		int64(len(f.RepoPrefix)+len(f.FromID)+len(f.ToID)+len(f.Kind)+
			len(f.RefName)+len(f.Origin)+len(f.Tier)+len(f.FilePath)+len(f.Lang)) +
		EstimateStringSliceBytes(f.Candidates)
}

// EstimateRefFactsBytes conservatively estimates retained heap bytes for a slice of RefFacts.
func EstimateRefFactsBytes(facts []RefFact) int64 {
	var n int64
	for _, f := range facts {
		n += EstimateRefFactBytes(f)
	}
	return n
}

// EstimateNodePlacementBytes conservatively estimates retained heap bytes for a NodePlacement.
func EstimateNodePlacementBytes(p *NodePlacement) int64 {
	if p == nil {
		return 0
	}
	return cacheNodePlacementOverhead + int64(len(string(p.Kind))+len(p.FilePath)+len(p.RepoPrefix))
}

// EstimateEdgeIdentitiesBytes conservatively estimates retained heap bytes for a slice of EdgeIdentities.
func EstimateEdgeIdentitiesBytes(rows []EdgeIdentity) int64 {
	var n int64
	for _, r := range rows {
		n += cacheEdgeIdentityOverhead + int64(len(r.From)+len(r.To)+len(string(r.Kind))+len(r.FilePath))
	}
	return n
}

// EstimateFileNodeIdentitiesBytes conservatively estimates retained heap bytes for a slice of FileNodeIdentities.
func EstimateFileNodeIdentitiesBytes(rows []FileNodeIdentity) int64 {
	var n int64
	for _, r := range rows {
		n += cacheFileNodeIdentityOverhead + int64(len(r.ID)+len(r.FilePath)+len(r.RepoPrefix)+len(r.WorkspaceID)+len(r.Language))
	}
	return n
}

// EstimateStringSliceBytes conservatively estimates retained heap bytes for a slice of strings.
func EstimateStringSliceBytes(ss []string) int64 {
	var n int64
	for _, s := range ss {
		n += 16 + int64(len(s))
	}
	return n
}

// EstimateRepoNodeIdentitiesBytes conservatively estimates retained heap bytes for a slice of RepoNodeIdentities.
func EstimateRepoNodeIdentitiesBytes(rows []RepoNodeIdentity) int64 {
	var n int64
	for _, r := range rows {
		n += cacheRepoNodeIdentityOverhead + int64(len(r.ID)+len(r.RepoPrefix))
	}
	return n
}
