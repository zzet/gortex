package search

import (
	"cmp"
	"container/heap"
	"math"
	"reflect"
	"slices"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// VectorDelegate is the subset of graph.VectorSearcher the
// VectorBackend shim consults when it's been told to delegate
// instead of keeping the vectors in process. Exported (with a
// graph.VectorHit return) so the indexer can install a delegate
// without writing a translation layer — search already depends on
// graph for SymbolHit, so the type sharing is free.
type VectorDelegate interface {
	SimilarTo(vec []float32, limit int) ([]graph.VectorHit, error)
}

// VectorBackend stores embedding vectors and finds the ones nearest to a query
// by cosine distance.
//
// Without a delegate it keeps the vectors in process, and Search compares the
// query with every one of them, so the answer is exact.
//
// With a delegate installed it keeps no vectors: Add ignores process-local
// writes, while Search forwards to the delegate's SimilarTo. Durable hits carry
// their parent IDs, so chunk results can be collapsed without retaining a
// process-local chunk map.
type VectorBackend struct {
	// The process-local vectors. ids[i] has norm norms[i] and the values
	// vecs[i*dims:(i+1)*dims]; pos maps an id back to i.
	ids     []string
	pos     map[string]int
	vecs    []float32
	norms   []float64
	idBytes int // length of all ids together, for SizeBytes
	dims    int
	// chunkMap maps a synthetic chunk vector ID ("<symbolID>#chunkK")
	// to its parent symbol ID. It is non-empty only for the legacy
	// in-process build path; durable delegates return ParentID with each hit.
	chunkMap map[string]string
	mu       sync.RWMutex

	// delegate is the optional durable vector searcher. Delegated backends
	// keep no vectors in process. delegateCount is the complete
	// durable corpus size; delegateChunkCount is the number of vectors that
	// represent chunks rather than whole symbols.
	delegate           VectorDelegate
	delegateCount      int
	delegateChunkCount int
}

// NewVector creates a vector search backend for the given embedding dimensions.
func NewVector(dims int) *VectorBackend {
	return &VectorBackend{dims: dims}
}

// NewDelegatedVector creates a vector backend that routes searches to a
// durable store and keeps no vectors in process. vectorCount and
// chunkCount describe the complete durable corpus, not just this process's
// writes, so warm-started hybrid search is enabled immediately.
func NewDelegatedVector(dims int, delegate VectorDelegate, vectorCount, chunkCount int) *VectorBackend {
	if delegate == nil {
		panic("search.NewDelegatedVector: nil delegate")
	}
	if dims <= 0 {
		panic("search.NewDelegatedVector: non-positive dimensions")
	}
	if vectorCount < 0 {
		panic("search.NewDelegatedVector: negative vector count")
	}
	if chunkCount < 0 || chunkCount > vectorCount {
		panic("search.NewDelegatedVector: invalid chunk count")
	}
	return &VectorBackend{
		dims:               dims,
		delegate:           delegate,
		delegateCount:      vectorCount,
		delegateChunkCount: chunkCount,
	}
}

// AllowingWithdrawnRepos derives a delegated VectorBackend whose durable
// delegate allows the named withdrawn repository prefixes. In-process HNSW
// backends do not apply withdrawal filtering and are returned unchanged.
func (v *VectorBackend) AllowingWithdrawnRepos(prefixes ...string) *VectorBackend {
	if v == nil || len(prefixes) == 0 {
		return v
	}
	v.mu.RLock()
	d := v.delegate
	count := v.delegateCount
	chunks := v.delegateChunkCount
	dims := v.dims
	v.mu.RUnlock()
	if d == nil {
		return v
	}
	nextDelegate := d
	switch typed := d.(type) {
	case graph.VectorSearcher:
		if allowed := graph.AllowingWithdrawnVectorSearcher(typed, prefixes...); allowed != nil {
			nextDelegate = allowed
		}
	case interface {
		AllowingWithdrawnRepos(...string) VectorDelegate
	}:
		if allowed := typed.AllowingWithdrawnRepos(prefixes...); allowed != nil && reflect.TypeOf(d) == reflect.TypeOf(allowed) {
			nextDelegate = allowed
		}
	case graph.WithdrawnReposAllowingReader:
		if allowed, ok := typed.AllowingWithdrawnRepos(prefixes...).(VectorDelegate); ok && allowed != nil && reflect.TypeOf(d) == reflect.TypeOf(allowed) {
			nextDelegate = allowed
		}
	}
	if nextDelegate == d {
		return v
	}
	return &VectorBackend{
		dims:               dims,
		delegate:           nextDelegate,
		delegateCount:      count,
		delegateChunkCount: chunks,
	}
}

// SetChunkMap installs the chunk-vector → parent-symbol mapping. Called
// by the indexer after a chunked vector build. A nil or empty map
// means no symbol was sub-chunked.
func (v *VectorBackend) SetChunkMap(m map[string]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.chunkMap = m
}

// ResolveChunk maps a vector ID to the symbol ID a caller should see.
// For a chunk vector it returns the parent symbol ID; for a plain
// symbol vector it returns the ID unchanged. The bool reports whether
// the ID was a chunk.
func (v *VectorBackend) ResolveChunk(id string) (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if parent, ok := v.chunkMap[id]; ok {
		return parent, true
	}
	return id, false
}

// HasChunks reports whether any vector in the index is a chunk.
func (v *VectorBackend) HasChunks() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.delegateChunkCount > 0 || len(v.chunkMap) > 0
}

