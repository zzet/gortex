package graph

import (
	"fmt"
	"iter"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestProjectionCacheBudgetConcurrencyAndBounds(t *testing.T) {
	// Negative / zero limits normalize to 0 and refuse all reservations,
	// including TryReserve(0).
	neg := NewProjectionCacheBudget(-123)
	if neg.Limit() != 0 || neg.Used() != 0 || neg.Remaining() != 0 {
		t.Fatalf("negative budget not normalized: limit=%d used=%d rem=%d", neg.Limit(), neg.Used(), neg.Remaining())
	}
	if neg.HasHeadroom(0) || neg.HasHeadroom(1) || neg.TryReserve(0) || neg.TryReserve(1) {
		t.Fatal("disabled budget admitted reservation or headroom")
	}

	// Overflow safety near math.MaxInt64.
	huge := NewProjectionCacheBudget(math.MaxInt64)
	if !huge.TryReserve(100) {
		t.Fatal("failed reserving 100 from MaxInt64 budget")
	}
	if huge.HasHeadroom(math.MaxInt64) {
		t.Fatal("HasHeadroom overflowed with cur=100, n=MaxInt64")
	}
	if huge.TryReserve(math.MaxInt64) {
		t.Fatal("TryReserve overflowed with cur=100, n=MaxInt64")
	}
	if !huge.HasHeadroom(math.MaxInt64 - 100) {
		t.Fatal("HasHeadroom refused exact remaining MaxInt64-100")
	}
	huge.Release(math.MaxInt64)
	if huge.Used() != 0 {
		t.Fatalf("Release clamp failed: used=%d", huge.Used())
	}

	// Concurrent TryReserve / Release / HasHeadroom under -race.
	const limit = 16 * 1024
	b := NewProjectionCacheBudget(limit)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				sz := int64(((id+i)%16 + 1) * 64)
				_ = b.HasHeadroom(sz)
				if b.TryReserve(sz) {
					if u := b.Used(); u < 0 || u > b.Limit() {
						t.Errorf("used out of bounds: used=%d limit=%d", u, b.Limit())
					}
					b.Release(sz)
				}
			}
		}(g)
	}
	wg.Wait()
	if b.Used() != 0 {
		t.Fatalf("final used=%d, want 0", b.Used())
	}

	// SetLimit(0) disables reservations immediately.
	b.SetLimit(-1)
	if b.Limit() != 0 || b.TryReserve(1) || b.TryReserve(0) {
		t.Fatal("SetLimit(-1) did not disable budget")
	}
}

// testProjLayer implements OverlayLayerReader + OverlayLayerProjectionReader so
// stackLayerAdjacency can be exercised directly in internal/graph tests.
type testProjLayer struct {
	*OverlayLayer
	inEdges    map[string][]*Edge
	outEdges   map[string][]*Edge
	inCalls    atomic.Int64
	outCalls   atomic.Int64
	beforeLoad func()
}

func (l *testProjLayer) LayerInEdgesByNodeIDs(ids []string) map[string][]*Edge {
	l.inCalls.Add(1)
	if l.beforeLoad != nil {
		l.beforeLoad()
	}
	out := make(map[string][]*Edge, len(ids))
	for _, id := range ids {
		if edges := l.inEdges[id]; len(edges) > 0 {
			out[id] = edges
		}
	}
	return out
}

func (l *testProjLayer) LayerOutEdgesByNodeIDs(ids []string) map[string][]*Edge {
	l.outCalls.Add(1)
	if l.beforeLoad != nil {
		l.beforeLoad()
	}
	out := make(map[string][]*Edge, len(ids))
	for _, id := range ids {
		if edges := l.outEdges[id]; len(edges) > 0 {
			out[id] = edges
		}
	}
	return out
}

func (l *testProjLayer) LayerNodesInScope(repoPrefixes, filePaths []string, light bool, kinds ...NodeKind) []*Node {
	return nil
}
func (l *testProjLayer) LayerNodesByNames(names []string) map[string][]*Node { return nil }
func (l *testProjLayer) LayerEdgesByKinds(kinds []EdgeKind) []*Edge          { return nil }
func (l *testProjLayer) LayerRepoEdgesByKinds(repoPrefixes []string, kinds []EdgeKind) []RepoEdgeRow {
	return nil
}

// testBaseProjections wraps *Graph with ImportAdjacencyProjector and
// FileNodeIdentitySequencer for split-stack duplicate-cache tests.
type testBaseProjections struct {
	*Graph
	importCalls atomic.Int64
	fileCalls   atomic.Int64
	scopedCalls atomic.Int64
	imports     map[string][]string
}

func (b *testBaseProjections) ProjectImportAdjacency(paths []string) (map[string][]string, bool) {
	b.importCalls.Add(1)
	out := make(map[string][]string, len(paths))
	for _, p := range paths {
		if t := b.imports[p]; len(t) > 0 {
			out[p] = append([]string(nil), t...)
		}
	}
	return out, true
}

func (b *testBaseProjections) FileNodeIdentitiesSeq(repoPrefixes []string) iter.Seq[FileNodeIdentity] {
	b.fileCalls.Add(1)
	want := stringKeySet(repoPrefixes)
	return func(yield func(FileNodeIdentity) bool) {
		for n := range b.NodesByKind(KindFile) {
			if n == nil {
				continue
			}
			if repoPrefixes != nil {
				if _, ok := want[n.RepoPrefix]; !ok {
					continue
				}
			}
			if !yield(fileNodeIdentity(n)) {
				return
			}
		}
	}
}

func (b *testBaseProjections) EdgesInScopeSeq(repoPrefixes, filePaths []string, kinds ...EdgeKind) iter.Seq[ScopedEdgeRow] {
	b.scopedCalls.Add(1)
	wantKind := make(map[EdgeKind]struct{}, len(kinds))
	for _, k := range kinds {
		wantKind[k] = struct{}{}
	}
	return func(yield func(ScopedEdgeRow) bool) {
		for _, e := range b.AllEdges() {
			if e == nil {
				continue
			}
			if _, ok := wantKind[e.Kind]; !ok {
				continue
			}
			if !yield(ScopedEdgeRow{Edge: e, Source: b.GetNode(e.From), Target: b.GetNode(e.To)}) {
				return
			}
		}
	}
}

