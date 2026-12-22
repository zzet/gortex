package indexer

import (
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// restubReindexRecord snapshots one EdgeReindex AT CALL TIME. The batch holds
// live edge pointers that a later resolver pass mutates back to a resolved
// target, so a post-hoc read of r.Edge.To cannot tell a restub write from a
// rebind write.
type restubReindexRecord struct {
	from  string
	to    string
	oldTo string
	kind  graph.EdgeKind
}

// restubCountingStore is the write audit for the restub frontier: every
// ReindexEdges row the incremental commit issues, in order.
type restubCountingStore struct {
	graph.Store

	mu        sync.Mutex
	reindexes []restubReindexRecord
}

func newRestubCountingStore() *restubCountingStore {
	return &restubCountingStore{Store: graph.New()}
}

func (s *restubCountingStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.mu.Lock()
	for _, r := range batch {
		if r.Edge == nil {
			continue
		}
		s.reindexes = append(s.reindexes, restubReindexRecord{
			from: r.Edge.From, to: r.Edge.To, oldTo: r.OldTo, kind: r.Edge.Kind,
		})
	}
	s.mu.Unlock()
	s.Store.ReindexEdges(batch)
}

// restubWrites counts the durable rows that parked a previously-resolved edge
// under `unresolved::<name>` — i.e. the restub half of the write
// amplification, excluding the resolver's rebind rows.
func (s *restubCountingStore) restubWrites(name string) int {
	stub := graph.UnresolvedMarker + name
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.reindexes {
		if r.to == stub && !graph.IsUnresolvedTarget(r.oldTo) {
			n++
		}
	}
	return n
}

func (s *restubCountingStore) reset() {
	s.mu.Lock()
	s.reindexes = nil
	s.mu.Unlock()
}

const (
	restubDefPath    = "def.go"
	restubCallerPath = "caller.go"
	restubCallerID   = "caller.go::Bar"
)

func restubCallerNode() *graph.Node {
	return &graph.Node{
		ID: restubCallerID, Kind: graph.KindFunction, Name: "Bar", FilePath: restubCallerPath,
	}
}

func restubCallEdge(targetID string) *graph.Edge {
	return &graph.Edge{
		From: restubCallerID, To: targetID, Kind: graph.EdgeCalls,
		FilePath: restubCallerPath, Line: 3,
		Origin: graph.OriginLSPResolved, Tier: graph.ResolvedBy(graph.OriginLSPResolved),
		Confidence: 1.0,
	}
}

func fnNode(id, name string, meta map[string]any) *graph.Node {
	return &graph.Node{
		ID: id, Kind: graph.KindFunction, Name: name, FilePath: restubDefPath, Meta: meta,
	}
}