// Add indexes a symbol with its embedding vector, replacing the vector of an id
// that is already there. A vector whose width is not the backend's is ignored.
func (v *VectorBackend) Add(id string, vector []float32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.delegate != nil {
		// The durable corpus is authoritative. Publication replaces it through
		// the store and constructs a fresh backend with NewDelegatedVector;
		// accepting a process-local Add here would fabricate Count without
		// persisting searchable data.
		return
	}
	if len(vector) != v.dims || v.dims <= 0 {
		return
	}
	if i, ok := v.pos[id]; ok {
		copy(v.vecs[i*v.dims:], vector)
		v.norms[i] = vectorNorm(vector)
		return
	}
	if v.pos == nil {
		v.pos = make(map[string]int)
	}
	v.pos[id] = len(v.ids)
	v.ids = append(v.ids, id)
	v.vecs = append(v.vecs, vector...)
	v.norms = append(v.norms, vectorNorm(vector))
	v.idBytes += len(id)
}

// Search returns the k nearest neighbors to the query vector, the nearest
// first. In process, equal distances are ordered by id, and neither a query of
// another width nor a zero vector, stored or asked for, matches anything.
func (v *VectorBackend) Search(query []float32, k int) []string {
	if k <= 0 {
		return nil
	}
	v.mu.RLock()
	d := v.delegate
	delegateCount := v.delegateCount
	delegateChunks := v.delegateChunkCount
	v.mu.RUnlock()
	if d != nil {
		// Similarity rows are vector-ranked, but several top rows may be sibling
		// chunks of one parent. Overfetch by the complete chunk population (capped
		// by the corpus size), then stop after k unique symbols so de-duplication
		// cannot silently under-fill an otherwise sufficient result set.
		fetch := k
		if delegateChunks > 0 {
			if delegateCount-k <= delegateChunks {
				fetch = delegateCount
			} else {
				fetch = k + delegateChunks
			}
			if fetch < k {
				fetch = k
			}
		}
		hits, err := d.SimilarTo(query, fetch)
		if err != nil || len(hits) == 0 {
			return nil
		}
		ids := make([]string, 0, min(k, len(hits)))
		seen := make(map[string]struct{}, len(hits))
		for _, h := range hits {
			id := h.NodeID
			if h.ParentID != "" {
				id = h.ParentID
			}
			if id == "" {
				continue
			}
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
			if len(ids) == k {
				break
			}
		}
		return ids
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if len(v.ids) == 0 || len(query) != v.dims {
		return nil
	}
	queryNorm := vectorNorm(query)
	if queryNorm == 0 {
		return nil
	}
	// best holds at most k hits. Once it is full it is a heap with the farthest
	// hit at the root, which a nearer one replaces.
	best := make(farthestFirst, 0, min(k, len(v.ids)))
	for i, id := range v.ids {
		if v.norms[i] == 0 {
			continue
		}
		similarity := dot(query, v.vecs[i*v.dims:(i+1)*v.dims]) / (queryNorm * v.norms[i])
		hit := vectorMatch{id: id, distance: 1 - similarity}
		switch {
		case len(best) < k:
			best = append(best, hit)
			if len(best) == k {
				heap.Init(&best)
			}
		case hit.compare(best[0]) < 0:
			best[0] = hit
			heap.Fix(&best, 0)
		}
	}
	slices.SortFunc(best, vectorMatch.compare)
	ids := make([]string, len(best))
	for i, hit := range best {
		ids[i] = hit.id
	}
	return ids
}

// vectorMatch is one candidate of an in-process search.
type vectorMatch struct {
	id       string
	distance float64
}

// compare orders matches from the nearest to the farthest, then by id.
func (m vectorMatch) compare(other vectorMatch) int {
	return cmp.Or(cmp.Compare(m.distance, other.distance), cmp.Compare(m.id, other.id))
}

// farthestFirst is a heap.Interface with the farthest match at the root.
type farthestFirst []vectorMatch

func (h farthestFirst) Len() int           { return len(h) }
func (h farthestFirst) Less(i, j int) bool { return h[i].compare(h[j]) > 0 }
func (h farthestFirst) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *farthestFirst) Push(x any)        { *h = append(*h, x.(vectorMatch)) }
func (h *farthestFirst) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