func TestBaseProjectionCacheBoundsAllMaps(t *testing.T) {
	if DefaultBaseProjectionCacheMaxBytes != 256<<20 {
		t.Fatalf("DefaultBaseProjectionCacheMaxBytes = %d, want %d", DefaultBaseProjectionCacheMaxBytes, int64(256<<20))
	}

	t.Run("EdgeSubCapAndAll15CachesAndDetach", func(t *testing.T) {
		const maxBytes = 64 << 10
		budget := NewProjectionCacheBudget(maxBytes * 2)
		c := NewBaseProjectionCacheWithBudget(maxBytes, budget, nil)

		// Flood edge maps (stackBaseAdj, stackLayerAdj, stackRecorded, stackBaseScoped)
		// past maxEdgeBytes (32 KiB) and verify non-edge caches still have headroom.
		base := New()
		layer := &testProjLayer{
			OverlayLayer: NewOverlayLayer(),
			inEdges:      make(map[string][]*Edge),
			outEdges:     make(map[string][]*Edge),
		}
		ids := make([]string, 0, 200)
		for i := 0; i < 200; i++ {
			id := fmt.Sprintf("r/f%03d.go::Fn%03d", i, i)
			ids = append(ids, id)
			e := &Edge{From: id, To: "r/target.go::T", Kind: EdgeCalls, FilePath: fmt.Sprintf("r/f%03d.go", i), Line: i + 1}
			base.AddEdge(e)
			layer.outEdges[id] = []*Edge{e}
		}
		view := NewOverlaidViewWithLayer(base, layer)
		dw := NewDeltaWriter(view, nil)
		dw.SetBaseProjectionCache(c)

		// 1. stackLayerAdj
		layerOut, ok := dw.stackLayerAdjacency(layer, layer, ids, false)
		if !ok || len(layerOut) != len(ids) {
			t.Fatalf("stackLayerAdjacency: ok=%t len=%d want %d", ok, len(layerOut), len(ids))
		}
		if c.edgeBytesAtomic.Load() > c.maxEdgeBytes {
			t.Fatalf("edgeBytes=%d exceeded maxEdgeBytes=%d", c.edgeBytesAtomic.Load(), c.maxEdgeBytes)
		}
		if c.Bytes() > c.MaxBytes() {
			t.Fatalf("Bytes=%d exceeded MaxBytes=%d", c.Bytes(), c.MaxBytes())
		}

		// 2. stackBaseAdj
		baseOut, ok := dw.stackBaseAdjacency(ids, false, func(missing []string) map[string][]*Edge {
			m := make(map[string][]*Edge, len(missing))
			for _, id := range missing {
				m[id] = []*Edge{{From: id, To: "r/b.go::B", Kind: EdgeCalls, FilePath: "r/a.go", Line: 1}}
			}
			return m
		})
		if !ok || len(baseOut) != len(ids) {
			t.Fatalf("stackBaseAdjacency incomplete: ok=%t len=%d", ok, len(baseOut))
		}
		if c.edgeBytesAtomic.Load() > c.maxEdgeBytes {
			t.Fatalf("edgeBytes=%d exceeded maxEdgeBytes=%d", c.edgeBytesAtomic.Load(), c.maxEdgeBytes)
		}

		// 3. stackRecorded
		rec := c.stackRecordedEdgesAt([]string{"r/f000.go", "r/f001.go"}, true, func(missing []string) []*Edge {
			var out []*Edge
			for _, p := range missing {
				out = append(out, &Edge{From: p + "::F", To: "r/t.go::T", Kind: EdgeCalls, FilePath: p, Line: 1})
			}
			return out
		})
		if len(rec) != 2 {
			t.Fatalf("stackRecordedEdgesAt len=%d want 2", len(rec))
		}

		// 4. stackBaseScoped
		scopedRows, ok := dw.stackBaseScopedEdges([]string{"r"}, []string{"r/f000.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: &Edge{From: "a", To: "b", Kind: EdgeCalls, FilePath: "r/f000.go"}}}
		})
		if !ok || len(scopedRows) != 1 {
			t.Fatalf("stackBaseScopedEdges ok=%t len=%d", ok, len(scopedRows))
		}

		// Even after saturating edgeBytes, non-edge caches still fit in the
		// reserved 50% headroom.
		// 5. imports
		imp, ok := c.importAdjacency([]string{"r/a.go", "r/a.go"}, true, func(missing []string) (map[string][]string, bool) {
			if len(missing) != 1 {
				t.Errorf("importAdjacency did not deduplicate: missing=%v", missing)
			}
			return map[string][]string{"r/a.go": {"r/b.go"}}, true
		})
		if !ok || len(imp["r/a.go"]) != 1 {
			t.Fatalf("importAdjacency failed: %v %t", imp, ok)
		}
		// 6. fileIDs
		fids := c.fileIdentities([]string{"r"}, true, func() []FileNodeIdentity {
			return []FileNodeIdentity{{ID: "r/a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"}}
		})
		if len(fids) != 1 {
			t.Fatalf("fileIdentities len=%d", len(fids))
		}
		// 7. stackImports
		si, ok := c.stackImportAdjacency([]string{"r/a.go", "r/a.go"}, true, func(missing []string) (map[string]stackImportEntry, bool) {
			if len(missing) != 1 {
				t.Errorf("stackImportAdjacency duplicate missing=%v", missing)
			}
			return map[string]stackImportEntry{"r/a.go": {targets: []string{"r/b.go"}, filtered: true}}, true
		})
		if !ok || len(si["r/a.go"].targets) != 1 {
			t.Fatalf("stackImportAdjacency failed: %v %t", si, ok)
		}
		// 8. stackFileIDs
		sfids := c.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity {
			return []FileNodeIdentity{{ID: "r/a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"}}
		})
		if len(sfids) != 1 {
			t.Fatalf("stackFileIdentities len=%d", len(sfids))
		}
		// 9. stackNodes
		sn, unc := c.stackFileNodes([]string{"r/a.go", "r/a.go"}, "type", true, func(missing []string) map[string][]*Node {
			if len(missing) != 1 {
				t.Errorf("stackFileNodes duplicate missing=%v", missing)
			}
			return map[string][]*Node{"r/a.go": {{ID: "r/a.go::T", Kind: KindType, Name: "T", FilePath: "r/a.go"}}}
		})
		if len(unc) != 0 || len(sn["r/a.go"]) != 1 {
			t.Fatalf("stackFileNodes failed: sn=%v unc=%v", sn, unc)
		}
		// 10. stackNameRows
		names := c.stackNames("r\x00go", []string{"Foo", "Foo"}, true, func(missing []string) map[string][]*Node {
			if len(missing) != 1 {
				t.Errorf("stackNames duplicate missing=%v", missing)
			}
			return map[string][]*Node{"Foo": {{ID: "r/a.go::Foo", Name: "Foo"}}}
		})
		if len(names["Foo"]) != 1 {
			t.Fatalf("stackNames failed: %v", names)
		}
		// 11. stackFacts (also verify duplicate targets do not duplicate returned facts)
		facts, err := c.stackRefFactsByTargets("r", []string{"t1", "t1"}, true, func(repo string, missing []string) (map[string][]RefFact, error) {
			if len(missing) != 1 {
				t.Errorf("stackRefFactsByTargets duplicate missing=%v", missing)
			}
			return map[string][]RefFact{"r/c.go": {{RepoPrefix: repo, FromID: "r/c.go::C", ToID: "t1", FilePath: "r/c.go"}}}, nil
		})
		if err != nil || len(facts["r/c.go"]) != 1 {
			t.Fatalf("stackRefFactsByTargets failed: facts=%v err=%v", facts, err)
		}
		// 12. stackPlaces
		places := c.stackPlacements([]string{"p1", "p1", "absent"}, true, func(missing []string) map[string]NodePlacement {
			if len(missing) != 2 {
				t.Errorf("stackPlacements duplicate missing=%v", missing)
			}
			return map[string]NodePlacement{"p1": {Kind: KindFunction, FilePath: "r/a.go", RepoPrefix: "r"}}
		})
		if len(places) != 1 || places["p1"].FilePath != "r/a.go" {
			t.Fatalf("stackPlacements failed: %v", places)
		}
		// 13. stackRepos (including empty slice charged >= CacheMapEntryOverhead)
		repos := c.stackRepoPrefixes(true, func() []string { return []string{"r"} })
		if len(repos) != 1 || repos[0] != "r" {
			t.Fatalf("stackRepoPrefixes failed: %v", repos)
		}
		// 14. stackPathNodes
		pn := c.stackFileNodesByPath([]string{"r/a.go", "r/a.go"}, true, func(missing []string) map[string][]*Node {
			if len(missing) != 1 {
				t.Errorf("stackFileNodesByPath duplicate missing=%v", missing)
			}
			return map[string][]*Node{"r/a.go": {{ID: "r/a.go::A", Name: "A"}}}
		})
		if len(pn["r/a.go"]) != 1 {
			t.Fatalf("stackFileNodesByPath failed: %v", pn)
		}
		// 15. stackInIDs
		inIDs := c.stackInIdentities([]string{"t1", "t1"}, true, func(missing []string) map[string][]EdgeIdentity {
			if len(missing) != 1 {
				t.Errorf("stackInIdentities duplicate missing=%v", missing)
			}
			return map[string][]EdgeIdentity{"t1": {{From: "s1", To: "t1", Kind: EdgeCalls}}}
		})
		if len(inIDs["t1"]) != 1 {
			t.Fatalf("stackInIdentities failed: %v", inIDs)
		}

		if c.Bytes() <= 0 || c.Bytes() > c.MaxBytes() {
			t.Fatalf("Bytes=%d out of (0, %d]", c.Bytes(), c.MaxBytes())
		}
		if budget.Used() != c.Bytes() {
			t.Fatalf("budget.Used()=%d != cache.Bytes()=%d", budget.Used(), c.Bytes())
		}
		// Verify second calls hit non-edge caches (proving edge flood didn't starve them).
		if _, ok := c.stackImportAdjacency([]string{"r/a.go"}, true, func([]string) (map[string]stackImportEntry, bool) {
			t.Fatal("stackImports should have hit")
			return nil, false
		}); !ok {
			t.Fatal("stackImports miss")
		}
		c.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity {
			t.Fatal("stackFileIDs should have hit")
			return nil
		})
		c.stackFileNodes([]string{"r/a.go"}, "type", true, func([]string) map[string][]*Node {
			t.Fatal("stackNodes should have hit")
			return nil
		})

		// Detach must clear all 15 internal maps and release exact bytes.
		beforeBytes := c.Bytes()
		freed := c.Detach()
		if freed != beforeBytes || c.Bytes() != 0 || budget.Used() != 0 || !c.Detached() {
			t.Fatalf("Detach mismatch: freed=%d before=%d bytes=%d used=%d detached=%t",
				freed, beforeBytes, c.Bytes(), budget.Used(), c.Detached())
		}
		if c.imports != nil || c.fileIDs != nil || c.stackImports != nil || c.stackFileIDs != nil ||
			c.stackNodes != nil || c.stackNameRows != nil || c.stackFacts != nil || c.stackPlaces != nil ||
			c.stackRepos != nil || c.stackReposRead || c.stackPathNodes != nil || c.stackLayerAdj != nil ||
			c.stackBaseAdj[0] != nil || c.stackBaseAdj[1] != nil || c.stackBaseAdjLen != 0 ||
			c.stackBaseScoped != nil || c.stackBaseScopedLen != 0 || c.stackRecorded != nil ||
			c.stackRecordedLen != 0 || c.stackInIDs != nil ||
			c.edgeLRU.head != nil || c.edgeLRU.tail != nil ||
			c.nonEdgeLRU.head != nil || c.nonEdgeLRU.tail != nil ||
			c.evictableEdgeBytes != 0 || c.evictableNonEdgeBytes != 0 {
			t.Fatal("Detach did not clear all 15 internal caches and LRU state")
		}
		// Second Detach is idempotent.
		if c.Detach() != 0 {
			t.Fatal("second Detach freed non-zero bytes")
		}
	})

	t.Run("NegativeEntriesAccountedAndCapped", func(t *testing.T) {
		budget := NewProjectionCacheBudget(256)
		c := NewBaseProjectionCacheWithBudget(256, budget, nil)
		// Empty stackRepoPrefixes still charges >= CacheMapEntryOverhead.
		repos := c.stackRepoPrefixes(true, func() []string { return nil })
		if len(repos) != 0 || c.Bytes() < CacheMapEntryOverhead {
			t.Fatalf("empty stackRepoPrefixes bytes=%d, want >= %d", c.Bytes(), CacheMapEntryOverhead)
		}
		// Flood empty negative entries in stackBaseAdj; must stop at maxEdgeBytes (128).
		dw := NewDeltaWriter(New(), nil)
		dw.SetBaseProjectionCache(c)
		keys := []string{"k1", "k2", "k3", "k4", "k5", "k6"}
		out, ok := dw.stackBaseAdjacency(keys, false, func(missing []string) map[string][]*Edge {
			return map[string][]*Edge{}
		})
		if !ok || len(out) != 0 {
			t.Fatalf("stackBaseAdjacency empty: ok=%t len=%d", ok, len(out))
		}
		if c.edgeBytesAtomic.Load() > c.maxEdgeBytes || c.Bytes() > c.MaxBytes() {
			t.Fatalf("negative entries bypassed cap: bytes=%d edgeBytes=%d maxEdge=%d", c.Bytes(), c.edgeBytesAtomic.Load(), c.maxEdgeBytes)
		}
		if len(c.stackBaseAdj[0]) >= len(keys) {
			t.Fatalf("negative entries were not capped: stored=%d of %d", len(c.stackBaseAdj[0]), len(keys))
		}
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after detach: %d", budget.Used())
		}
	})

	t.Run("PrepareHeadroomGuardsAndSpeculativeFill", func(t *testing.T) {
		var pressureCalls atomic.Int64
		budget := NewProjectionCacheBudget(512)
		// Fill global budget completely so HasHeadroom is false for any positive request.
		if !budget.TryReserve(512) {
			t.Fatal("reserve full failed")
		}
		defer budget.Release(512)
		c := NewBaseProjectionCacheWithBudget(256, budget, func(need int64) int64 {
			pressureCalls.Add(1)
			return 0
		})

		// 1. allowEvict == false (SetSpeculativeCacheFill(true)) must NEVER call onPressure.
		c.stackNames("r\x00go", []string{"A"}, false, func(missing []string) map[string][]*Node {
			return map[string][]*Node{"A": nil}
		})
		if pressureCalls.Load() != 0 {
			t.Fatalf("allowEvict=false invoked onPressure %d times", pressureCalls.Load())
		}

		// 2. Atomic single-key insert exceeding local avail (256) must NOT call onPressure.
		bigRows := make([]FileNodeIdentity, 10)
		for i := range bigRows {
			bigRows[i] = FileNodeIdentity{ID: fmt.Sprintf("r/f%d.go", i), FilePath: fmt.Sprintf("r/f%d.go", i)}
		}
		c.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity { return bigRows })
		if pressureCalls.Load() != 0 {
			t.Fatalf("oversized atomic insert invoked onPressure %d times", pressureCalls.Load())
		}

		// 3. Batch where every item exceeds remaining local avail must NOT call onPressure.
		// Pre-fill local cache to leave tiny remaining avail (< CacheMapEntryOverhead).
		budget.Release(220)
		c.stackNames("r\x00go", []string{"k1", "k2", "k3"}, true, func(missing []string) map[string][]*Node {
			return map[string][]*Node{}
		})
		// Re-fill global budget so HasHeadroom is false again.
		for budget.TryReserve(1) {
		}
		pressureCalls.Store(0)
		// Now remLocalAvail is < 64 bytes (256 - 3*~70 = ~46 bytes), so even a single
		// small batch item exceeds remaining avail; admittableCost must be 0.
		c.stackNames("r\x00go", []string{"unadmittable_item"}, true, func(missing []string) map[string][]*Node {
			return map[string][]*Node{"unadmittable_item": nil}
		})
		if pressureCalls.Load() != 0 {
			t.Fatalf("batch exceeding remaining local avail invoked onPressure %d times", pressureCalls.Load())
		}
		c.Detach()
	})

	t.Run("DisabledAndMidFlightDetachReturnCompleteResults", func(t *testing.T) {
		// Disabled cache (maxBytes=0) returns complete results across batch & atomic methods.
		disabled := NewBaseProjectionCacheWithBudget(0, NewProjectionCacheBudget(0), nil)
		outImp, ok := disabled.importAdjacency([]string{"r/a.go"}, true, func(missing []string) (map[string][]string, bool) {
			return map[string][]string{"r/a.go": {"r/b.go"}}, true
		})
		if !ok || len(outImp["r/a.go"]) != 1 || disabled.Bytes() != 0 {
			t.Fatalf("disabled importAdjacency failed: %v %t bytes=%d", outImp, ok, disabled.Bytes())
		}
		if rows := disabled.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity {
			return []FileNodeIdentity{{ID: "r/a.go"}}
		}); len(rows) != 1 || disabled.Bytes() != 0 {
			t.Fatalf("disabled stackFileIdentities failed: %v", rows)
		}

		// Mid-flight Detach during load must return complete results and write nothing to cache.
		budget := NewProjectionCacheBudget(64 << 10)
		c := NewBaseProjectionCacheWithBudget(32<<10, budget, nil)
		gotNames := c.stackNames("r\x00go", []string{"X"}, true, func(missing []string) map[string][]*Node {
			c.Detach()
			return map[string][]*Node{"X": {{ID: "r/a.go::X", Name: "X"}}}
		})
		if len(gotNames["X"]) != 1 || c.Bytes() != 0 || budget.Used() != 0 || c.stackNameRows != nil {
			t.Fatalf("mid-flight Detach corrupted result or state: got=%v bytes=%d used=%d map=%v",
				gotNames, c.Bytes(), budget.Used(), c.stackNameRows)
		}

		// Concurrent duplicate misses must never double-charge or panic.
		c2 := NewBaseProjectionCacheWithBudget(64<<10, budget, nil)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res := c2.stackPlacements([]string{"id1", "id2"}, true, func(missing []string) map[string]NodePlacement {
					return map[string]NodePlacement{
						"id1": {Kind: KindFunction, FilePath: "r/a.go", RepoPrefix: "r"},
						"id2": {Kind: KindFunction, FilePath: "r/b.go", RepoPrefix: "r"},
					}
				})
				if len(res) != 2 {
					t.Errorf("concurrent stackPlacements returned %d entries, want 2", len(res))
				}
			}()
		}
		close(start)
		wg.Wait()
		expected := EstimateMapEntryBytes(len("id1")) + EstimateNodePlacementBytes(&NodePlacement{Kind: KindFunction, FilePath: "r/a.go", RepoPrefix: "r"}) +
			EstimateMapEntryBytes(len("id2")) + EstimateNodePlacementBytes(&NodePlacement{Kind: KindFunction, FilePath: "r/b.go", RepoPrefix: "r"})
		if c2.Bytes() != expected || budget.Used() != expected {
			t.Fatalf("concurrent duplicate misses double-charged: bytes=%d budget=%d want=%d", c2.Bytes(), budget.Used(), expected)
		}
		c2.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget not zero after detach: %d", budget.Used())
		}
	})

	t.Run("StackLayerAdjacencyFallbackMidFlightDetachAndSpillover", func(t *testing.T) {
		mkLayer := func() (*testProjLayer, *OverlaidView) {
			base := New()
			l := &testProjLayer{
				OverlayLayer: NewOverlayLayer(),
				outEdges: map[string][]*Edge{
					"n1": {{From: "n1", To: "t1", Kind: EdgeCalls, FilePath: "r/a.go", Line: 1}},
					"n2": {{From: "n2", To: "t2", Kind: EdgeCalls, FilePath: "r/a.go", Line: 2}},
					"n3": {{From: "n3", To: "t3", Kind: EdgeCalls, FilePath: "r/a.go", Line: 3}},
				},
			}
			return l, NewOverlaidViewWithLayer(base, l)
		}

		// (a) maxBytes == 0 falls back cleanly to per-delta dw.adjacencyCache.
		l0, view0 := mkLayer()
		dw0 := NewDeltaWriter(view0, nil)
		dw0.SetBaseProjectionCache(NewBaseProjectionCacheWithBudget(0, nil, nil))
		res1 := dw0.cachedLayerAdjacency(l0, l0, []string{"n1", "n2"}, false)
		res2 := dw0.cachedLayerAdjacency(l0, l0, []string{"n1", "n2"}, false)
		if len(res1) != 2 || len(res2) != 2 || l0.outCalls.Load() != 1 || dw0.DeltaStats().LayerRowsRead != 2 {
			t.Fatalf("disabled fallback failed: len=%d/%d calls=%d rows=%d",
				len(res1), len(res2), l0.outCalls.Load(), dw0.DeltaStats().LayerRowsRead)
		}

		// (b) Already detached falls back cleanly to per-delta dw.adjacencyCache.
		lDet, viewDet := mkLayer()
		cDet := NewBaseProjectionCache()
		cDet.Detach()
		dwDet := NewDeltaWriter(viewDet, nil)
		dwDet.SetBaseProjectionCache(cDet)
		if res := dwDet.cachedLayerAdjacency(lDet, lDet, []string{"n1"}, false); len(res) != 1 || lDet.outCalls.Load() != 1 {
			t.Fatalf("detached fallback failed: len=%d calls=%d", len(res), lDet.outCalls.Load())
		}
		if res := dwDet.cachedLayerAdjacency(lDet, lDet, []string{"n1"}, false); len(res) != 1 || lDet.outCalls.Load() != 1 {
			t.Fatalf("detached second read re-queried layer: len=%d calls=%d", len(res), lDet.outCalls.Load())
		}

		// (c) Mid-flight Detach between Phase 1 and Phase 2 preserves LayerRowsRead,
		// complete output, zero writes into detached cache, and spills to dw.adjacencyCache.
		lMid, viewMid := mkLayer()
		budgetMid := NewProjectionCacheBudget(64 << 10)
		cMid := NewBaseProjectionCacheWithBudget(32<<10, budgetMid, nil)
		lMid.beforeLoad = func() { cMid.Detach() }
		dwMid := NewDeltaWriter(viewMid, nil)
		dwMid.SetBaseProjectionCache(cMid)
		outMid := dwMid.cachedLayerAdjacency(lMid, lMid, []string{"n1", "n2"}, false)
		if len(outMid) != 2 || dwMid.DeltaStats().LayerRowsRead != 2 || cMid.Bytes() != 0 || budgetMid.Used() != 0 {
			t.Fatalf("mid-flight detach failed: len=%d rows=%d bytes=%d used=%d",
				len(outMid), dwMid.DeltaStats().LayerRowsRead, cMid.Bytes(), budgetMid.Used())
		}
		// Repeat within same DeltaWriter hits spillover without re-querying layer.
		lMid.beforeLoad = nil
		outMid2 := dwMid.cachedLayerAdjacency(lMid, lMid, []string{"n1", "n2"}, false)
		if len(outMid2) != 2 || lMid.outCalls.Load() != 1 || dwMid.DeltaStats().LayerRowsRead != 2 {
			t.Fatalf("mid-flight detach spillover failed: len=%d calls=%d rows=%d",
				len(outMid2), lMid.outCalls.Load(), dwMid.DeltaStats().LayerRowsRead)
		}

		// (d) Saturated maxEdgeBytes on attached cache spills unadmitted IDs into
		// per-delta dw.adjacencyCache so repeat reads within one DeltaWriter hit
		// SQLite once without pinning memory across deltas.
		lSpill, viewSpill := mkLayer()
		oneCost := EstimateMapEntryBytes(len("n1")) + EstimateEdgesBytes(lSpill.outEdges["n1"])
		// maxBytes = 2 * oneCost => maxEdgeBytes = oneCost (fits exactly 1 ID, spills n2 & n3).
		cSpill := NewBaseProjectionCacheWithBudget(oneCost*2, nil, nil)
		dwSpill1 := NewDeltaWriter(viewSpill, nil)
		dwSpill1.SetBaseProjectionCache(cSpill)
		r1 := dwSpill1.cachedLayerAdjacency(lSpill, lSpill, []string{"n1", "n2", "n3"}, false)
		rowsAfterFirst := dwSpill1.DeltaStats().LayerRowsRead
		callsAfterFirst := lSpill.outCalls.Load()
		r2 := dwSpill1.cachedLayerAdjacency(lSpill, lSpill, []string{"n1", "n2", "n3"}, false)
		if len(r1) != 3 || len(r2) != 3 || rowsAfterFirst != 3 ||
			dwSpill1.DeltaStats().LayerRowsRead != rowsAfterFirst ||
			lSpill.outCalls.Load() != callsAfterFirst {
			t.Fatalf("same-delta spillover re-queried SQLite: r1=%d r2=%d rows=%d->%d calls=%d->%d",
				len(r1), len(r2), rowsAfterFirst, dwSpill1.DeltaStats().LayerRowsRead, callsAfterFirst, lSpill.outCalls.Load())
		}
		if cSpill.edgeBytesAtomic.Load() > cSpill.maxEdgeBytes {
			t.Fatalf("edgeBytes=%d exceeded maxEdgeBytes=%d", cSpill.edgeBytesAtomic.Load(), cSpill.maxEdgeBytes)
		}
		// Fresh DeltaWriter only re-queries the 2 unadmitted IDs (not n1).
		dwSpill2 := NewDeltaWriter(viewSpill, nil)
		dwSpill2.SetBaseProjectionCache(cSpill)
		r3 := dwSpill2.cachedLayerAdjacency(lSpill, lSpill, []string{"n1", "n2", "n3"}, false)
		if len(r3) != 3 || dwSpill2.DeltaStats().LayerRowsRead != 2 {
			t.Fatalf("fresh delta should query only 2 spilled IDs, got len=%d rows=%d", len(r3), dwSpill2.DeltaStats().LayerRowsRead)
		}
	})

	t.Run("SplitStackNoDoubleCacheAndScopedStreaming", func(t *testing.T) {
		g := New()
		g.AddNode(&Node{ID: "r/a.go", Kind: KindFile, Name: "a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"})
		g.AddNode(&Node{ID: "r/a.go::A", Kind: KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"})
		g.AddNode(&Node{ID: "r/b.go", Kind: KindFile, Name: "b.go", FilePath: "r/b.go", RepoPrefix: "r", Language: "go"})
		g.AddEdge(&Edge{From: "r/a.go::A", To: "r/b.go", Kind: EdgeCalls, FilePath: "r/a.go", Line: 5})
		base := &testBaseProjections{Graph: g, imports: map[string][]string{"r/a.go": {"r/b.go"}}}
		c := NewBaseProjectionCache()
		dw := NewDeltaWriter(base, nil)
		dw.SetBaseProjectionCache(c)

		var files []FileNodeIdentity
		for row := range dw.FileNodeIdentitiesSeq([]string{"r"}) {
			files = append(files, row)
		}
		if len(files) != 2 {
			t.Fatalf("FileNodeIdentitiesSeq len=%d want 2", len(files))
		}
		adj, ok := dw.ProjectImportAdjacency([]string{"r/a.go"})
		if !ok || len(adj["r/a.go"]) != 1 || adj["r/a.go"][0] != "r/b.go" {
			t.Fatalf("ProjectImportAdjacency=%v ok=%t", adj, ok)
		}
		_, fileMisses, _, importMisses := c.Stats()
		_, stackFileMisses := c.StackFileStats()
		_, stackImportMisses := c.StackStats()
		if fileMisses != 0 || importMisses != 0 {
			t.Fatalf("split stack double-cached into base maps: fileMisses=%d importMisses=%d", fileMisses, importMisses)
		}
		if stackFileMisses != 1 || stackImportMisses != 1 {
			t.Fatalf("expected stack misses=1/1, got file=%d import=%d", stackFileMisses, stackImportMisses)
		}

		// stackBaseScopedEdges returns (nil, false) when disabled or detached so
		// EdgesInScopeSeq streams directly.
		dwDisabled := NewDeltaWriter(base, nil)
		dwDisabled.SetBaseProjectionCache(NewBaseProjectionCacheWithBudget(0, nil, nil))
		if rows, ok := dwDisabled.stackBaseScopedEdges([]string{"r"}, []string{"r/a.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			t.Fatal("disabled stackBaseScopedEdges should not invoke load")
			return nil
		}); ok || rows != nil {
			t.Fatalf("disabled stackBaseScopedEdges ok=%t rows=%v", ok, rows)
		}
		var streamed int
		for range dwDisabled.EdgesInScopeSeq([]string{"r"}, []string{"r/a.go"}, EdgeCalls) {
			streamed++
		}
		if streamed != 1 {
			t.Fatalf("EdgesInScopeSeq streamed %d rows, want 1", streamed)
		}
		c.Detach()
		if rows, ok := dw.stackBaseScopedEdges([]string{"r"}, []string{"r/a.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			t.Fatal("detached stackBaseScopedEdges should not invoke load")
			return nil
		}); ok || rows != nil {
			t.Fatalf("detached stackBaseScopedEdges ok=%t rows=%v", ok, rows)
		}
	})

	t.Run("RowCapRefusalNeverLeaksBudget", func(t *testing.T) {
		budget := NewProjectionCacheBudget(16 << 20)
		c := NewBaseProjectionCacheWithBudget(8<<20, budget, nil)
		c.stackBaseAdjLen = maxStackBaseAdjacencyRows
		c.stackBaseScopedLen = maxStackBaseScopedRows
		c.stackRecordedLen = stackRecordedEdgesMaxRows

		dw := NewDeltaWriter(New(), nil)
		dw.SetBaseProjectionCache(c)
		if out, ok := dw.stackBaseAdjacency([]string{"id1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"id1": {{From: "id1", To: "t", Kind: EdgeCalls}}}
		}); !ok || len(out["id1"]) != 1 {
			t.Fatalf("stackBaseAdjacency row-cap failed: ok=%t out=%v", ok, out)
		}
		if rows, ok := dw.stackBaseScopedEdges([]string{"r"}, []string{"r/a.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: &Edge{From: "a", To: "b", Kind: EdgeCalls}}}
		}); !ok || len(rows) != 1 {
			t.Fatalf("stackBaseScopedEdges row-cap failed: ok=%t len=%d", ok, len(rows))
		}
		if rec := c.stackRecordedEdgesAt([]string{"r/a.go"}, true, func([]string) []*Edge {
			return []*Edge{{From: "a", To: "b", Kind: EdgeCalls, FilePath: "r/a.go"}}
		}); len(rec) != 1 {
			t.Fatalf("stackRecordedEdgesAt row-cap failed: len=%d", len(rec))
		}
		if budget.Used() != 0 || c.Bytes() != 0 {
			t.Fatalf("row-cap refusal leaked budget: budget.Used()=%d cache.Bytes()=%d", budget.Used(), c.Bytes())
		}
	})
}

func TestNodesInFilesByKindDoesNotPopulateStackPathNodes(t *testing.T) {
	g := New()
	g.AddBatch([]*Node{
		{ID: "r/a.go", Kind: KindFile, Name: "a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a.go::MyType", Kind: KindType, Name: "MyType", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a.go::MyIface", Kind: KindInterface, Name: "MyIface", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a.go::MyFunc", Kind: KindFunction, Name: "MyFunc", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/b.go", Kind: KindFile, Name: "b.go", FilePath: "r/b.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/b.go::OtherType", Kind: KindType, Name: "OtherType", FilePath: "r/b.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/b.go::OtherFunc", Kind: KindFunction, Name: "OtherFunc", FilePath: "r/b.go", RepoPrefix: "r", Language: "go"},
	}, nil)
	counter := &fileNodeReadCounter{Graph: g}
	cache := NewBaseProjectionCache()
	kinds := []NodeKind{KindType, KindInterface}

	// 1. Cold call caches matching types in stackNodes while leaving stackPathNodes empty.
	dw1 := NewDeltaWriter(counter, nil)
	dw1.SetBaseProjectionCache(cache)
	got1 := dw1.NodesInFilesByKind([]string{"r/a.go"}, kinds)
	if len(got1) != 2 {
		t.Fatalf("first NodesInFilesByKind got %d nodes, want 2", len(got1))
	}
	if _, pathMisses := cache.StackFileNodeStats(); pathMisses != 0 {
		t.Fatalf("NodesInFilesByKind populated stackPathNodes: pathMisses=%d", pathMisses)
	}
	if len(cache.stackPathNodes) != 0 {
		t.Fatalf("stackPathNodes should remain empty, got %d entries", len(cache.stackPathNodes))
	}
	if nodeHits, nodeMisses := cache.StackNodeStats(); nodeHits != 0 || nodeMisses != 1 {
		t.Fatalf("first StackNodeStats=%d/%d want 0/1", nodeHits, nodeMisses)
	}

	// 2. Second call hits stackNodes without calling GetFileNodesByPaths again.
	readsBefore := counter.reads
	dw2 := NewDeltaWriter(counter, nil)
	dw2.SetBaseProjectionCache(cache)
	got2 := dw2.NodesInFilesByKind([]string{"r/a.go"}, kinds)
	if len(got2) != 2 || counter.reads != readsBefore {
		t.Fatalf("second call missed stackNodes: len=%d reads=%d->%d", len(got2), readsBefore, counter.reads)
	}
	if nodeHits, nodeMisses := cache.StackNodeStats(); nodeHits != 1 || nodeMisses != 1 {
		t.Fatalf("second StackNodeStats=%d/%d want 1/1", nodeHits, nodeMisses)
	}

	// 3. When stackPathNodes IS already populated (e.g. via GetFileNodesByPaths),
	// NodesInFilesByKind reads from it and skips composeFileNodesOver completely.
	dw3 := NewDeltaWriter(counter, nil)
	dw3.SetBaseProjectionCache(cache)
	_ = dw3.GetFileNodesByPaths([]string{"r/b.go"})
	readsAfterPathWarm := counter.reads
	got3 := dw3.NodesInFilesByKind([]string{"r/b.go"}, kinds)
	if len(got3) != 1 || got3[0].ID != "r/b.go::OtherType" {
		t.Fatalf("pre-populated stackPathNodes read wrong nodes: %+v", got3)
	}
	if counter.reads != readsAfterPathWarm {
		t.Fatalf("NodesInFilesByKind called composeFileNodesOver despite stackPathNodes hit: reads=%d->%d",
			readsAfterPathWarm, counter.reads)
	}
}

func TestChainLayerRowsForgetBeforeEpochPrunesTooLarge(t *testing.T) {
	keeper := NewChainLayerRows(16, 2)

	smallLayer := NewOverlayLayer()
	smallLayer.AddNode("r/a.go", &Node{ID: "r/a.go::A", Kind: KindFunction, Name: "A", FilePath: "r/a.go"})

	bigLayer := NewOverlayLayer()
	for i := 0; i < 4; i++ {
		bigLayer.AddNode("r/big.go", &Node{ID: fmt.Sprintf("r/big.go::F%d", i), Kind: KindFunction, Name: fmt.Sprintf("F%d", i), FilePath: "r/big.go"})
	}

	// Populate gen 7 at epoch 1 (kept), epoch 2 (tooLarge), epoch 3 (kept),
	// and gen 8 at epoch 1 (kept, unrelated generation).
	if _, ok := keeper.get(chainLayerKey{generation: 7, epoch: 1}, smallLayer); !ok {
		t.Fatal("gen 7 epoch 1 should fit")
	}
	if _, ok := keeper.get(chainLayerKey{generation: 7, epoch: 2}, bigLayer); ok {
		t.Fatal("gen 7 epoch 2 should be marked tooLarge")
	}
	if _, ok := keeper.get(chainLayerKey{generation: 7, epoch: 3}, smallLayer); !ok {
		t.Fatal("gen 7 epoch 3 should fit")
	}
	if _, ok := keeper.get(chainLayerKey{generation: 8, epoch: 1}, smallLayer); !ok {
		t.Fatal("gen 8 epoch 1 should fit")
	}

	// Nil receiver is safe.
	var nilKeeper *ChainLayerRows
	nilKeeper.ForgetBeforeEpoch(7, 3)

	keeper.ForgetBeforeEpoch(7, 3)
	if keeper.Holds(7, 1) {
		t.Fatal("gen 7 epoch 1 should have been forgotten")
	}
	if !keeper.Holds(7, 3) {
		t.Fatal("gen 7 epoch 3 should remain kept")
	}
	if !keeper.Holds(8, 1) {
		t.Fatal("unrelated gen 8 epoch 1 should remain kept")
	}
	keeper.mu.Lock()
	_, bigStillMarked := keeper.tooLarge[chainLayerKey{generation: 7, epoch: 2}]
	orderLen := len(keeper.order)
	keeper.mu.Unlock()
	if bigStillMarked {
		t.Fatal("tooLarge marker for superseded epoch 2 was not pruned")
	}
	if orderLen != 2 {
		t.Fatalf("orderLen=%d want 2", orderLen)
	}
}

func TestBaseProjectionCacheIntraStackLRUEviction(t *testing.T) {
	mkEdge := func(from, to, path string, padLen int) *Edge {
		return &Edge{
			From:     from,
			To:       to,
			Kind:     EdgeCalls,
			FilePath: path,
			Line:     1,
			Context:  strings.Repeat("x", padLen),
		}
	}

	t.Run("EdgeSubCapEvictsLRUAndAdmitsNewFile", func(t *testing.T) {
		eAdj := mkEdge("r/a.go::A1", "r/t.go::T", "r/a.go", 120)
		eRec := mkEdge("r/a.go::A2", "r/t.go::T", "r/a_rec.go", 120)
		eScoped := mkEdge("r/a.go::A3", "r/t.go::T", "r/a_scoped.go", 120)
		eLayer := mkEdge("r/a.go::A4", "r/t.go::T", "r/a.go", 120)
		eFileB := mkEdge("r/b.go::B1", "r/t.go::T", "r/b.go", 120)

		scopedKey := stackBaseScopedKey([]string{"r"}, []string{"r/a_scoped.go"}, []EdgeKind{EdgeCalls})
		cAdj := EstimateMapEntryBytes(len("r/a.go::A1")) + EstimateEdgesBytes([]*Edge{eAdj})
		cRec := EstimateMapEntryBytes(len("r/a_rec.go")) + EstimateEdgesBytes([]*Edge{eRec})
		cScoped := EstimateMapEntryBytes(len(scopedKey)) + EstimateScopedEdgeRowsBytes([]ScopedEdgeRow{{Edge: eScoped}})
		cLayer := EstimateMapEntryBytes(len("r/a.go::A4")) + EstimateEdgesBytes([]*Edge{eLayer})
		maxEdge := cAdj + cRec + cScoped + cLayer

		budget := NewProjectionCacheBudget(maxEdge * 4)
		c := NewBaseProjectionCacheWithBudget(maxEdge*2, budget, nil)

		layer := &testProjLayer{
			OverlayLayer: NewOverlayLayer(),
			outEdges:     map[string][]*Edge{"r/a.go::A4": {eLayer}},
		}
		dw := NewDeltaWriter(NewOverlaidViewWithLayer(New(), layer), nil)
		dw.SetBaseProjectionCache(c)

		// Fill maxEdgeBytes across all 4 edge maps for File A in order:
		// adj -> rec -> scoped -> layer.
		if _, ok := dw.stackBaseAdjacency([]string{"r/a.go::A1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"r/a.go::A1": {eAdj}}
		}); !ok {
			t.Fatal("stackBaseAdjacency failed")
		}
		_ = c.stackRecordedEdgesAt([]string{"r/a_rec.go"}, true, func([]string) []*Edge {
			return []*Edge{eRec}
		})
		if _, ok := dw.stackBaseScopedEdges([]string{"r"}, []string{"r/a_scoped.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: eScoped}}
		}); !ok {
			t.Fatal("stackBaseScopedEdges failed")
		}
		if res := dw.cachedLayerAdjacency(layer, layer, []string{"r/a.go::A4"}, false); len(res) != 1 {
			t.Fatalf("cachedLayerAdjacency len=%d want 1", len(res))
		}
		if c.edgeBytesAtomic.Load() != maxEdge || c.IntraEvictions() != 0 {
			t.Fatalf("precondition failed: edgeBytes=%d want=%d intraEvict=%d", c.edgeBytesAtomic.Load(), maxEdge, c.IntraEvictions())
		}

		// Touch the oldest entry (r/a.go::A1) so it becomes MRU and r/a_rec.go becomes LRU.
		if _, ok := dw.stackBaseAdjacency([]string{"r/a.go::A1"}, false, func([]string) map[string][]*Edge {
			t.Fatal("expected hit on r/a.go::A1")
			return nil
		}); !ok {
			t.Fatal("stackBaseAdjacency touch failed")
		}

		// Switch to File B (allowEvict=true); must evict oldest untouched (r/a_rec.go),
		// preserve touched MRU (r/a.go::A1), and admit File B.
		if _, ok := dw.stackBaseAdjacency([]string{"r/b.go::B1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"r/b.go::B1": {eFileB}}
		}); !ok {
			t.Fatal("File B stackBaseAdjacency failed")
		}
		if c.edgeBytesAtomic.Load() > c.maxEdgeBytes || c.Bytes() > c.MaxBytes() {
			t.Fatalf("bounds exceeded: edge=%d/%d bytes=%d/%d", c.edgeBytesAtomic.Load(), c.maxEdgeBytes, c.Bytes(), c.MaxBytes())
		}
		if c.IntraEvictions() == 0 || budget.IntraEvictions() != c.IntraEvictions() {
			t.Fatalf("intra eviction counters mismatch: cache=%d budget=%d", c.IntraEvictions(), budget.IntraEvictions())
		}

		// File B hits on repeat save.
		if _, ok := dw.stackBaseAdjacency([]string{"r/b.go::B1"}, false, func([]string) map[string][]*Edge {
			t.Fatal("File B should have hit after admission")
			return nil
		}); !ok {
			t.Fatal("File B repeat failed")
		}
		// Touched MRU File A key survived.
		if _, ok := dw.stackBaseAdjacency([]string{"r/a.go::A1"}, false, func([]string) map[string][]*Edge {
			t.Fatal("touched MRU key r/a.go::A1 was wrongly evicted")
			return nil
		}); !ok {
			t.Fatal("File A MRU repeat failed")
		}
		// Oldest untouched File A key (r/a_rec.go) was evicted.
		c.mu.Lock()
		_, recStillPresent := c.stackRecorded["r/a_rec.go"]
		c.mu.Unlock()
		if recStillPresent {
			t.Fatal("oldest untouched entry r/a_rec.go was not evicted")
		}

		intraBeforeDetach := c.IntraEvictions()
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget.Used()=%d after Detach, want 0", budget.Used())
		}
		if c.IntraEvictions() != intraBeforeDetach {
			t.Fatalf("IntraEvictions reset across Detach: %d -> %d", intraBeforeDetach, c.IntraEvictions())
		}
	})

	t.Run("StackLayerAdjEvictSoleBucketEntryAndReAdmit", func(t *testing.T) {
		e1 := mkEdge("n1", "t1", "r/a.go", 64)
		e2 := mkEdge("n2", "t2", "r/a.go", 64)
		oneCost := EstimateMapEntryBytes(len("n1")) + EstimateEdgesBytes([]*Edge{e1})

		budget := NewProjectionCacheBudget(oneCost * 4)
		c := NewBaseProjectionCacheWithBudget(oneCost*2, budget, nil) // maxEdgeBytes == oneCost
		layer := &testProjLayer{
			OverlayLayer: NewOverlayLayer(),
			outEdges: map[string][]*Edge{
				"n1": {e1},
				"n2": {e2},
			},
		}
		view := NewOverlaidViewWithLayer(New(), layer)

		// Batch 1: admit sole ID n1 into bucket (level=0, incoming=false).
		dw1 := NewDeltaWriter(view, nil)
		dw1.SetBaseProjectionCache(c)
		if res := dw1.cachedLayerAdjacency(layer, layer, []string{"n1"}, false); len(res) != 1 {
			t.Fatalf("batch 1 len=%d want 1", len(res))
		}
		if c.Bytes() != oneCost || budget.Used() != oneCost {
			t.Fatalf("batch 1 accounting mismatch: cache=%d budget=%d want=%d", c.Bytes(), budget.Used(), oneCost)
		}

		// Batch 2: admit n2 into the same bucket; evicting n1 deletes the emptied
		// inner map c.stackLayerAdj[key], and Phase 3 must allocate and store a fresh
		// inner map without writing into an orphaned alias.
		dw2 := NewDeltaWriter(view, nil)
		dw2.SetBaseProjectionCache(c)
		if res := dw2.cachedLayerAdjacency(layer, layer, []string{"n2"}, false); len(res) != 1 {
			t.Fatalf("batch 2 len=%d want 1", len(res))
		}
		if c.IntraEvictions() != 1 {
			t.Fatalf("IntraEvictions=%d want 1", c.IntraEvictions())
		}
		if budget.Used() != c.Bytes() || c.Bytes() != oneCost {
			t.Fatalf("batch 2 accounting mismatch: cache=%d budget=%d want=%d", c.Bytes(), budget.Used(), oneCost)
		}

		// Fresh DeltaWriter must hit n2 with 0 layer rows read.
		callsBefore := layer.outCalls.Load()
		dw3 := NewDeltaWriter(view, nil)
		dw3.SetBaseProjectionCache(c)
		res3 := dw3.cachedLayerAdjacency(layer, layer, []string{"n2"}, false)
		if len(res3) != 1 || dw3.DeltaStats().LayerRowsRead != 0 || layer.outCalls.Load() != callsBefore {
			t.Fatalf("replacement n2 missed cache: len=%d rows=%d calls=%d->%d",
				len(res3), dw3.DeltaStats().LayerRowsRead, callsBefore, layer.outCalls.Load())
		}
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget.Used()=%d after Detach, want 0", budget.Used())
		}
	})

	t.Run("EdgeReclaimsBorrowedNonEdgeSpace", func(t *testing.T) {
		const maxBytes = 10_000 // maxEdgeBytes = 5_000
		budget := NewProjectionCacheBudget(maxBytes * 2)
		c := NewBaseProjectionCacheWithBudget(maxBytes, budget, nil)
		dw := NewDeltaWriter(New(), nil)
		dw.SetBaseProjectionCache(c)

		// Fill ~80% of maxBytes (~8_000 B) with cold non-edge entries.
		for i := 0; i < 16; i++ {
			name := fmt.Sprintf("Cold%02d", i)
			c.stackNames("r\x00go", []string{name}, true, func([]string) map[string][]*Node {
				return map[string][]*Node{
					name: {{ID: name, Name: name, QualName: strings.Repeat("n", 100)}},
				}
			})
		}
		nonEdgeBefore := len(c.stackNameRows)
		if c.Bytes() < 7_000 || c.Bytes() > 9_000 {
			t.Fatalf("unexpected non-edge fill: bytes=%d", c.Bytes())
		}

		// Add ~10% edge entries (~1_000 B) so curBytes is near maxBytes (~9_000 B).
		eSeed1 := mkEdge("r/s.go::E1", "r/t.go::T", "r/s.go", 150)
		eSeed2 := mkEdge("r/s.go::E2", "r/t.go::T", "r/s.go", 150)
		dw.stackBaseAdjacency([]string{"r/s.go::E1", "r/s.go::E2"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"r/s.go::E1": {eSeed1}, "r/s.go::E2": {eSeed2}}
		})

		// Admit new edge entries (~2_500 B; total edge ~3_500 B <= maxEdgeBytes=5_000 B,
		// while total bytes exceed maxBytes=10_000 B). Phase B must evict from nonEdgeLRU
		// first so edge entries reclaim up to maxEdgeBytes instead of starving edgeLRU.
		newIDs := []string{"r/n.go::N1", "r/n.go::N2", "r/n.go::N3", "r/n.go::N4", "r/n.go::N5"}
		dw.stackBaseAdjacency(newIDs, false, func(missing []string) map[string][]*Edge {
			m := make(map[string][]*Edge, len(missing))
			for _, id := range missing {
				m[id] = []*Edge{mkEdge(id, "r/t.go::T", "r/n.go", 150)}
			}
			return m
		})

		if len(c.stackNameRows) >= nonEdgeBefore {
			t.Fatalf("Phase B did not evict nonEdgeLRU: before=%d after=%d", nonEdgeBefore, len(c.stackNameRows))
		}
		if c.edgeBytesAtomic.Load() > c.maxEdgeBytes || c.Bytes() > c.MaxBytes() {
			t.Fatalf("bounds exceeded: edge=%d/%d bytes=%d/%d", c.edgeBytesAtomic.Load(), c.maxEdgeBytes, c.Bytes(), c.MaxBytes())
		}
		// Both original 10% edge seeds and newly admitted edges must still hit.
		allEdges := append([]string{"r/s.go::E1", "r/s.go::E2"}, newIDs...)
		dw.stackBaseAdjacency(allEdges, false, func(missing []string) map[string][]*Edge {
			t.Fatalf("edge entries were starved/evicted instead of reclaiming nonEdgeLRU: missing=%v", missing)
			return nil
		})
		if budget.Used() != c.Bytes() {
			t.Fatalf("budget mismatch: budget=%d cache=%d", budget.Used(), c.Bytes())
		}
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after Detach: %d", budget.Used())
		}
	})

	t.Run("SpeculativeFillNeverEvictsIntraStack", func(t *testing.T) {
		e1 := mkEdge("r/a.go::A1", "r/t.go::T", "r/a.go", 100)
		oneEdgeCost := EstimateMapEntryBytes(len("r/a.go::A1")) + EstimateEdgesBytes([]*Edge{e1})
		budget := NewProjectionCacheBudget(oneEdgeCost * 4)
		c := NewBaseProjectionCacheWithBudget(oneEdgeCost*2, budget, nil) // maxEdgeBytes == oneEdgeCost

		dw := NewDeltaWriter(New(), nil)
		dw.SetBaseProjectionCache(c)
		// Seed 1 edge entry and 1 non-edge entry filling both ceilings.
		dw.stackBaseAdjacency([]string{"r/a.go::A1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"r/a.go::A1": {e1}}
		})
		c.stackNames("r\x00go", []string{"KeepMe"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"KeepMe": {{ID: "r/a.go::KeepMe", Name: "KeepMe", QualName: strings.Repeat("k", 20)}}}
		})

		// Speculative fill (allowEvict=false) must refuse without evicting.
		dw.SetSpeculativeCacheFill(true)
		dw.stackBaseAdjacency([]string{"r/b.go::B1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"r/b.go::B1": {mkEdge("r/b.go::B1", "r/t.go::T", "r/b.go", 100)}}
		})
		_ = c.stackRecordedEdgesAt([]string{"r/b.go"}, false, func([]string) []*Edge {
			return []*Edge{mkEdge("r/b.go::B1", "r/t.go::T", "r/b.go", 100)}
		})
		_, _ = dw.stackBaseScopedEdges([]string{"r"}, []string{"r/b.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: mkEdge("r/b.go::B1", "r/t.go::T", "r/b.go", 100)}}
		})
		c.stackNames("r\x00go", []string{"OverflowNonEdge"}, false, func([]string) map[string][]*Node {
			return map[string][]*Node{"OverflowNonEdge": {{ID: "r/b.go::O", Name: "O", QualName: strings.Repeat("z", 200)}}}
		})

		if c.IntraEvictions() != 0 || budget.IntraEvictions() != 0 {
			t.Fatalf("speculative fill evicted entries: cache=%d budget=%d", c.IntraEvictions(), budget.IntraEvictions())
		}
		// Original entries remain intact.
		dw.SetSpeculativeCacheFill(false)
		dw.stackBaseAdjacency([]string{"r/a.go::A1"}, false, func([]string) map[string][]*Edge {
			t.Fatal("existing edge entry was evicted by speculative fill")
			return nil
		})
		c.stackNames("r\x00go", []string{"KeepMe"}, true, func([]string) map[string][]*Node {
			t.Fatal("existing non-edge entry was evicted by speculative fill")
			return nil
		})
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after Detach: %d", budget.Used())
		}
	})

	t.Run("SameBatchNeverSelfCannibalizes", func(t *testing.T) {
		e1 := mkEdge("n1", "t1", "r/a.go", 80)
		e2 := mkEdge("n2", "t2", "r/a.go", 80)
		e3 := mkEdge("n3", "t3", "r/a.go", 80)
		e4 := mkEdge("n4", "t4", "r/a.go", 80)
		oneCost := EstimateMapEntryBytes(len("n1")) + EstimateEdgesBytes([]*Edge{e1})

		budget := NewProjectionCacheBudget(oneCost * 8)
		c := NewBaseProjectionCacheWithBudget(oneCost*4, budget, nil) // maxEdgeBytes = 2 * oneCost
		layer := &testProjLayer{
			OverlayLayer: NewOverlayLayer(),
			outEdges: map[string][]*Edge{
				"n1": {e1},
				"n2": {e2},
				"n3": {e3},
				"n4": {e4},
			},
		}
		dw := NewDeltaWriter(NewOverlaidViewWithLayer(New(), layer), nil)
		dw.SetBaseProjectionCache(c)

		r1 := dw.cachedLayerAdjacency(layer, layer, []string{"n1", "n2", "n3", "n4"}, false)
		if len(r1) != 4 {
			t.Fatalf("first batch len=%d want 4", len(r1))
		}
		if c.IntraEvictions() != 0 {
			t.Fatalf("same-batch self-cannibalized: IntraEvictions=%d", c.IntraEvictions())
		}
		if c.edgeBytesAtomic.Load() != 2*oneCost {
			t.Fatalf("expected 2 prefix entries admitted (%d bytes), got %d", 2*oneCost, c.edgeBytesAtomic.Load())
		}
		// Repeat call in same DeltaWriter must hit cache + spillover without re-querying layer.
		callsBefore := layer.outCalls.Load()
		rowsBefore := dw.DeltaStats().LayerRowsRead
		r2 := dw.cachedLayerAdjacency(layer, layer, []string{"n1", "n2", "n3", "n4"}, false)
		if len(r2) != 4 || layer.outCalls.Load() != callsBefore || dw.DeltaStats().LayerRowsRead != rowsBefore {
			t.Fatalf("repeat same-delta read re-queried layer: len=%d calls=%d->%d rows=%d->%d",
				len(r2), callsBefore, layer.outCalls.Load(), rowsBefore, dw.DeltaStats().LayerRowsRead)
		}
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after Detach: %d", budget.Used())
		}
	})

	t.Run("NonEdgeMaxBytesEvictionAndPinnedHeadroomGuard", func(t *testing.T) {
		pinnedRows := make([]FileNodeIdentity, 10)
		for i := range pinnedRows {
			pinnedRows[i] = FileNodeIdentity{
				ID:         fmt.Sprintf("r/f%02d.go", i),
				FilePath:   fmt.Sprintf("r/f%02d.go", i),
				RepoPrefix: "r",
				Language:   "go",
			}
		}
		pinnedCost := EstimateMapEntryBytes(len("r")) + EstimateFileNodeIdentitiesBytes(pinnedRows)
		maxBytes := pinnedCost + 3200
		budget := NewProjectionCacheBudget(maxBytes * 2)
		c := NewBaseProjectionCacheWithBudget(maxBytes, budget, nil)

		// 1. Seed pinned stackFileIDs.
		_ = c.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity { return pinnedRows })
		if c.Bytes() != pinnedCost {
			t.Fatalf("pinnedCost=%d got bytes=%d", pinnedCost, c.Bytes())
		}

		// 2. Seed all 7 evictable non-edge maps with stackPathNodes("p_touch") inserted FIRST (oldest!).
		_ = c.stackFileNodesByPath([]string{"p_touch"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"p_touch": {{ID: "p_touch::P", Name: "P", FilePath: "p_touch"}}}
		})
		_ = c.stackNames("r\x00go", []string{"OldName"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"OldName": {{ID: "r/a.go::OldName", Name: "OldName"}}}
		})
		if _, err := c.stackRefFactsByTargets("r", []string{"t1"}, true, func(repo string, _ []string) (map[string][]RefFact, error) {
			return map[string][]RefFact{"r/a.go": {{RepoPrefix: repo, FromID: "r/a.go::A", ToID: "t1", FilePath: "r/a.go"}}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = c.stackFileNodes([]string{"r/n.go"}, "type", true, func([]string) map[string][]*Node {
			return map[string][]*Node{"r/n.go": {{ID: "r/n.go::T", Kind: KindType, Name: "T", FilePath: "r/n.go"}}}
		})
		_ = c.stackPlacements([]string{"pl1"}, true, func([]string) map[string]NodePlacement {
			return map[string]NodePlacement{"pl1": {Kind: KindFunction, FilePath: "r/p.go", RepoPrefix: "r"}}
		})
		_, _ = c.stackImportAdjacency([]string{"r/imp.go"}, true, func([]string) (map[string]stackImportEntry, bool) {
			return map[string]stackImportEntry{"r/imp.go": {targets: []string{"r/dep.go"}}}, true
		})
		_ = c.stackInIdentities([]string{"in1"}, true, func([]string) map[string][]EdgeIdentity {
			return map[string][]EdgeIdentity{"in1": {{From: "r/c.go::C", To: "in1", Kind: EdgeCalls}}}
		})

		// Pad remaining headroom so next insert forces eviction.
		rem := c.MaxBytes() - c.Bytes()
		if rem > 100 {
			_ = c.stackNames("r\x00go", []string{"Filler"}, true, func([]string) map[string][]*Node {
				return map[string][]*Node{"Filler": {{ID: "f", Name: "Filler", QualName: strings.Repeat("f", int(max(int64(1), rem-450)))}}}
			})
		}

		// Touch p_touch via peekFileNodesByPath so it becomes MRU and OldName becomes LRU!
		hits, missing := c.peekFileNodesByPath([]string{"p_touch"})
		if len(hits) != 1 || len(missing) != 0 {
			t.Fatalf("peekFileNodesByPath hit failed: hits=%d missing=%v", len(hits), missing)
		}

		// Insert FreshName (needs ~450 B) -> must evict OldName, preserve touched p_touch and pinned stackFileIDs.
		_ = c.stackNames("r\x00go", []string{"FreshName"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"FreshName": {{ID: "r/a.go::FreshName", Name: "FreshName", QualName: strings.Repeat("n", 60)}}}
		})
		if c.IntraEvictions() == 0 {
			t.Fatal("expected intra-stack non-edge eviction")
		}
		if c.Bytes() > c.MaxBytes() {
			t.Fatalf("Bytes=%d > MaxBytes=%d", c.Bytes(), c.MaxBytes())
		}
		// Touched p_touch survived.
		if hits2, miss2 := c.peekFileNodesByPath([]string{"p_touch"}); len(hits2) != 1 || len(miss2) != 0 {
			t.Fatalf("peekFileNodesByPath-touched entry p_touch was evicted: hits=%d miss=%v", len(hits2), miss2)
		}
		// OldName was evicted.
		c.mu.Lock()
		_, oldNameStill := c.stackNameRows["r\x00go\x00OldName"]
		c.mu.Unlock()
		if oldNameStill {
			t.Fatal("untouched LRU entry OldName survived eviction")
		}
		// Pinned stackFileIDs survived.
		_ = c.stackFileIdentities([]string{"r"}, true, func() []FileNodeIdentity {
			t.Fatal("pinned stackFileIDs was evicted")
			return nil
		})

		// Un-admittable entry exceeding (maxBytes - pinnedBytes) but <= maxBytes
		// must return false WITHOUT evicting any healthy cached entry.
		evBefore := c.IntraEvictions()
		tooBig := &Node{ID: "r/big.go::Big", Name: "Big", QualName: strings.Repeat("B", int(maxBytes-pinnedCost)+100)}
		_ = c.stackNames("r\x00go", []string{"TooBigForPinnedHeadroom"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"TooBigForPinnedHeadroom": {tooBig}}
		})
		if c.IntraEvictions() != evBefore {
			t.Fatalf("un-admittable entry exceeding maxBytes-pinnedBytes wiped healthy entries: evictions %d->%d",
				evBefore, c.IntraEvictions())
		}
		// Both p_touch and FreshName still hit.
		if hits3, _ := c.peekFileNodesByPath([]string{"p_touch"}); len(hits3) != 1 {
			t.Fatal("p_touch lost after un-admittable refusal")
		}
		_ = c.stackNames("r\x00go", []string{"FreshName"}, true, func([]string) map[string][]*Node {
			t.Fatal("FreshName lost after un-admittable refusal")
			return nil
		})
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after Detach: %d", budget.Used())
		}
	})

	t.Run("LoweredSetLimitOvershootRefusesWithoutWiping", func(t *testing.T) {
		budget := NewProjectionCacheBudget(1024)
		if !budget.TryReserve(512) {
			t.Fatal("external reserve failed")
		}
		defer budget.Release(512)

		c := NewBaseProjectionCacheWithBudget(512, budget, nil)
		_ = c.stackNames("r\x00go", []string{"K1", "K2"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"K1": nil, "K2": nil}
		})
		if c.Bytes() == 0 || c.IntraEvictions() != 0 {
			t.Fatalf("precondition failed: bytes=%d intraEvict=%d", c.Bytes(), c.IntraEvictions())
		}

		// Shrink budget limit below external reservation (512 > 256) so incoming
		// entry cannot fit even if every entry in c were evicted.
		budget.SetLimit(256)
		_ = c.stackNames("r\x00go", []string{"K3"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"K3": nil}
		})
		if c.IntraEvictions() != 0 {
			t.Fatalf("lowered SetLimit overshoot wiped entries: IntraEvictions=%d", c.IntraEvictions())
		}
		// Existing entries still hit.
		_ = c.stackNames("r\x00go", []string{"K1", "K2"}, true, func([]string) map[string][]*Node {
			t.Fatal("existing entries were wiped under lowered SetLimit overshoot")
			return nil
		})
		c.Detach()
	})

	t.Run("GlobalBudgetShortfallWithoutOtherStacksEvictsLocally", func(t *testing.T) {
		const limit = 2048
		budget := NewProjectionCacheBudget(limit)
		if !budget.TryReserve(1024) {
			t.Fatal("external reserve failed")
		}
		var pressureCalls atomic.Int64
		// maxBytes == limit so local ceilings have plenty of room; only global budget is full.
		c := NewBaseProjectionCacheWithBudget(limit, budget, func(int64) int64 {
			pressureCalls.Add(1)
			return 0
		})

		// Fill remaining ~1024 B of global budget inside c across 2 entries (~420 B each).
		_ = c.stackNames("r\x00go", []string{"G1"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"G1": {{ID: "G1", Name: "G1", QualName: strings.Repeat("a", 20)}}}
		})
		_ = c.stackNames("r\x00go", []string{"G2"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"G2": {{ID: "G2", Name: "G2", QualName: strings.Repeat("b", 20)}}}
		})
		// Fill any remaining slack externally so global budget has < 1 entry free.
		slack := budget.Remaining()
		if slack > 0 {
			if !budget.TryReserve(slack) {
				t.Fatal("slack reserve failed")
			}
		}

		// Insert G3: local cache has ample headroom, onPressure returns 0, so Phase C
		// must evict G1 locally to satisfy global TryReserve and admit G3.
		_ = c.stackNames("r\x00go", []string{"G3"}, true, func([]string) map[string][]*Node {
			return map[string][]*Node{"G3": {{ID: "G3", Name: "G3", QualName: strings.Repeat("c", 20)}}}
		})
		if pressureCalls.Load() == 0 {
			t.Fatal("expected prepareHeadroom to attempt onPressure")
		}
		if c.IntraEvictions() == 0 {
			t.Fatal("expected Phase C to evict oldest entry locally")
		}
		if u := budget.Used(); u < 0 || u > limit {
			t.Fatalf("budget.Used()=%d out of [0, %d]", u, limit)
		}
		// G3 must hit on repeat read.
		_ = c.stackNames("r\x00go", []string{"G3"}, true, func([]string) map[string][]*Node {
			t.Fatal("G3 was not admitted via Phase C local eviction")
			return nil
		})
		c.Detach()
		budget.Release(1024 + slack)
		if budget.Used() != 0 {
			t.Fatalf("budget.Used()=%d after Detach + external release, want 0", budget.Used())
		}
	})

	t.Run("RowCapEvictionAcrossEdgeMaps", func(t *testing.T) {
		prevBaseAdj := maxStackBaseAdjacencyRows
		prevRec := stackRecordedEdgesMaxRows
		prevScoped := maxStackBaseScopedRows
		maxStackBaseAdjacencyRows = 4
		stackRecordedEdgesMaxRows = 4
		maxStackBaseScopedRows = 4
		t.Cleanup(func() {
			maxStackBaseAdjacencyRows = prevBaseAdj
			stackRecordedEdgesMaxRows = prevRec
			maxStackBaseScopedRows = prevScoped
		})

		// (a) stackBaseAdj: shared row cap across dir=0 & dir=1, preserves 0-row negative
		// entries, rejects oversized & allowEvict=false without evicting, and respects same-batch guard.
		budget := NewProjectionCacheBudget(1 << 20)
		c := NewBaseProjectionCacheWithBudget(512<<10, budget, nil)
		dw := NewDeltaWriter(New(), nil)
		dw.SetBaseProjectionCache(c)

		// Batch 1: 0-row negative "neg0" + 2-row "out1" (dir=0) + 2-row "in1" (dir=1) => 4 rows.
		dw.stackBaseAdjacency([]string{"neg0", "out1"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{
				"neg0": nil,
				"out1": {mkEdge("out1", "t1", "r/a.go", 4), mkEdge("out1", "t2", "r/a.go", 4)},
			}
		})
		dw.stackBaseAdjacency([]string{"in1"}, true, func([]string) map[string][]*Edge {
			return map[string][]*Edge{
				"in1": {mkEdge("s1", "in1", "r/a.go", 4), mkEdge("s2", "in1", "r/a.go", 4)},
			}
		})
		if c.stackBaseAdjLen != 4 || c.IntraEvictions() != 0 {
			t.Fatalf("seed mismatch: len=%d intra=%d", c.stackBaseAdjLen, c.IntraEvictions())
		}

		// Oversized single entry (5 rows > 4) must NOT evict.
		dw.stackBaseAdjacency([]string{"huge"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"huge": {
				mkEdge("huge", "t1", "r/a.go", 1), mkEdge("huge", "t2", "r/a.go", 1),
				mkEdge("huge", "t3", "r/a.go", 1), mkEdge("huge", "t4", "r/a.go", 1),
				mkEdge("huge", "t5", "r/a.go", 1),
			}}
		})
		if c.IntraEvictions() != 0 {
			t.Fatalf("oversized entry evicted rows: intra=%d", c.IntraEvictions())
		}

		// Speculative fill (allowEvict=false) must NOT evict.
		dw.SetSpeculativeCacheFill(true)
		dw.stackBaseAdjacency([]string{"spec"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"spec": {mkEdge("spec", "t1", "r/a.go", 1), mkEdge("spec", "t2", "r/a.go", 1)}}
		})
		dw.SetSpeculativeCacheFill(false)
		if c.IntraEvictions() != 0 {
			t.Fatalf("allowEvict=false evicted rows: intra=%d", c.IntraEvictions())
		}

		// Batch 2: admit 2-row "out2" (dir=0) -> evicts "out1" (dir=0), preserves 0-row "neg0" and "in1".
		dw.stackBaseAdjacency([]string{"out2"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"out2": {mkEdge("out2", "t1", "r/a.go", 4), mkEdge("out2", "t2", "r/a.go", 4)}}
		})
		if c.stackBaseAdjLen != 4 || c.IntraEvictions() != 1 {
			t.Fatalf("batch 2 mismatch: len=%d intra=%d", c.stackBaseAdjLen, c.IntraEvictions())
		}
		// 0-row negative entry "neg0" must still hit.
		dw.stackBaseAdjacency([]string{"neg0"}, false, func([]string) map[string][]*Edge {
			t.Fatal("0-row negative entry neg0 was wrongly evicted during row reclamation")
			return nil
		})

		// Batch 3: admit 3-row "in2" (dir=1) -> must evict both "in1" (dir=1) and "out2" (dir=0),
		// still preserving "neg0".
		dw.stackBaseAdjacency([]string{"in2"}, true, func([]string) map[string][]*Edge {
			return map[string][]*Edge{"in2": {
				mkEdge("s1", "in2", "r/a.go", 4), mkEdge("s2", "in2", "r/a.go", 4), mkEdge("s3", "in2", "r/a.go", 4),
			}}
		})
		if c.stackBaseAdjLen != 3 {
			t.Fatalf("batch 3 stackBaseAdjLen=%d want 3", c.stackBaseAdjLen)
		}
		dw.stackBaseAdjacency([]string{"neg0"}, false, func([]string) map[string][]*Edge {
			t.Fatal("neg0 lost on cross-direction row eviction")
			return nil
		})

		// Same-batch row guard: single batch requesting two 3-row entries ("sb1", "sb2")
		// admits "sb1" (evicting "in2") and refuses "sb2" without self-evicting "sb1".
		intraBeforeSB := c.IntraEvictions()
		dw.stackBaseAdjacency([]string{"sb1", "sb2"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{
				"sb1": {mkEdge("sb1", "t1", "r/a.go", 4), mkEdge("sb1", "t2", "r/a.go", 4), mkEdge("sb1", "t3", "r/a.go", 4)},
				"sb2": {mkEdge("sb2", "t1", "r/a.go", 4), mkEdge("sb2", "t2", "r/a.go", 4), mkEdge("sb2", "t3", "r/a.go", 4)},
			}
		})
		if c.IntraEvictions() != intraBeforeSB+1 || c.stackBaseAdjLen != 3 {
			t.Fatalf("same-batch row guard failed: intra=%d->%d len=%d", intraBeforeSB, c.IntraEvictions(), c.stackBaseAdjLen)
		}
		dw.stackBaseAdjacency([]string{"sb1"}, false, func([]string) map[string][]*Edge {
			t.Fatal("same-batch entry sb1 was self-evicted by sb2")
			return nil
		})
		if budget.Used() != c.Bytes() {
			t.Fatalf("budget mismatch: budget=%d cache=%d", budget.Used(), c.Bytes())
		}
		c.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after c.Detach: %d", budget.Used())
		}

		// (b) Interleaved row-cap + byte-cap eviction advancing batch.rowScan cleanly.
		eLayerBig := mkEdge("lay1", "t", "r/l.go", 400)
		eAdjSmall := mkEdge("a1", "t1", "r/a.go", 10)
		eAdjSmall2 := mkEdge("a1", "t2", "r/a.go", 10)
		twoRowCost := EstimateMapEntryBytes(len("a1")) + EstimateEdgesBytes([]*Edge{eAdjSmall, eAdjSmall2})
		layerCost := EstimateMapEntryBytes(len("lay1")) + EstimateEdgesBytes([]*Edge{eLayerBig})
		// maxEdgeBytes fits layerCost + 2*twoRowCost, so inserting 2 new 2-row entries
		// of slightly larger byte cost triggers BOTH ensureEdgeRowCapLocked AND tryAdmitLocked Phase A.
		interMaxEdge := layerCost + 2*twoRowCost + 64
		cInter := NewBaseProjectionCacheWithBudget(interMaxEdge*2, budget, nil)
		lay := &testProjLayer{
			OverlayLayer: NewOverlayLayer(),
			outEdges:     map[string][]*Edge{"lay1": {eLayerBig}},
		}
		dwInter := NewDeltaWriter(NewOverlaidViewWithLayer(New(), lay), nil)
		dwInter.SetBaseProjectionCache(cInter)
		_ = dwInter.cachedLayerAdjacency(lay, lay, []string{"lay1"}, false)
		dwInter.stackBaseAdjacency([]string{"a1", "a2"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{
				"a1": {eAdjSmall, eAdjSmall2},
				"a2": {mkEdge("a2", "t1", "r/a.go", 10), mkEdge("a2", "t2", "r/a.go", 10)},
			}
		})
		// Now insert b1 (2 rows, larger payload forcing Phase A to pop lay1 after row-cap pops a1)
		// and b2 (2 rows, forcing row-cap to resume batch.rowScan and pop a2).
		dwInter.stackBaseAdjacency([]string{"b1", "b2"}, false, func([]string) map[string][]*Edge {
			return map[string][]*Edge{
				"b1": {mkEdge("b1", "t1", "r/b.go", 200), mkEdge("b1", "t2", "r/b.go", 200)},
				"b2": {mkEdge("b2", "t1", "r/b.go", 200), mkEdge("b2", "t2", "r/b.go", 200)},
			}
		})
		if cInter.stackBaseAdjLen > maxStackBaseAdjacencyRows ||
			cInter.edgeBytesAtomic.Load() > cInter.maxEdgeBytes ||
			cInter.Bytes() != budget.Used() {
			t.Fatalf("interleaved row+byte eviction invariant failed: rows=%d edge=%d/%d bytes=%d budget=%d",
				cInter.stackBaseAdjLen, cInter.edgeBytesAtomic.Load(), cInter.maxEdgeBytes, cInter.Bytes(), budget.Used())
		}
		dwInter.stackBaseAdjacency([]string{"b1", "b2"}, false, func(missing []string) map[string][]*Edge {
			t.Fatalf("interleaved new entries did not stick: missing=%v", missing)
			return nil
		})
		cInter.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after cInter.Detach: %d", budget.Used())
		}

		// (c) stackRecorded row-cap eviction (4 rows) + 0-row negative preservation.
		cRec := NewBaseProjectionCacheWithBudget(512<<10, budget, nil)
		_ = cRec.stackRecordedEdgesAt([]string{"r/neg.go", "r/p1.go", "r/p2.go"}, true, func([]string) []*Edge {
			return []*Edge{
				mkEdge("a", "b", "r/p1.go", 4), mkEdge("a", "c", "r/p1.go", 4),
				mkEdge("d", "e", "r/p2.go", 4), mkEdge("d", "f", "r/p2.go", 4),
			}
		})
		// Oversized & allowEvict=false must not evict.
		_ = cRec.stackRecordedEdgesAt([]string{"r/big.go"}, true, func([]string) []*Edge {
			return []*Edge{
				mkEdge("x", "1", "r/big.go", 1), mkEdge("x", "2", "r/big.go", 1),
				mkEdge("x", "3", "r/big.go", 1), mkEdge("x", "4", "r/big.go", 1),
				mkEdge("x", "5", "r/big.go", 1),
			}
		})
		_ = cRec.stackRecordedEdgesAt([]string{"r/spec.go"}, false, func([]string) []*Edge {
			return []*Edge{mkEdge("x", "1", "r/spec.go", 1), mkEdge("x", "2", "r/spec.go", 1)}
		})
		if cRec.IntraEvictions() != 0 {
			t.Fatalf("stackRecorded evicted on oversized/speculative: %d", cRec.IntraEvictions())
		}
		// New 2-row path evicts r/p1.go while preserving 0-row r/neg.go.
		_ = cRec.stackRecordedEdgesAt([]string{"r/p3.go"}, true, func([]string) []*Edge {
			return []*Edge{mkEdge("g", "h", "r/p3.go", 4), mkEdge("g", "i", "r/p3.go", 4)}
		})
		if cRec.stackRecordedLen != 4 || cRec.IntraEvictions() != 1 {
			t.Fatalf("stackRecorded row eviction mismatch: len=%d intra=%d", cRec.stackRecordedLen, cRec.IntraEvictions())
		}
		_ = cRec.stackRecordedEdgesAt([]string{"r/neg.go", "r/p3.go"}, true, func(missing []string) []*Edge {
			t.Fatalf("stackRecorded missed expected entries: %v", missing)
			return nil
		})
		cRec.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after cRec.Detach: %d", budget.Used())
		}

		// (d) stackBaseScoped row-cap eviction (4 rows) + 0-row empty scope preservation.
		cSc := NewBaseProjectionCacheWithBudget(512<<10, budget, nil)
		dwSc := NewDeltaWriter(New(), nil)
		dwSc.SetBaseProjectionCache(cSc)
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/empty.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow { return nil })
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/s1.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: mkEdge("a", "b", "r/s1.go", 4)}, {Edge: mkEdge("a", "c", "r/s1.go", 4)}}
		})
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/s2.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: mkEdge("d", "e", "r/s2.go", 4)}, {Edge: mkEdge("d", "f", "r/s2.go", 4)}}
		})
		// Oversized & allowEvict=false must not evict.
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/huge.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return make([]ScopedEdgeRow, 5)
		})
		dwSc.SetSpeculativeCacheFill(true)
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/spec.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: mkEdge("x", "y", "r/spec.go", 1)}, {Edge: mkEdge("x", "z", "r/spec.go", 1)}}
		})
		dwSc.SetSpeculativeCacheFill(false)
		if cSc.IntraEvictions() != 0 {
			t.Fatalf("stackBaseScoped evicted on oversized/speculative: %d", cSc.IntraEvictions())
		}
		// New 2-row scope evicts r/s1.go while preserving 0-row r/empty.go.
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/s3.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			return []ScopedEdgeRow{{Edge: mkEdge("m", "n", "r/s3.go", 4)}, {Edge: mkEdge("m", "o", "r/s3.go", 4)}}
		})
		if cSc.stackBaseScopedLen != 4 || cSc.IntraEvictions() != 1 {
			t.Fatalf("stackBaseScoped row eviction mismatch: len=%d intra=%d", cSc.stackBaseScopedLen, cSc.IntraEvictions())
		}
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/empty.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			t.Fatal("0-row negative scope r/empty.go was evicted")
			return nil
		})
		dwSc.stackBaseScopedEdges([]string{"r"}, []string{"r/s3.go"}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
			t.Fatal("new scope r/s3.go missed cache")
			return nil
		})
		cSc.Detach()
		if budget.Used() != 0 {
			t.Fatalf("budget leak after cSc.Detach: %d", budget.Used())
		}
	})

	t.Run("ConcurrentEvictAndDetachRace", func(t *testing.T) {
		const tightLimit = 16 << 10
		budget := NewProjectionCacheBudget(tightLimit)

		var active atomic.Pointer[BaseProjectionCache]
		initial := NewBaseProjectionCacheWithBudget(tightLimit/2, budget, nil)
		active.Store(initial)

		var createdMu sync.Mutex
		created := []*BaseProjectionCache{initial}

		var stop atomic.Bool
		var wg sync.WaitGroup

		// Coordinator goroutine rotates caches, detaches old caches, and toggles SetLimit(0)/SetLimit(tightLimit).
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				if i%3 == 0 {
					budget.SetLimit(0)
				} else {
					budget.SetLimit(tightLimit)
				}
				next := NewBaseProjectionCacheWithBudget(tightLimit/2, budget, nil)
				createdMu.Lock()
				created = append(created, next)
				createdMu.Unlock()
				prev := active.Swap(next)
				if prev != nil {
					prev.Detach()
				}
			}
			budget.SetLimit(tightLimit)
			stop.Store(true)
		}()

		// 8 worker goroutines read/write across edge & non-edge maps concurrently.
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for iter := 0; iter < 150 || !stop.Load(); iter++ {
					if iter > 600 {
						break
					}
					c := active.Load()
					if c == nil {
						continue
					}
					dw := NewDeltaWriter(New(), nil)
					dw.SetBaseProjectionCache(c)
					k := fmt.Sprintf("w%d/k%d", worker, iter%16)
					dw.stackBaseAdjacency([]string{k}, iter%2 == 1, func(missing []string) map[string][]*Edge {
						m := make(map[string][]*Edge, len(missing))
						for _, id := range missing {
							m[id] = []*Edge{mkEdge(id, "r/t.go::T", "r/a.go", 64)}
						}
						return m
					})
					_ = c.stackRecordedEdgesAt([]string{k}, true, func(missing []string) []*Edge {
						var out []*Edge
						for _, p := range missing {
							out = append(out, mkEdge(p+"::F", "r/t.go::T", p, 64))
						}
						return out
					})
					_, _ = dw.stackBaseScopedEdges([]string{"r"}, []string{k}, []EdgeKind{EdgeCalls}, func() []ScopedEdgeRow {
						return []ScopedEdgeRow{{Edge: mkEdge(k+"::S", "r/t.go::T", k, 32)}}
					})
					_ = c.stackNames("r\x00go", []string{k}, true, func(missing []string) map[string][]*Node {
						m := make(map[string][]*Node, len(missing))
						for _, name := range missing {
							m[name] = []*Node{{ID: name, Name: name, QualName: strings.Repeat("q", 64)}}
						}
						return m
					})
					_ = c.stackFileNodesByPath([]string{k}, true, func(missing []string) map[string][]*Node {
						m := make(map[string][]*Node, len(missing))
						for _, p := range missing {
							m[p] = []*Node{{ID: p + "::N", Name: "N", FilePath: p}}
						}
						return m
					})
					_, _ = c.peekFileNodesByPath([]string{k})
					_ = c.stackPlacements([]string{k}, true, func(missing []string) map[string]NodePlacement {
						m := make(map[string]NodePlacement, len(missing))
						for _, id := range missing {
							m[id] = NodePlacement{Kind: KindFunction, FilePath: id, RepoPrefix: "r"}
						}
						return m
					})
					_ = c.stackInIdentities([]string{k}, true, func(missing []string) map[string][]EdgeIdentity {
						m := make(map[string][]EdgeIdentity, len(missing))
						for _, id := range missing {
							m[id] = []EdgeIdentity{{From: "r/c.go::C", To: id, Kind: EdgeCalls}}
						}
						return m
					})
					if u := budget.Used(); u < 0 || u > tightLimit {
						t.Errorf("budget.Used()=%d out of [0, %d]", u, tightLimit)
					}
				}
			}(w)
		}

		wg.Wait()
		budget.SetLimit(tightLimit)
		createdMu.Lock()
		for _, c := range created {
			c.Detach()
		}
		createdMu.Unlock()
		if budget.Used() != 0 {
			t.Fatalf("budget.Used()=%d after detaching all caches, want 0", budget.Used())
		}
	})
}
