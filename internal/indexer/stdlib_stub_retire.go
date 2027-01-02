package indexer

import (
	"maps"
	"slices"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// Retiring stdlib stubs an incremental edit leaves unreferenced.
//
// The resolver materialises a Go stdlib symbol stub, with a member_of edge to
// its module, for every stdlib function a file references. Evicting a file
// takes the file's own edges, but the stub and its membership live at no file,
// so an edit that drops the last call to strings.ToLower used to leave both in
// the graph, where a whole index of the edited tree has neither.
//
// The fix is bounded to what the edit touched: before a file's rows are
// evicted, the stdlib stubs its edges reference are noted; once the mutation's
// resolution has run, only those with no incoming edge anywhere in the store
// are checked further, and only those with no edge left but their own
// membership are removed, together with a module left without members
// (graph.RetirableStdlibStubs).
//
// The nodes of packages outside the index go the same way once no call lands on
// them (graph.RetirableExternalPackageNodes).

// stdlibStubCandidates holds the stubs noted before eviction until the
// mutation's resolution has run. The repository lane serialises mutations;
// the mutex only keeps the bookkeeping safe for any other caller.
type stdlibStubCandidates struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	calls map[string]struct{} // nodes that calls into packages without an index land on
	paths map[string]struct{}
}

// noteStdlibStubCandidates records the stdlib stubs referenced by the edges
// recorded in paths. Call it before the files' rows are evicted. A caller that
// already holds the files' prior adjacency passes it as view, so no extra read
// runs; otherwise the edges are read by recording file.
func (idx *Indexer) noteStdlibStubCandidates(view *incrementalPriorView, paths ...string) {
	if idx == nil || len(paths) == 0 {
		return
	}
	var ids, calls []string
	owned := func(id string) {
		if graph.IsStdlibStub(id) && graph.StubRepoPrefix(id) == idx.repoPrefix {
			ids = append(ids, id)
		} else if call, ok := graph.ExternalPackageCallNode(id); ok {
			calls = append(calls, call)
		}
	}
	if view != nil {
		for _, edges := range view.outByNode {
			for _, e := range edges {
				if e != nil {
					owned(e.To)
				}
			}
		}
		for _, edges := range view.inByNode {
			for _, e := range edges {
				if e != nil {
					owned(e.From)
				}
			}
		}
	} else {
		for _, id := range idx.stubEndpointsRecordedAt(paths) {
			owned(id)
		}
	}
	c := &idx.stdlibStubs
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paths == nil {
		c.paths = make(map[string]struct{})
	}
	for _, p := range paths {
		if p != "" {
			c.paths[p] = struct{}{}
		}
	}
	if c.calls == nil {
		c.calls = make(map[string]struct{})
	}
	for _, id := range calls {
		c.calls[id] = struct{}{}
	}
	if len(ids) == 0 {
		return
	}
	if c.ids == nil {
		c.ids = make(map[string]struct{})
	}
	for _, id := range ids {
		c.ids[id] = struct{}{}
	}
}

// stubEndpointsRecordedAt returns the stub endpoints of every edge recorded
// in paths, through the cheapest reader the store offers.
func (idx *Indexer) stubEndpointsRecordedAt(paths []string) []string {
	var ids []string
	add := func(from, to string) {
		for _, id := range [2]string{from, to} {
			if _, external := graph.ExternalPackageCallNode(id); external || graph.IsStub(id) {
				ids = append(ids, id)
			}
		}
	}
	if reader, ok := graph.EdgeEndpointsOf(idx.graph); ok {
		for _, row := range reader.EdgeEndpointsRecordedAt(paths) {
			add(row.From, row.To)
		}
		return ids
	}
	if reader, ok := graph.RecordedEdgesOf(idx.graph); ok {
		for _, e := range reader.RecordedEdgesAt(paths) {
			if e != nil {
				add(e.From, e.To)
			}
		}
		return ids
	}
	covered := make(map[string]struct{}, len(paths))
	var sources []string
	for _, p := range paths {
		covered[p] = struct{}{}
		for _, n := range idx.graph.GetFileNodes(p) {
			if n != nil {
				sources = append(sources, n.ID)
			}
		}
	}
	for _, edges := range idx.graph.GetOutEdgesByNodeIDs(sources) {
		for _, e := range edges {
			if e == nil {
				continue
			}
			if _, at := covered[e.FilePath]; at {
				add(e.From, e.To)
			}
		}
	}
	return ids
}