// vectorNorm returns the Euclidean length of vector, or 0 if it cannot be
// compared with others: all zeros, or holding a NaN or an infinite value.
func vectorNorm(vector []float32) float64 {
	n := math.Sqrt(dot(vector, vector))
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	return n
}

// dot returns the dot product of two vectors of the same length. Four separate
// sums let the processor work on four values at once.
func dot(a, b []float32) float64 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += float64(a[i]) * float64(b[i])
		s1 += float64(a[i+1]) * float64(b[i+1])
		s2 += float64(a[i+2]) * float64(b[i+2])
		s3 += float64(a[i+3]) * float64(b[i+3])
	}
	for ; i < len(a); i++ {
		s0 += float64(a[i]) * float64(b[i])
	}
	return s0 + s1 + s2 + s3
}

// Count returns the number of indexed vectors.
func (v *VectorBackend) Count() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.delegate != nil {
		return v.delegateCount
	}
	return len(v.ids)
}

// Dims returns the embedding dimensionality.
func (v *VectorBackend) Dims() int { return v.dims }

// SizeBytes returns the heap held by the process-local vectors: the arrays by
// their capacity, the text of the ids, and an estimate for the position map.
func (v *VectorBackend) SizeBytes() uint64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.delegate != nil || len(v.ids) == 0 {
		return 0
	}
	const (
		stringHeader = 16
		mapEntry     = 48 // string header, position and the map's spare room
	)
	return uint64(cap(v.vecs))*4 +
		uint64(cap(v.norms))*8 +
		uint64(cap(v.ids))*stringHeader +
		uint64(v.idBytes) +
		uint64(len(v.pos))*mapEntry
}

// Close releases all process-local vector state. A delegate is externally
// owned (normally by the durable graph store), so it is detached but never
// closed here.
func (v *VectorBackend) Close() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.ids, v.pos, v.vecs, v.norms, v.idBytes = nil, nil, nil, nil, 0
	v.chunkMap = nil
	v.delegate = nil
	v.delegateCount = 0
	v.delegateChunkCount = 0
}
