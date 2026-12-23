package mcp

import (
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// recordingBackend is a search.Backend that counts how many times the
// engine called into Search, VectorChannelOnly, and
// SearchSymbolBundles. The identifier-shape fast path test reads these
// counters to assert the handler skipped the vector channel and skipped
// the combined-OR fan-out.
//
// Implements search.Backend, search.ChannelSearcher,
// search.SymbolBundleSearcherBackend, and the VectorChannelOnly
// duck-typed interface the engine queries on the bundle-bypass path.
type recordingBackend struct {
	hits            []search.SearchResult
	nodes           map[string]*graph.Node
	searchCalls     atomic.Int32
	bundleCalls     atomic.Int32
	vectorOnlyCalls atomic.Int32
	channelCalls    atomic.Int32
	queriesMu       atomic.Pointer[[]string]
}

func newRecordingBackend(nodes map[string]*graph.Node, hits []search.SearchResult) *recordingBackend {
	rb := &recordingBackend{hits: hits, nodes: nodes}
	empty := []string{}
	rb.queriesMu.Store(&empty)
	return rb
}

func (rb *recordingBackend) recordQuery(q string) {
	for {
		oldPtr := rb.queriesMu.Load()
		newList := append([]string(nil), *oldPtr...)
		newList = append(newList, q)
		if rb.queriesMu.CompareAndSwap(oldPtr, &newList) {
			return
		}
	}
}

func (rb *recordingBackend) queries() []string {
	return *rb.queriesMu.Load()
}

func (rb *recordingBackend) Add(id string, fields ...string) {}
func (rb *recordingBackend) Remove(id string)                {}
func (rb *recordingBackend) Count() int                      { return len(rb.hits) }
func (rb *recordingBackend) Close()                          {}

func (rb *recordingBackend) Search(query string, limit int) []search.SearchResult {
	rb.searchCalls.Add(1)
	rb.recordQuery(query)
	return rb.hits
}

func (rb *recordingBackend) SearchChannels(query string, limit int) ([]search.SearchResult, []string) {
	rb.channelCalls.Add(1)
	rb.recordQuery(query)
	return rb.hits, nil
}

func (rb *recordingBackend) VectorChannelOnly(query string, limit int) ([]string, search.ChannelTimings) {
	rb.vectorOnlyCalls.Add(1)
	return nil, search.ChannelTimings{}
}

// SearchSymbolBundles satisfies the bundle interface so the engine
// takes the bundle fast path on this backend. Edges are nil — the
// rerank tolerates an empty edge cache (it'll fall back to per-node
// fetches via Graph, but for the test we just care that the call
// signature flows through).
func (rb *recordingBackend) SearchSymbolBundles(query string, limit int) []search.SymbolBundle {
	rb.bundleCalls.Add(1)
	rb.recordQuery(query)
	if len(rb.hits) == 0 {
		return nil
	}
	out := make([]search.SymbolBundle, 0, len(rb.hits))
	for _, h := range rb.hits {
		n := rb.nodes[h.ID]
		if n == nil {
			continue
		}
		out = append(out, search.SymbolBundle{Node: n, Score: h.Score})
	}
	return out
}