// retireUnreferencedStdlibStubs removes the noted stubs nothing references
// any more. Call it once the mutation's resolution has run: before that, a
// replacement call may still point at an unresolved placeholder rather than
// at the stub it binds to.
func (idx *Indexer) retireUnreferencedStdlibStubs() (retired bool) {
	if idx == nil || idx.inertReparsed != nil {
		// The per-file delta restates its inert files' prior rows after the
		// engine pass; it retires once they are back (runEditDelta).
		return false
	}
	c := &idx.stdlibStubs
	c.mu.Lock()
	candidates, calls, paths := c.ids, c.calls, c.paths
	c.ids, c.calls, c.paths = nil, nil, nil
	c.mu.Unlock()
	evicter, ok := idx.graph.(graph.PathlessNodeBatchEvicter)
	if !ok {
		return false
	}
	doomed := append(idx.unusedStdlibStubs(candidates, paths), idx.unusedExternalPackageNodes(calls, paths)...)
	if len(doomed) == 0 {
		return false
	}
	doomedNodes := idx.graph.GetNodesByIDs(doomed)
	nodesRemoved, edgesRemoved := evicter.EvictPathlessNodesByIDs(doomed)
	for _, id := range doomed {
		idx.removeFromSearch(doomedNodes[id])
	}
	idx.deleteSymbolFTS(doomed)
	return nodesRemoved+edgesRemoved > 0
}

// unusedExternalPackageNodes returns the nodes of the noted packages that no
// call lands on any more. A package of the edited files counts too: calls to it
// land on such nodes until it declares what they name.
func (idx *Indexer) unusedExternalPackageNodes(calls, paths map[string]struct{}) []string {
	noted := make(map[string]struct{}, len(calls))
	maps.Copy(noted, calls)
	for p := range paths {
		if importPath := idx.resolver.GoImportPath(idx.repoPrefix, p); importPath != "" {
			if call, ok := graph.ExternalPackageCallNode("dep::" + importPath + "::_"); ok {
				noted[call] = struct{}{}
			}
		}
	}
	if len(noted) == 0 {
		return nil
	}
	ids := slices.Collect(maps.Keys(noted))
	if counter, ok := idx.graph.(graph.InDegreeForNodes); ok {
		degree := counter.InDegreeForNodes(ids)
		ids = slices.DeleteFunc(ids, func(id string) bool { return degree[id] > 0 })
	}
	return graph.RetirableExternalPackageNodes(idx.graph, ids, nil)
}

func (idx *Indexer) unusedStdlibStubs(candidates, paths map[string]struct{}) []string {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	if counter, ok := idx.graph.(graph.InDegreeForNodes); ok {
		// Any incoming edge keeps a stub: the edited files' fresh calls as
		// much as another file's. One indexed count answers that for every
		// candidate without reading a popular stub's incoming rows.
		degree := counter.InDegreeForNodes(ids)
		ids = ids[:0]
		for id := range candidates {
			if degree[id] == 0 {
				ids = append(ids, id)
			}
		}
	} else if len(paths) > 0 {
		// Without a count, a stub the replacement rows still reference is
		// known live from one read by file, before any adjacency is loaded.
		recorded := make([]string, 0, len(paths))
		for p := range paths {
			recorded = append(recorded, p)
		}
		for _, id := range idx.stubEndpointsRecordedAt(recorded) {
			delete(candidates, id)
		}
		ids = ids[:0]
		for id := range candidates {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	nodes := idx.graph.GetNodesByIDs(ids)
	symbols := ids[:0]
	for _, id := range ids {
		if n := nodes[id]; n != nil && n.FilePath == "" {
			symbols = append(symbols, id)
		}
	}
	if len(symbols) == 0 {
		return nil
	}
	in, out := idx.graph.GetInEdgesByNodeIDs(symbols), idx.graph.GetOutEdgesByNodeIDs(symbols)
	return graph.RetirableStdlibStubs(idx.graph, symbols, in, out, nil)
}

func (c *stdlibStubCandidates) pending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ids) > 0 || len(c.calls) > 0
}

// retireParkedStdlibStubs retires the candidates a warm reconcile parked:
// its resolution is the workspace pass, so nothing retired them per repo.
func (mi *MultiIndexer) retireParkedStdlibStubs(lanesHeld bool) {
	mi.mu.RLock()
	parked := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		if idx != nil && idx.stdlibStubs.pending() {
			parked = append(parked, idx)
		}
	}
	mi.mu.RUnlock()
	for _, idx := range parked {
		err := mi.withDeferredRepositoryMutation(idx, lanesHeld, func() {
			finish := reach.BeginRepoTopologyMutation(idx.graph, idx.repoPrefix)
			changed := false
			defer func() { finish(changed, []string{}) }()
			changed = idx.retireUnreferencedStdlibStubs()
		})
		if err != nil {
			// The candidates stay parked for the repository's next mutation.
			mi.logger.Debug("stdlib stub retirement not admitted", zap.String("repo", idx.repoPrefix), zap.Error(err))
		}
	}
}
