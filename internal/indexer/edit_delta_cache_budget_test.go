package indexer

import (
	"context"
	"fmt"
	"iter"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

func TestParseEditDeltaKeyMeta(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	storeToken := fmt.Sprintf("%p", new(int))

	t.Run("CanonicalKeys", func(t *testing.T) {
		cases := []struct {
			name     string
			key      string
			wantBase string
			wantGens []editDeltaGenEpoch
		}{
			{
				name:     "base key",
				key:      storeToken + "\x00*\x00\x00\x0010\x0020",
				wantBase: storeToken + "\x00*\x00\x00\x0010\x0020",
				wantGens: []editDeltaGenEpoch{{gen: 10, epoch: 0}, {gen: 20, epoch: 0}},
			},
			{
				name:     "registry key with ws/proj",
				key:      storeToken + "\x00repo\x00ws1\x00proj1\x0010\x0020\x0030",
				wantBase: storeToken + "\x00*\x00\x00\x0010\x0020\x0030",
				wantGens: []editDeltaGenEpoch{{gen: 10}, {gen: 20}, {gen: 30}},
			},
			{
				name:     "empty ws and proj with epochs",
				key:      storeToken + "\x00repo\x00\x00\x0010.2\x0025.7",
				wantBase: storeToken + "\x00*\x00\x00\x0010.2\x0025.7",
				wantGens: []editDeltaGenEpoch{{gen: 10, epoch: 2}, {gen: 25, epoch: 7}},
			},
			{
				name:     "dirty chain mixed epochs",
				key:      storeToken + "\x00repo\x00\x00\x001\x002.1\x003",
				wantBase: storeToken + "\x00*\x00\x00\x001\x002.1\x003",
				wantGens: []editDeltaGenEpoch{{gen: 1}, {gen: 2, epoch: 1}, {gen: 3}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				meta := parseEditDeltaKeyMeta(tc.key)
				if !meta.ok || meta.storeToken != storeToken || !reflect.DeepEqual(meta.gens, tc.wantGens) {
					t.Fatalf("parseEditDeltaKeyMeta(%q) = %+v, want token=%s gens=%+v", tc.key, meta, storeToken, tc.wantGens)
				}
				if got := editDeltaBaseKeyFromScopeKey(tc.key); got != tc.wantBase {
					t.Fatalf("editDeltaBaseKeyFromScopeKey(%q) = %q, want %q", tc.key, got, tc.wantBase)
				}
			})
		}
	})

	t.Run("RejectedNonCanonicalKeys", func(t *testing.T) {
		bad := []string{
			"",
			"key",
			"referrers",
			"\x00*\x00\x00\x0010",                         // empty store token
			storeToken + "\x00repo\x00\x00",               // < 5 parts
			storeToken + "\x00repo\x00\x00\x000",          // gen <= 0
			storeToken + "\x00repo\x00\x00\x00-5",         // negative gen
			storeToken + "\x00repo\x00\x00\x0010.0",       // epoch == 0
			storeToken + "\x00repo\x00\x00\x0010.",        // trailing dot
			storeToken + "\x00repo\x00\x00\x0010.1.2",     // extra dot
			storeToken + "\x00repo\x00\x00\x0010\x00a.go", // decorated with trailing path
			storeToken + "\x00repo\x00\x00\x00+10",        // non-canonical sign
		}
		for _, k := range bad {
			if meta := parseEditDeltaKeyMeta(k); meta.ok {
				t.Fatalf("expected parseEditDeltaKeyMeta(%q) ok=false, got %+v", k, meta)
			}
			if got := editDeltaBaseKeyFromScopeKey(k); got != "" {
				t.Fatalf("expected editDeltaBaseKeyFromScopeKey(%q) == \"\", got %q", k, got)
			}
		}
	})
}

func TestEditDeltaCacheBudgetEnvParsing(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	if editDeltaCacheDefaultMaxBytes != 512<<20 {
		t.Fatalf("editDeltaCacheDefaultMaxBytes = %d, want %d", editDeltaCacheDefaultMaxBytes, int64(512<<20))
	}
	if got := perStackMaxBytes(editDeltaCacheDefaultMaxBytes); got != 256<<20 {
		t.Fatalf("perStackMaxBytes(editDeltaCacheDefaultMaxBytes) = %d, want %d", got, int64(256<<20))
	}

	cases := []struct {
		raw  string
		want int64
	}{
		{"", editDeltaCacheDefaultMaxBytes},
		{"   ", editDeltaCacheDefaultMaxBytes},
		{"not-a-number", editDeltaCacheDefaultMaxBytes},
		{"128", 128 << 20},
		{" 512 ", 512 << 20},
		{"0", 0},
		{"-1", 0},
		{"-999", 0},
		{strconv.FormatInt((math.MaxInt64>>20)+1, 10), math.MaxInt64},
		{"99999999999999999999999", math.MaxInt64},
		{"-99999999999999999999999", 0},
	}
	for _, tc := range cases {
		t.Setenv("GORTEX_EDIT_DELTA_CACHE_MAX_MB", tc.raw)
		if got := resolveEditDeltaCacheMaxBytes(); got != tc.want {
			t.Fatalf("resolveEditDeltaCacheMaxBytes(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

// recordedGraph wraps *graph.Graph with graph.RecordedEdgeReader so unit tests
// exercise editDeltaBelowRowsSource end to end.
type recordedGraph struct {
	*graph.Graph
}

func (r recordedGraph) RecordedEdgesAt(paths []string) []*graph.Edge {
	want := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		want[p] = struct{}{}
	}
	var out []*graph.Edge
	for _, e := range r.AllEdges() {
		if e == nil {
			continue
		}
		if _, ok := want[e.FilePath]; ok {
			out = append(out, e)
		}
	}
	return out
}

func TestEditDeltaCacheBudgetEvictsLRUStackWhole(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	makeKey := func(store any, gen int64) string {
		k, ok := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{gen}}, store)
		if !ok {
			t.Fatal("failed building base key")
		}
		return k
	}
	makeScopeKey := func(store any, repo string, gen int64) string {
		k, ok := editDeltaContractCacheKey(commitLayerBase{stack: []int64{gen}}, store, repo, "ws", "proj")
		if !ok {
			t.Fatal("failed building scope key")
		}
		return k
	}

	t.Run("WholeStackLRUEvictionAndMultiVictim", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(6400)
		defer restore()

		st := new(int)
		k1, k2, k3 := makeKey(st, 1), makeKey(st, 2), makeKey(st, 3)

		// Build a small graph to populate all sub-caches of a stack.
		makeStackData := func(key string, payloadLen int) {
			g := graph.New()
			pad := strings.Repeat("x", payloadLen)
			id := "r/a.go::F"
			g.AddBatch([]*graph.Node{
				{ID: "r/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
				{ID: id, Kind: graph.KindFunction, Name: "F", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
			}, []*graph.Edge{
				{From: id, To: "r/b.go::G", Kind: graph.EdgeCalls, FilePath: "r/a.go", Line: 1, Context: pad},
			})
			c := editDeltaBaseCache(key)
			dw := graph.NewDeltaWriter(g, nil)
			dw.SetBaseProjectionCache(c)
			// Populate base cache + provides + deps + belowRows + paramIndex + priorViews.
			_ = dw.NodePlacementsByIDs([]string{id})
			storeEditDeltaProvides(key, []providesRow{{edge: &graph.Edge{From: id, To: "p", Kind: graph.EdgeProvides, Context: pad}, repo: "r", file: "r/a.go"}})
			storeEditDeltaDeps(key, "r", []graph.RepoNodeIdentity{{ID: "dep::" + pad[:min(16, len(pad))], RepoPrefix: "r"}})
			editDeltaPriorEdges(dw, key)([]string{id})
			if _, _, ok := (editDeltaBelowRowsSource{key: key, base: recordedGraph{g}}).BelowFileRows("r/a.go"); !ok {
				t.Fatalf("BelowFileRows failed for %s", key)
			}
			newEditDeltaParamIndex(key, nil).index(g, map[string]struct{}{"r/b.go::G": {}})
		}

		// Populate stack #1 and stack #2 (fit within 6400 bytes).
		makeStackData(k1, 100)
		makeStackData(k2, 100)
		if _, ok := cachedEditDeltaProvides(k1); !ok {
			t.Fatal("stack #1 provides not cached")
		}
		if _, ok := cachedEditDeltaBelowRows(k1, "r/a.go"); !ok {
			t.Fatal("stack #1 belowRows not cached")
		}
		if _, ok := cachedEditDeltaProvides(k2); !ok {
			t.Fatal("stack #2 provides not cached")
		}
		if _, ok := cachedEditDeltaBelowRows(k2, "r/a.go"); !ok {
			t.Fatal("stack #2 belowRows not cached")
		}

		// Touch stack #1 so stack #2 becomes LRU.
		_ = editDeltaBaseCache(k1)

		// Grow stack #3 enough to force eviction of LRU stack #2 whole.
		storeEditDeltaProvides(k3, []providesRow{
			{edge: &graph.Edge{From: "f", To: "t", Kind: graph.EdgeProvides, Context: strings.Repeat("z", 2200)}, repo: "r", file: "r/a.go"},
		})

		if editDeltaBudget.Used() > editDeltaBudget.Limit() {
			t.Fatalf("budget exceeded: used=%d limit=%d", editDeltaBudget.Used(), editDeltaBudget.Limit())
		}
		if _, ok := cachedEditDeltaProvides(k2); ok {
			t.Fatal("LRU stack #2 was not evicted")
		}
		if _, ok := cachedEditDeltaDeps(k2, "r"); ok {
			t.Fatal("LRU stack #2 deps survived eviction")
		}
		if _, ok := cachedEditDeltaBelowRows(k2, "r/a.go"); ok {
			t.Fatal("LRU stack #2 belowRows survived eviction")
		}
		if len(cachedEditDeltaParamIndexSnapshot(k2)) != 0 {
			t.Fatal("LRU stack #2 paramIndex survived eviction")
		}
		if _, ok := cachedEditDeltaProvides(k1); !ok {
			t.Fatal("MRU stack #1 should have survived")
		}

		// Multi-victim eviction: store a large entry on k4 requiring both k1 and k3 to be evicted.
		k4 := makeKey(st, 4)
		storeEditDeltaProvides(k4, []providesRow{
			{edge: &graph.Edge{From: "f", To: "t", Kind: graph.EdgeProvides, Context: strings.Repeat("m", 4800)}, repo: "r", file: "r/a.go"},
		})
		if _, ok := cachedEditDeltaProvides(k4); !ok {
			t.Fatal("multi-victim eviction failed to admit k4")
		}
		if editDeltaBudget.Used() > editDeltaBudget.Limit() {
			t.Fatalf("used=%d > limit=%d after multi-victim eviction", editDeltaBudget.Used(), editDeltaBudget.Limit())
		}
	})

	t.Run("NoSelfEvictionForContractsAndGoInventory", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(2048)
		defer restore()

		st := new(int)
		base1 := makeKey(st, 11)
		base2 := makeKey(st, 12)
		reg1 := makeScopeKey(st, "repo", 11)
		inv1, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{11}}, st, "repo", "", "")

		c1 := editDeltaBaseCache(base1)
		c2 := editDeltaBaseCache(base2)
		// Fill base1 and base2 partially.
		storeEditDeltaProvides(base1, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: strings.Repeat("a", 400)}, repo: "repo", file: "repo/a.go"}})
		storeEditDeltaProvides(base2, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: strings.Repeat("b", 400)}, repo: "repo", file: "repo/a.go"}})
		// Touch base2 so base1 is actually older than base2 — proving keepBaseKey protects base1!
		_ = editDeltaBaseCache(base2)

		// Store contract registry for stack 11 passing keepBaseKey=base1; must evict base2, NEVER base1.
		storeEditDeltaContractRegistryFor(reg1, base1, []contracts.Contract{
			{ID: "c1", SymbolID: strings.Repeat("s", 500), RepoPrefix: "repo"},
		}, true)
		if c1.Detached() {
			t.Fatal("storeEditDeltaContractRegistryFor self-evicted active stack base1")
		}
		if !c2.Detached() {
			t.Fatal("expected other stack base2 to be evicted instead of base1")
		}

		// Now reset reg1 and test Go inventory with both base1 and base3 alive;
		// base1 is older than base3 so keepBaseKey must protect base1 and evict base3.
		resetEditDeltaContractCache()
		base3 := makeKey(st, 13)
		c3 := editDeltaBaseCache(base3)
		storeEditDeltaProvides(base3, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: strings.Repeat("c", 400)}, repo: "repo", file: "repo/a.go"}})
		if c1.Detached() {
			t.Fatal("precondition: base1 should still be attached before storeEditDeltaGoInventory")
		}
		_ = editDeltaBaseCache(base3) // make base1 older than base3
		storeEditDeltaGoInventory(inv1, []string{strings.Repeat("g", 500)})
		if c1.Detached() {
			t.Fatal("storeEditDeltaGoInventory self-evicted active stack base1")
		}
		if !c3.Detached() {
			t.Fatal("expected other stack base3 to be evicted for inv1")
		}
	})

	t.Run("OversizedPriorSubCapAndCountCapProtection", func(t *testing.T) {
		prevMax := editDeltaMaxStackEntries
		editDeltaMaxStackEntries = 8
		t.Cleanup(func() { editDeltaMaxStackEntries = prevMax })

		restore := setEditDeltaCacheMaxBytesForTest(4096)
		defer restore()

		st := new(int)
		// Populate 8 active stacks cleanly.
		for i := int64(1); i <= 8; i++ {
			k := makeKey(st, i)
			_ = editDeltaBaseCache(k)
			storeEditDeltaDeps(k, "r", []graph.RepoNodeIdentity{{ID: "dep::x", RepoPrefix: "r"}})
		}
		if stats := EditDeltaCacheStats(); stats.Stacks != 8 {
			t.Fatalf("want 8 active stacks, got %d", stats.Stacks)
		}

		// Oversized 9th-stack writes to EVERY sub-cache must leave all 8 stacks intact,
		// zero delta in Evictions, and zero shell entries.
		k9 := makeKey(st, 9)
		hugePad := strings.Repeat("H", 5000)
		g9 := graph.New()
		g9.AddBatch([]*graph.Node{
			{ID: "r/big.go", Kind: graph.KindFile, Name: "big.go", FilePath: "r/big.go", RepoPrefix: "r", Language: "go"},
			{ID: "r/big.go::Big", Kind: graph.KindFunction, Name: "Big", FilePath: "r/big.go", RepoPrefix: "r", Language: "go", QualName: hugePad},
		}, []*graph.Edge{
			{From: "r/big.go::Big", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/big.go", Line: 1, Context: hugePad},
			{From: "r/big.go::Big#param:p", To: "r/big.go::Big", Kind: graph.EdgeParamOf, FilePath: "r/big.go", Line: 1},
		})
		g9.AddNode(&graph.Node{ID: "r/big.go::Big#param:" + hugePad, Kind: graph.KindParam, Name: "p", FilePath: "r/big.go", Language: "go", Meta: map[string]any{"position": 0}})
		dw9 := graph.NewDeltaWriter(g9, nil)

		evictBefore := EditDeltaCacheStats().Evictions
		editDeltaPriorEdges(dw9, k9)([]string{"r/big.go::Big"})
		if _, _, ok := (editDeltaBelowRowsSource{key: k9, base: recordedGraph{g9}}).BelowFileRows("r/big.go"); !ok {
			t.Fatal("oversized BelowFileRows returned ok=false")
		}
		storeEditDeltaProvides(k9, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: hugePad}, repo: "r", file: "r/big.go"}})
		storeEditDeltaDeps(k9, "r", []graph.RepoNodeIdentity{{ID: "dep::" + hugePad, RepoPrefix: "r"}})
		newEditDeltaParamIndex(k9, nil).index(g9, map[string]struct{}{"r/big.go::Big": {}})

		afterStats := EditDeltaCacheStats()
		if afterStats.Stacks != 8 || afterStats.Evictions != evictBefore {
			t.Fatalf("oversized 9th-stack writes disturbed active stacks: stacks=%d evictions=%d->%d",
				afterStats.Stacks, evictBefore, afterStats.Evictions)
		}
		editDeltaStackReg.mu.Lock()
		_, hasK9 := editDeltaStackReg.byKey[k9]
		editDeltaStackReg.mu.Unlock()
		if hasK9 {
			t.Fatal("oversized 9th-stack write inserted shell entry")
		}

		// Nearly-full priorViews sub-cap under a full global budget must not evict active stacks.
		restore2 := setEditDeltaCacheMaxBytesForTest(4096) // perStack=2048, priorMax=512
		defer restore2()
		ka, kb := makeKey(st, 21), makeKey(st, 22)
		ga := graph.New()
		ga.AddBatch([]*graph.Node{
			{ID: "r/a.go::A1", Kind: graph.KindFunction, Name: "A1", FilePath: "r/a.go"},
			{ID: "r/a.go::A2", Kind: graph.KindFunction, Name: "A2", FilePath: "r/a.go"},
		}, []*graph.Edge{
			{From: "r/a.go::A1", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/a.go", Context: strings.Repeat("a", 80)},
			{From: "r/a.go::A2", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/a.go", Context: strings.Repeat("b", 120)},
		})
		dwa := graph.NewDeltaWriter(ga, nil)
		// Admit A1 into priorViews (~410 bytes, leaving ~100 bytes < A2's ~450 bytes, both <= priorMax=512).
		editDeltaPriorEdges(dwa, ka)([]string{"r/a.go::A1"})
		// Put an active stack kb occupying the rest of global budget so global budget is full.
		storeEditDeltaProvides(kb, []providesRow{{edge: &graph.Edge{From: "x", To: "y", Context: strings.Repeat("q", 3000)}, repo: "r", file: "r/b.go"}})
		evBefore := EditDeltaCacheStats().Evictions
		intraBefore := EditDeltaCacheStats().IntraEvictions
		editDeltaPriorEdges(dwa, ka)([]string{"r/a.go::A2"})
		if EditDeltaCacheStats().Evictions != evBefore {
			t.Fatalf("nearly-full priorViews falsely evicted active stack kb: evictions %d->%d", evBefore, EditDeltaCacheStats().Evictions)
		}
		if _, ok := cachedEditDeltaProvides(kb); !ok {
			t.Fatal("active stack kb was wiped by priorViews sub-cap refusal")
		}
		if EditDeltaCacheStats().IntraEvictions <= intraBefore {
			t.Fatalf("expected intra-stack eviction for priorViews A2 admission: intraEvictions %d->%d",
				intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
		loadsBefore := priorViewLoads.Load()
		editDeltaPriorEdges(dwa, ka)([]string{"r/a.go::A2"})
		if priorViewLoads.Load() != loadsBefore {
			t.Fatalf("A2 was not admitted into ka priorViews via intra-stack LRU eviction: loads %d->%d",
				loadsBefore, priorViewLoads.Load())
		}
	})

	t.Run("InPlaceReplacementShrinkAndConcurrentSameSize", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(2048)
		defer restore()

		st := new(int)
		k1 := makeScopeKey(st, "repo", 31)
		k2 := makeScopeKey(st, "repo", 32)
		storeEditDeltaContractRegistry(k1, []contracts.Contract{{ID: "1", SymbolID: strings.Repeat("a", 600), RepoPrefix: "repo"}})
		storeEditDeltaContractRegistry(k2, []contracts.Contract{{ID: "2", SymbolID: strings.Repeat("b", 600), RepoPrefix: "repo"}})
		// Fill remaining headroom so budget is essentially full.
		rem := editDeltaBudget.Remaining()
		if rem > 0 {
			editDeltaBudget.TryReserve(rem)
			defer editDeltaBudget.Release(rem)
		}
		evBefore := EditDeltaCacheStats().Evictions
		usedBefore := editDeltaBudget.Used()
		// Replace k1 with smaller payload on full budget: zero eviction, releases diff.
		storeEditDeltaContractRegistry(k1, []contracts.Contract{{ID: "1", SymbolID: "tiny", RepoPrefix: "repo"}})
		if EditDeltaCacheStats().Evictions != evBefore {
			t.Fatalf("shrinking replacement triggered eviction: %d->%d", evBefore, EditDeltaCacheStats().Evictions)
		}
		if editDeltaBudget.Used() >= usedBefore {
			t.Fatalf("shrinking replacement did not release bytes: %d -> %d", usedBefore, editDeltaBudget.Used())
		}
		if got, ok := keptEditDeltaContractRegistry(k1); !ok || len(got) != 1 || got[0].SymbolID != "tiny" {
			t.Fatalf("shrunk replacement not visible: ok=%t got=%+v", ok, got)
		}

		// Concurrent same-size duplicate writes must never lose the existing entry.
		var wg sync.WaitGroup
		sameList := []contracts.Contract{{ID: "2", SymbolID: strings.Repeat("b", 600), RepoPrefix: "repo"}}
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					storeEditDeltaContractRegistry(k2, sameList)
				}
			}()
		}
		wg.Wait()
		if _, ok := keptEditDeltaContractRegistry(k2); !ok {
			t.Fatal("concurrent same-size replacement lost existing entry")
		}
	})

	t.Run("Sub256MiBUniformHalfSplitAndEmptyNegativeAccountingAndFallbackEviction", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(64 << 10) // 64 KiB -> perStackMax = 32 KiB
		defer restore()

		st := new(int)
		k1, k2 := makeKey(st, 41), makeKey(st, 42)
		c1 := editDeltaBaseCache(k1)
		if c1.MaxBytes() != 32<<10 {
			t.Fatalf("perStackMaxBytes(64KiB) = %d, want 32KiB", c1.MaxBytes())
		}
		// Fill stack #1 BaseProjectionCache to its 32 KiB cap via NodePlacements.
		g := graph.New()
		ids := make([]string, 0, 300)
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("r/file%03d.go::Sym%03d", i, i)
			ids = append(ids, id)
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "Sym", FilePath: fmt.Sprintf("r/file%03d.go", i), RepoPrefix: "r"})
		}
		dw1 := graph.NewDeltaWriter(g, nil)
		dw1.SetBaseProjectionCache(c1)
		_ = dw1.NodePlacementsByIDs(ids)
		if c1.Bytes() > c1.MaxBytes() {
			t.Fatalf("c1 exceeded perStackMax: %d > %d", c1.Bytes(), c1.MaxBytes())
		}
		// Stack #2 and sibling caches fit in remaining 50% without evicting stack #1.
		c2 := editDeltaBaseCache(k2)
		dw2 := graph.NewDeltaWriter(g, nil)
		dw2.SetBaseProjectionCache(c2)
		_ = dw2.NodePlacementsByIDs(ids[:20])
		if c1.Detached() || c2.Detached() {
			t.Fatalf("2-worktree half-split caused ping-pong eviction: c1.Detached=%t c2.Detached=%t", c1.Detached(), c2.Detached())
		}

		// Empty/negative entries charge >= CacheMapEntryOverhead, hit on repeat, and are refused when full.
		restoreSmall := setEditDeltaCacheMaxBytesForTest(1024)
		ke := makeKey(st, 43)
		ge := graph.New()
		ge.AddNode(&graph.Node{ID: "r/e.go::None", Kind: graph.KindFunction, Name: "None", FilePath: "r/e.go", Language: "go"})
		dwe := graph.NewDeltaWriter(ge, nil)
		before := editDeltaBudget.Used()
		editDeltaPriorEdges(dwe, ke)([]string{"r/e.go::None"})
		afterPrior := editDeltaBudget.Used()
		if afterPrior-before < graph.CacheMapEntryOverhead {
			t.Fatalf("0-edge priorViews charged %d, want >= %d", afterPrior-before, graph.CacheMapEntryOverhead)
		}
		loadsBefore := priorViewLoads.Load()
		editDeltaPriorEdges(dwe, ke)([]string{"r/e.go::None"})
		if priorViewLoads.Load() != loadsBefore {
			t.Fatal("0-edge priorViews did not hit on repeat lookup")
		}
		pidx := newEditDeltaParamIndex(ke, nil)
		pidx.index(ge, map[string]struct{}{"r/e.go::None": {}})
		afterParam := editDeltaBudget.Used()
		if afterParam-afterPrior < graph.CacheMapEntryOverhead {
			t.Fatalf("0-param paramIndex charged %d, want >= %d", afterParam-afterPrior, graph.CacheMapEntryOverhead)
		}
		pidx2 := newEditDeltaParamIndex(ke, nil)
		pidx2.index(ge, map[string]struct{}{"r/e.go::None": {}})
		if pidx2.hits != 1 || pidx2.misses != 0 {
			t.Fatalf("0-param paramIndex repeat hits=%d misses=%d, want 1/0", pidx2.hits, pidx2.misses)
		}
		storeEditDeltaProvides(ke, nil)
		afterProv := editDeltaBudget.Used()
		if afterProv-afterParam < graph.CacheMapEntryOverhead {
			t.Fatalf("empty provides charged %d, want >= %d", afterProv-afterParam, graph.CacheMapEntryOverhead)
		}
		if _, ok := cachedEditDeltaProvides(ke); !ok {
			t.Fatal("empty provides did not hit")
		}
		storeEditDeltaDeps(ke, "r", nil)
		afterDeps := editDeltaBudget.Used()
		if afterDeps-afterProv < graph.CacheMapEntryOverhead {
			t.Fatalf("empty deps charged %d, want >= %d", afterDeps-afterProv, graph.CacheMapEntryOverhead)
		}
		if _, ok := cachedEditDeltaDeps(ke, "r"); !ok {
			t.Fatal("empty deps did not hit")
		}
		// Fill remaining budget completely and verify new empty negative entries are refused (using allowEvict=false).
		rem := editDeltaBudget.Remaining()
		editDeltaBudget.TryReserve(rem)
		storeEditDeltaDepsWithEvict(ke, "r2", nil, false)
		editDeltaBudget.Release(rem)
		if _, ok := cachedEditDeltaDeps(ke, "r2"); ok {
			t.Fatal("empty negative deps entry bypassed full budget")
		}
		restoreSmall()

		// Sibling contract/go-inventory fallback eviction prevents budget starvation.
		restoreSib := setEditDeltaCacheMaxBytesForTest(2048)
		defer restoreSib()
		cKey := makeScopeKey(st, "repo", 51)
		invKey, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{51}}, st, "repo", "", "")
		storeEditDeltaContractRegistry(cKey, []contracts.Contract{{ID: "c", SymbolID: strings.Repeat("x", 600), RepoPrefix: "repo"}})
		storeEditDeltaGoInventory(invKey, []string{strings.Repeat("y", 600)})
		kNew := makeKey(st, 52)
		storeEditDeltaProvides(kNew, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: strings.Repeat("z", 1200)}, repo: "repo", file: "repo/a.go"}})
		if _, ok := cachedEditDeltaProvides(kNew); !ok {
			t.Fatal("sibling fallback eviction failed to free headroom for kNew")
		}
		if editDeltaBudget.Used() > editDeltaBudget.Limit() {
			t.Fatalf("budget exceeded after sibling fallback eviction: %d > %d", editDeltaBudget.Used(), editDeltaBudget.Limit())
		}
	})

	t.Run("IndividualResetHelpersReleaseBytesAndPruneShells", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(1 << 20)
		defer restore()

		// 1. Synthetic-key sub-cache entries (entry.base == nil) are pruned completely on reset.
		g := graph.New()
		g.AddNode(&graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go"})
		dw := graph.NewDeltaWriter(g, nil)
		editDeltaPriorEdges(dw, "syn-prior")([]string{"r/a.go::A"})
		storeEditDeltaProvides("syn-prov", []providesRow{{edge: &graph.Edge{From: "a", To: "b"}, repo: "r", file: "r/a.go"}})
		storeEditDeltaDeps("syn-deps", "r", []graph.RepoNodeIdentity{{ID: "dep::x", RepoPrefix: "r"}})
		newEditDeltaParamIndex("syn-param", nil).index(g, map[string]struct{}{"r/a.go::A": {}})
		if _, _, ok := (editDeltaBelowRowsSource{key: "syn-below", base: recordedGraph{g}}).BelowFileRows("r/a.go"); !ok {
			t.Fatal("syn-below BelowFileRows returned ok=false")
		}
		storeEditDeltaContractRegistry("syn-contract", []contracts.Contract{{ID: "c1"}})
		storeEditDeltaGoInventory("syn-inv", []string{"r/a.go"})
		if editDeltaBudget.Used() == 0 || EditDeltaCacheStats().Stacks != 5 {
			t.Fatalf("precondition failed: used=%d stacks=%d", editDeltaBudget.Used(), EditDeltaCacheStats().Stacks)
		}

		// 2. Also attach an entry with entry.base != nil and verify individual sub-cache resets keep it attached.
		attachedKey := makeKey(new(int), 61)
		attachedBase := editDeltaBaseCache(attachedKey)
		storeEditDeltaProvides(attachedKey, []providesRow{{edge: &graph.Edge{From: "a", To: "b"}, repo: "r", file: "r/a.go"}})

		resetEditDeltaPriorViews()
		resetEditDeltaProvides()
		resetEditDeltaDeps()
		resetEditDeltaParamIndexes()
		resetEditDeltaBelowRows()
		resetEditDeltaContractCache()
		resetEditDeltaGoInventories()

		if attachedBase.Detached() {
			t.Fatal("individual sub-cache resets detached entry with base != nil")
		}
		if stats := EditDeltaCacheStats(); stats.Stacks != 1 || stats.UsedBytes != 0 {
			t.Fatalf("after individual resets: stacks=%d (want 1 attached) used=%d (want 0)", stats.Stacks, stats.UsedBytes)
		}
		resetAllEditDeltaStackCaches()
		if stats := EditDeltaCacheStats(); stats.Stacks != 0 || stats.UsedBytes != 0 {
			t.Fatalf("after resetAll: stacks=%d used=%d", stats.Stacks, stats.UsedBytes)
		}
	})
}

func TestEditDeltaCacheDisabledReturnsExactResults(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	runPair := func(budget int64) string {
		restore := setEditDeltaCacheMaxBytesForTest(budget)
		defer restore()

		f := newCoordinatorFixtureWithTree(t, chainOverlayTree())
		c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
		first := coordinatorReconcile(t, c)
		if first.CommitGenerationID <= 0 {
			t.Fatal("no commit generation")
		}
		// Edit a Go file to exercise full edit-delta pipeline (prior view, below rows,
		// provides, deps, go ownership, param index, layer adjacency, chain layers).
		target := filepath.Join(f.worktree, "core", "core.go")
		orig, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, append(orig, []byte("\nfunc AddedByDisabledTest() int { return 42 }\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		res := coordinatorReconcile(t, c)
		if res.DirtyGenerationID <= 0 {
			t.Fatal("first dirty edit failed")
		}
		// Second chained edit exercises dirty-chain overlay & ChainLayerRows.
		if err := os.WriteFile(target, append(orig, []byte("\nfunc AddedByDisabledTest() int { return 43 }\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		res2 := coordinatorReconcile(t, c)
		if res2.DirtyGenerationID <= 0 {
			t.Fatal("second dirty edit failed")
		}
		view := chainMaterialize(t, f)
		defer view.Close()
		var lines []string
		for _, n := range view.Reader.AllNodes() {
			if n != nil {
				lines = append(lines, fmt.Sprintf("N %s %s %s", n.ID, n.Kind, n.FilePath))
			}
		}
		for _, e := range view.Reader.AllEdges() {
			if e != nil {
				lines = append(lines, fmt.Sprintf("E %s %s %s %s", e.From, e.To, e.Kind, e.FilePath))
			}
		}
		sort.Strings(lines)

		if budget == 0 {
			// Verify PrewarmEditDeltaStack returns false and prewarmEditDeltaStackOnce
			// exits immediately without spawning work or opening views.
			base := commitLayerBase{Reader: view.Reader, stack: []int64{first.CommitGenerationID}}
			if c.builder.PrewarmEditDeltaStack(context.Background(), openFixed(base), c.repoPrefix, c.workspaceID, c.projectID, []string{"core/core.go"}) {
				t.Fatal("PrewarmEditDeltaStack returned true when MAX_MB=0")
			}
			var keyOpens atomic.Int64
			editDeltaPrewarmKeyOpen = func() { keyOpens.Add(1) }
			t.Cleanup(func() { editDeltaPrewarmKeyOpen = nil })
			c.prewarmEditDeltaStackOnce(first.CommitGenerationID)
			time.Sleep(30 * time.Millisecond)
			if keyOpens.Load() != 0 {
				t.Fatalf("prewarmEditDeltaStackOnce spawned work under MAX_MB=0: opens=%d", keyOpens.Load())
			}

			// Verify zero retained bytes, stacks, and auxiliary caches under MAX_MB=0.
			stats := EditDeltaCacheStats()
			if stats.UsedBytes != 0 || stats.Stacks != 0 {
				t.Fatalf("MAX_MB=0 retained cache state: %+v", stats)
			}
			editDeltaGoOwnershipLookups.Lock()
			ownLen := len(editDeltaGoOwnershipLookups.entries)
			editDeltaGoOwnershipLookups.Unlock()
			editDeltaPriorFingerprints.Lock()
			fpLen := len(editDeltaPriorFingerprints.entries)
			editDeltaPriorFingerprints.Unlock()
			editDeltaChainLayers.Lock()
			chainLen := len(editDeltaChainLayers.byStore)
			editDeltaChainLayers.Unlock()
			if ownLen != 0 || fpLen != 0 || chainLen != 0 {
				t.Fatalf("MAX_MB=0 retained auxiliary caches: own=%d fp=%d chain=%d", ownLen, fpLen, chainLen)
			}
		}
		return strings.Join(lines, "\n")
	}

	cachedOut := runPair(editDeltaCacheDefaultMaxBytes)
	disabledOut := runPair(0)
	if cachedOut != disabledOut {
		t.Fatalf("MAX_MB=0 graph output differed from cached output")
	}
}

func TestEditDeltaCacheEvictsOnRetirementEpochBumpAndClose(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	ctx := context.Background()
	openTempStore := func(name string) *store_sqlite.Store {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}

	seedPublishedGen := func(s *store_sqlite.Store, graphID string) int64 {
		return seedEditDeltaPublishedGen(t, s, graphID)
	}

	s1 := openTempStore("s1")
	s2 := openTempStore("s2")
	g1 := seedPublishedGen(s1, "graph-1")
	gOther := seedPublishedGen(s1, "graph-other")
	g2 := seedPublishedGen(s2, "graph-2")

	populateStack := func(s *store_sqlite.Store, gen int64) (baseKey, regKey, invKey, fpKey, ownStackKey, prewarmMarker string, baseCache *graph.BaseProjectionCache) {
		layer := commitLayerBase{stack: []int64{gen}}
		baseKey, _ = editDeltaBaseCacheKey(layer, s)
		regKey, _ = editDeltaRegistryKey(layer, s, "r", "ws", "proj")
		invKey, _ = editDeltaContractCacheKey(layer, s, "r", "", "")
		baseCache = editDeltaBaseCache(baseKey)
		g := graph.New()
		g.AddNode(&graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
		dw := graph.NewDeltaWriter(g, nil)
		dw.SetBaseProjectionCache(baseCache)
		_ = dw.NodePlacementsByIDs([]string{"r/a.go::A"})
		editDeltaPriorEdges(dw, baseKey)([]string{"r/a.go::A"})
		if _, _, ok := (editDeltaBelowRowsSource{key: baseKey, base: recordedGraph{g}}).BelowFileRows("r/a.go"); !ok {
			t.Fatal("populateStack BelowFileRows returned ok=false")
		}
		storeEditDeltaProvides(baseKey, []providesRow{{edge: &graph.Edge{From: "r/a.go::A", To: "p"}, repo: "r", file: "r/a.go"}})
		storeEditDeltaDeps(baseKey, "r", []graph.RepoNodeIdentity{{ID: "dep::x", RepoPrefix: "r"}})
		newEditDeltaParamIndex(baseKey, nil).index(g, map[string]struct{}{"r/a.go::A": {}})
		storeEditDeltaContractRegistry(regKey, []contracts.Contract{{ID: "c1", RepoPrefix: "r"}})
		storeEditDeltaGoInventory(invKey, []string{"r/a.go"})
		ownStackKey = goOwnershipLookupKey("stack\x00"+invKey, "/root", []string{"r/a.go"})
		storeEditDeltaGoOwnershipWithMeta(ownStackKey, parseEditDeltaKeyMeta(invKey), map[string]resolver.GoPackageOwnershipLookup{})
		fpKey = invKey + "\x00a.go"
		storePriorFingerprintsWithStack(fpKey, invKey, priorFingerprints{})
		prewarmMarker = fmt.Sprintf("wt\x00%d\x00%s", gen, baseKey)
		editDeltaPrewarmed.Store(prewarmMarker, parseEditDeltaKeyMeta(baseKey))
		// Populate ChainLayerRows for this store and generation at current epoch.
		keeper := editDeltaChainLayerRowsFor(s)
		ov := graph.NewOverlayLayer()
		ov.AddNode("r/a.go", &graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go"})
		dwChain := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(graph.New(), &chainGenLayer{OverlayLayer: ov, gen: gen}), nil)
		dwChain.SetBaseProjectionCache(graph.NewBaseProjectionCache())
		dwChain.SetChainGenerations([]int64{gen}, []uint64{s.GenerationCorrectionEpoch(gen)})
		dwChain.SetChainLayerRows(keeper)
		// A covered path is composed through the chain layer's kept rows;
		// GetFileNodesByPaths would read it from the view and keep nothing.
		_ = dwChain.ChainFileNodesAt("r/a.go", nil)
		if !keeper.Holds(gen, s.GenerationCorrectionEpoch(gen)) {
			t.Fatalf("populateStack did not populate ChainLayerRows for gen %d", gen)
		}
		return
	}

	// Also insert a commit-keyed ownership lookup (zero meta) that must survive retirement.
	commitOwnKey := goOwnershipLookupKey("commit\x00deadbeef", "/root", []string{"r/a.go"})
	storeEditDeltaGoOwnership(commitOwnKey, map[string]resolver.GoPackageOwnershipLookup{})

	b1, r1, i1, fp1, own1, pw1, bc1 := populateStack(s1, g1)
	_, rOther, _, _, _, _, bcOther := populateStack(s1, gOther)
	_, r2, _, _, _, _, bc2 := populateStack(s2, g2)

	// 1. Retiring g1 via store.RetirePayloadGeneration evicts every cache entry for g1
	// while leaving gOther, s2/g2, and commit-keyed ownership lookup intact.
	invBefore := EditDeltaCacheStats().Invalidations
	if err := s1.RetirePayloadGeneration(ctx, g1, nil); err != nil {
		t.Fatalf("RetirePayloadGeneration: %v", err)
	}
	if EditDeltaCacheStats().Invalidations <= invBefore {
		t.Fatal("Invalidations counter did not advance")
	}
	if !bc1.Detached() {
		t.Fatal("g1 BaseProjectionCache was not detached on retirement")
	}
	if _, ok := cachedEditDeltaProvides(b1); ok {
		t.Fatal("g1 provides survived retirement")
	}
	if _, ok := cachedEditDeltaDeps(b1, "r"); ok {
		t.Fatal("g1 deps survived retirement")
	}
	if _, ok := cachedEditDeltaBelowRows(b1, "r/a.go"); ok {
		t.Fatal("g1 belowRows survived retirement")
	}
	if len(cachedEditDeltaParamIndexSnapshot(b1)) != 0 {
		t.Fatal("g1 paramIndex survived retirement")
	}
	if _, ok := keptEditDeltaContractRegistry(r1); ok {
		t.Fatal("g1 contractCache survived retirement")
	}
	if _, ok := cachedEditDeltaGoInventory(i1); ok {
		t.Fatal("g1 goInventory survived retirement")
	}
	if _, ok := cachedEditDeltaGoOwnership(own1); ok {
		t.Fatal("g1 stack-keyed goOwnershipLookup survived retirement")
	}
	if _, ok := cachedPriorFingerprints(fp1); ok {
		t.Fatal("g1 priorFingerprints survived retirement")
	}
	if _, ok := editDeltaPrewarmed.Load(pw1); ok {
		t.Fatal("g1 editDeltaPrewarmed marker survived retirement")
	}
	if editDeltaChainLayerRowsFor(s1).Holds(g1, 0) {
		t.Fatal("g1 ChainLayerRows survived retirement")
	}
	if !editDeltaChainLayerRowsFor(s1).Holds(gOther, 0) {
		t.Fatal("retiring g1 evicted gOther's ChainLayerRows")
	}
	// Unrelated entries must survive.
	if bcOther.Detached() || bc2.Detached() {
		t.Fatal("unrelated generations were evicted")
	}
	if _, ok := keptEditDeltaContractRegistry(rOther); !ok {
		t.Fatal("unrelated gOther contractCache was evicted")
	}
	if _, ok := keptEditDeltaContractRegistry(r2); !ok {
		t.Fatal("unrelated s2 contractCache was evicted")
	}
	if _, ok := cachedEditDeltaGoOwnership(commitOwnKey); !ok {
		t.Fatal("commit-keyed goOwnershipLookup was wrongly evicted")
	}

	// 2. Materializer.ForgetGeneration path (via forgetEditDeltaStacksForGeneration)
	// also evicts everything for a generation.
	bOther, _, _, _, _, _, _ := populateStack(s1, gOther)
	forgetEditDeltaChainLayer(s1, gOther)
	forgetEditDeltaStacksForGeneration(s1, gOther)
	if _, ok := cachedEditDeltaProvides(bOther); ok {
		t.Fatal("forgetEditDeltaStacksForGeneration did not evict gOther")
	}
	if editDeltaChainLayerRowsFor(s1).Holds(gOther, 0) {
		t.Fatal("forgetting gOther left its ChainLayerRows kept")
	}

	// 3. Advancing a generation's correction epoch evicts only stacks at < NewEpoch,
	// leaving newer-epoch stacks intact.
	gEpoch := seedPublishedGen(s1, "graph-epoch")
	bEp0, rEp0, _, _, _, _, bcEp0 := populateStack(s1, gEpoch)
	// Seed a synthetic newer-epoch entry (epoch 2) that must survive advance to epoch 1.
	ep2Key := fmt.Sprintf("%p\x00*\x00\x00\x00%d.2", s1.CoreIdentity(), gEpoch)
	bcEp2 := editDeltaBaseCache(ep2Key)
	storeEditDeltaProvides(ep2Key, []providesRow{{edge: &graph.Edge{From: "x", To: "y"}, repo: "r", file: "r/a.go"}})

	corr, err := s1.BeginDerivedCorrection(ctx, store_sqlite.DerivedCorrectionRequest{
		GenerationID: gEpoch, Pass: "capability", FromVersion: 1, ToVersion: 2,
		EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := corr.ReplaceSourceEdges(ctx, []string{"r/a.go::A"}, []*graph.Edge{
		{From: "r/a.go::A", To: "r/a.go::F", Kind: graph.EdgeAccessesField, FilePath: "r/a.go", Line: 9},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := corr.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if !bcEp0.Detached() {
		t.Fatal("old-epoch BaseProjectionCache was not detached")
	}
	if _, ok := cachedEditDeltaProvides(bEp0); ok {
		t.Fatal("old-epoch provides survived epoch advance")
	}
	if _, ok := keptEditDeltaContractRegistry(rEp0); ok {
		t.Fatal("old-epoch contractCache survived epoch advance")
	}
	if editDeltaChainLayerRowsFor(s1).Holds(gEpoch, 0) {
		t.Fatal("old-epoch ChainLayerRows survived epoch advance")
	}
	if bcEp2.Detached() {
		t.Fatal("newer-epoch BaseProjectionCache was wrongly evicted")
	}
	if _, ok := cachedEditDeltaProvides(ep2Key); !ok {
		t.Fatal("newer-epoch provides was wrongly evicted")
	}

	// 4. Closing stores evicts all entries for each store and deletes its ChainLayerRows keeper,
	// returning editDeltaBudget.Used() to 0.
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	if !bcEp2.Detached() {
		t.Fatal("s1.Close() did not detach remaining s1 cache")
	}
	editDeltaChainLayers.Lock()
	_, s1StillHasKeeper := editDeltaChainLayers.byStore[s1.CoreIdentity()]
	editDeltaChainLayers.Unlock()
	if s1StillHasKeeper {
		t.Fatal("s1.Close() leaked editDeltaChainLayers keeper")
	}
	if bc2.Detached() {
		t.Fatal("s1.Close() wrongly detached s2 cache")
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	if !bc2.Detached() {
		t.Fatal("s2.Close() did not detach s2 cache")
	}
	if editDeltaBudget.Used() != 0 {
		t.Fatalf("after all stores closed, editDeltaBudget.Used()=%d, want 0", editDeltaBudget.Used())
	}
}

type chainGenLayer struct {
	*graph.OverlayLayer
	gen int64
}

func (l *chainGenLayer) GenerationID() int64 { return l.gen }

// seedEditDeltaPublishedGen publishes a dirty generation holding r/a.go with
// function A accessing field F, stamped at capability version 1.
func seedEditDeltaPublishedGen(t *testing.T, s *store_sqlite.Store, graphID string) int64 {
	t.Helper()
	ctx := context.Background()
	genID, h, err := s.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:         "dedicated_graph",
		GraphID:           graphID,
		LayerID:           "layer-" + graphID,
		CheckoutID:        "co-" + graphID,
		GenerationKind:    "dirty",
		TreeOID:           "tree-" + graphID,
		ConfigHash:        "cfg-1",
		ExtractorVersions: `{"go":"1"}`,
		ResolverVersion:   "r1",
		CreatedAt:         1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.AddBatch([]*graph.Node{
		{ID: "r/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a.go::F", Kind: graph.KindField, Name: "F", FilePath: "r/a.go", RepoPrefix: "r", Language: "go"},
	}, []*graph.Edge{
		{From: "r/a.go::A", To: "r/a.go::F", Kind: graph.EdgeAccessesField, FilePath: "r/a.go", Line: 5},
	})
	if err := h.WriteDerivationStamps(ctx, map[string]int{"capability": 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishPayloadGeneration(ctx, genID, 5000); err != nil {
		t.Fatal(err)
	}
	return genID
}

// advanceEditDeltaCorrectionEpoch runs a real derived-row correction on gen,
// moving its correction epoch forward by one.
func advanceEditDeltaCorrectionEpoch(t *testing.T, s *store_sqlite.Store, gen int64) {
	t.Helper()
	ctx := context.Background()
	corr, err := s.BeginDerivedCorrection(ctx, store_sqlite.DerivedCorrectionRequest{
		GenerationID: gen, Pass: "capability", FromVersion: 1, ToVersion: 2,
		EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := corr.ReplaceSourceEdges(ctx, []string{"r/a.go::A"}, []*graph.Edge{
		{From: "r/a.go::A", To: "r/a.go::F", Kind: graph.EdgeAccessesField, FilePath: "r/a.go", Line: 9},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := corr.Finish(ctx); err != nil {
		t.Fatal(err)
	}
}

// A store whose Close completed before its first keeper lookup gets no
// keeper, through the owning handle or one sharing its core, and a delta over
// its chain answers from the layer itself; a live store still gets one.
func TestEditDeltaChainLayerRowsForClosedStore(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	open := func(name string) *store_sqlite.Store {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	keeperRegistered := func(s *store_sqlite.Store) bool {
		editDeltaChainLayers.Lock()
		defer editDeltaChainLayers.Unlock()
		_, ok := editDeltaChainLayers.byStore[s.CoreIdentity()]
		return ok
	}

	live := open("live")
	if editDeltaChainLayerRowsFor(live) == nil || !keeperRegistered(live) {
		t.Fatal("fixture precondition: a live store got no keeper")
	}

	closed := open("closed")
	gen := seedEditDeltaPublishedGen(t, closed, "graph-closed")
	borrowed := closed.AtGeneration(gen)
	if borrowed == nil {
		t.Fatal("fixture precondition: no handle at the published generation")
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if keeper := editDeltaChainLayerRowsFor(closed); keeper != nil {
		t.Fatal("the first lookup after close created a keeper for the closed store")
	}
	if keeper := editDeltaChainLayerRowsFor(borrowed); keeper != nil {
		t.Fatal("a handle sharing the closed store's core got a keeper")
	}
	if keeperRegistered(closed) {
		t.Fatal("a keeper was registered for the closed store")
	}

	ov := graph.NewOverlayLayer()
	ov.AddNode("r/a.go", &graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
	dw := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(graph.New(), &chainGenLayer{OverlayLayer: ov, gen: gen}), nil)
	dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
	dw.SetChainGenerations([]int64{gen}, []uint64{0})
	dw.SetChainLayerRows(editDeltaChainLayerRowsFor(closed))
	found := false
	for _, n := range dw.ChainFileNodesAt("r/a.go", nil) {
		if n != nil && n.ID == "r/a.go::A" {
			found = true
		}
	}
	if !found {
		t.Fatal("a delta over a closed store's chain did not answer from the layer")
	}
	if keeperRegistered(closed) {
		t.Fatal("reading a closed store's chain registered a keeper")
	}
}

// blockingChainGenLayer is a chain layer whose row scan parks until release
// is closed; entered is closed when the scan starts.
type blockingChainGenLayer struct {
	chainGenLayer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *blockingChainGenLayer) Nodes() iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		l.once.Do(func() { close(l.entered) })
		<-l.release
		for n := range l.OverlayLayer.Nodes() {
			if !yield(n) {
				return
			}
		}
	}
}

// A chain-layer load in flight when the store invalidates its generation
// (a derived correction, a retirement, a materializer forget, a close) is
// not kept, the read is answered from the layer itself, and the keeper
// keeps what is still valid afterwards.
func TestEditDeltaChainLayerInFlightLoadInvalidatedByStoreEvents(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)
	ctx := context.Background()

	openStore := func(t *testing.T, name string) *store_sqlite.Store {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	chainLayer := func(gen int64) chainGenLayer {
		ov := graph.NewOverlayLayer()
		ov.AddNode("r/a.go", &graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
		return chainGenLayer{OverlayLayer: ov, gen: gen}
	}
	chainDelta := func(layer graph.OverlayLayerReader, keeper *graph.ChainLayerRows, gen int64, epoch uint64) *graph.DeltaWriter {
		dw := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(graph.New(), layer), nil)
		dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
		dw.SetChainGenerations([]int64{gen}, []uint64{epoch})
		dw.SetChainLayerRows(keeper)
		return dw
	}
	requireA := func(t *testing.T, nodes []*graph.Node) {
		t.Helper()
		for _, n := range nodes {
			if n != nil && n.ID == "r/a.go::A" {
				return
			}
		}
		t.Fatalf("ChainFileNodesAt = %v, want r/a.go::A", nodes)
	}
	// readChain reads r/a.go through the chain layer of gen at epoch.
	readChain := func(t *testing.T, keeper *graph.ChainLayerRows, gen int64, epoch uint64) {
		t.Helper()
		layer := chainLayer(gen)
		requireA(t, chainDelta(&layer, keeper, gen, epoch).ChainFileNodesAt("r/a.go", nil))
	}
	// readParked reads r/a.go through the chain layer of gen at epoch, runs
	// invalidate while the keeper's load of the layer is parked, then lets
	// the load finish.
	readParked := func(t *testing.T, keeper *graph.ChainLayerRows, gen int64, epoch uint64, invalidate func()) {
		t.Helper()
		layer := &blockingChainGenLayer{chainGenLayer: chainLayer(gen), entered: make(chan struct{}), release: make(chan struct{})}
		dw := chainDelta(layer, keeper, gen, epoch)
		done := make(chan []*graph.Node, 1)
		go func() { done <- dw.ChainFileNodesAt("r/a.go", nil) }()
		select {
		case <-layer.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("the chain layer scan never started")
		}
		invalidate()
		close(layer.release)
		select {
		case nodes := <-done:
			requireA(t, nodes)
		case <-time.After(30 * time.Second):
			t.Fatal("ChainFileNodesAt never returned")
		}
	}

	s := openStore(t, "s")
	keeper := editDeltaChainLayerRowsFor(s)
	if keeper == nil {
		t.Fatal("fixture precondition: edit-delta caching is disabled")
	}

	t.Run("DerivedCorrectionOverlap", func(t *testing.T) {
		g1 := seedEditDeltaPublishedGen(t, s, "graph-correction")
		readParked(t, keeper, g1, 0, func() { advanceEditDeltaCorrectionEpoch(t, s, g1) })
		if keeper.Holds(g1, 0) {
			t.Fatal("the load in flight across a derived correction kept the old epoch")
		}
		epoch := s.GenerationCorrectionEpoch(g1)
		if epoch != 1 {
			t.Fatalf("fixture precondition: correction epoch %d, want 1", epoch)
		}
		readChain(t, keeper, g1, epoch)
		if !keeper.Holds(g1, epoch) {
			t.Fatal("the corrected epoch was not kept")
		}
	})

	t.Run("PreKeeperEpochAdvanceRejectedByEpochCheck", func(t *testing.T) {
		sPre := openStore(t, "pre")
		editDeltaChainLayers.Lock()
		existing := editDeltaChainLayers.byStore[sPre.CoreIdentity()]
		editDeltaChainLayers.Unlock()
		if existing != nil {
			t.Fatal("fixture precondition: a keeper exists for a fresh store")
		}
		gPre := seedEditDeltaPublishedGen(t, sPre, "graph-pre")
		staleEpoch := sPre.GenerationCorrectionEpoch(gPre)
		advanceEditDeltaCorrectionEpoch(t, sPre, gPre)
		keeperPre := editDeltaChainLayerRowsFor(sPre)
		readChain(t, keeperPre, gPre, staleEpoch)
		if keeperPre.Holds(gPre, staleEpoch) {
			t.Fatal("a keeper created after the correction kept the stale epoch")
		}
		epoch := sPre.GenerationCorrectionEpoch(gPre)
		readChain(t, keeperPre, gPre, epoch)
		if !keeperPre.Holds(gPre, epoch) {
			t.Fatal("the corrected epoch was not kept")
		}
	})

	t.Run("RetirementOverlap", func(t *testing.T) {
		g2 := seedEditDeltaPublishedGen(t, s, "graph-retire")
		readParked(t, keeper, g2, 0, func() {
			if err := s.RetirePayloadGeneration(ctx, g2, nil); err != nil {
				t.Fatalf("RetirePayloadGeneration: %v", err)
			}
		})
		if keeper.Holds(g2, 0) {
			t.Fatal("the load in flight across retirement was kept")
		}
		readChain(t, keeper, g2, 0)
		if keeper.Holds(g2, 0) {
			t.Fatal("a retired generation was kept after its retirement")
		}
	})

	t.Run("TransientForgetOverlap", func(t *testing.T) {
		g3 := seedEditDeltaPublishedGen(t, s, "graph-forget")
		readParked(t, keeper, g3, 0, func() { forgetEditDeltaStacksForGeneration(s, g3) })
		if keeper.Holds(g3, 0) {
			t.Fatal("the load in flight across a materializer forget was kept")
		}
		readChain(t, keeper, g3, 0)
		if !keeper.Holds(g3, 0) {
			t.Fatal("a materializer forget refused a live generation for good")
		}
	})

	t.Run("StoreCloseOverlap", func(t *testing.T) {
		sClose := openStore(t, "close")
		gClose := seedEditDeltaPublishedGen(t, sClose, "graph-close")
		keeperClose := editDeltaChainLayerRowsFor(sClose)
		readParked(t, keeperClose, gClose, 0, func() {
			if err := sClose.Close(); err != nil {
				t.Fatal(err)
			}
		})
		if keeperClose.Holds(gClose, 0) {
			t.Fatal("the load in flight across store close was kept")
		}
		editDeltaChainLayers.Lock()
		_, still := editDeltaChainLayers.byStore[sClose.CoreIdentity()]
		editDeltaChainLayers.Unlock()
		if still {
			t.Fatal("store close left its keeper registered")
		}
	})
}

func TestPrewarmStopsAtBudgetWithoutEvictingActiveStack(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	// Build a multi-package Go tree so restDirs has multiple packages.
	tree := map[string]string{
		"go.mod": "module example.com/prewarmcap\n\ngo 1.22\n",
		"a/a.go": "package a\ntype TypeA struct{ X int }\nfunc A() int { return 1 }\n",
		"b/b.go": "package b\nimport \"example.com/prewarmcap/a\"\ntype TypeB struct{ A a.TypeA }\nfunc B() int { return a.A() }\n",
		"c/c.go": "package c\nimport \"example.com/prewarmcap/b\"\ntype TypeC struct{ B b.TypeB }\nfunc C() int { return b.B() }\n",
		"d/d.go": "package d\nimport \"example.com/prewarmcap/c\"\ntype TypeD struct{ C c.TypeC }\nfunc D() int { return c.C() }\n",
		"e/e.go": "package e\nimport \"example.com/prewarmcap/d\"\ntype TypeE struct{ D d.TypeD }\nfunc E() int { return d.D() }\n",
		"f/f.go": "package f\nimport \"example.com/prewarmcap/e\"\ntype TypeF struct{ E e.TypeE }\nfunc F() int { return e.E() }\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	view := chainMaterialize(t, f)
	defer view.Close()

	prevPause := editDeltaPrewarmLowPriorityPause
	editDeltaPrewarmLowPriorityPause = 0
	t.Cleanup(func() { editDeltaPrewarmLowPriorityPause = prevPause })

	// Measure full prewarm cost once to pick tight budgets deterministically.
	baseMeasure := commitLayerBase{Reader: view.Reader, stack: []int64{7000001}}
	c.builder.PrewarmEditDeltaStack(context.Background(), openFixed(baseMeasure), c.repoPrefix, c.workspaceID, c.projectID, []string{"a/a.go"})
	fullBytes := editDeltaBudget.Used()
	if fullBytes <= 0 {
		t.Fatal("fixture precondition: full prewarm used 0 bytes")
	}

	// (a) Active stack #1 leaves partial headroom > reserve so stack #2 warms partially
	// and caps before finishing repository_packages / directory_index_all without
	// evicting stack #1.
	t.Run("PartialHeadroomCapsWithoutEvictingActiveStack", func(t *testing.T) {
		limit := fullBytes * 2
		restore := setEditDeltaCacheMaxBytesForTest(limit)
		defer restore()

		base1 := commitLayerBase{Reader: view.Reader, stack: []int64{7100001}}
		base2 := commitLayerBase{Reader: view.Reader, stack: []int64{7100002}}
		k1, _ := editDeltaBaseCacheKey(base1, c.builder.Store)
		c1 := editDeltaBaseCache(k1)
		// Occupy budget with active stack #1 leaving headroom just above reserve so
		// stack #2 is admitted, runs initial steps, and crosses the cap before tail completes.
		reserve := prewarmReserveBytes(limit)
		targetRemaining := reserve + fullBytes/3
		fillBytes := limit - targetRemaining
		storeEditDeltaProvides(k1, []providesRow{
			{edge: &graph.Edge{From: "f", To: "t", Context: strings.Repeat("a", int(max(int64(1), fillBytes-350)))}, repo: c.repoPrefix, file: c.repoPrefix + "/a/a.go"},
		})

		var steps []string
		editDeltaPrewarmStep = func(name string) { steps = append(steps, name) }
		t.Cleanup(func() { editDeltaPrewarmStep = nil })

		ok := c.builder.PrewarmEditDeltaStack(context.Background(), openFixed(base2), c.repoPrefix, c.workspaceID, c.projectID, []string{"a/a.go"})
		if !ok {
			t.Fatal("PrewarmEditDeltaStack returned false when budget-capped, want true")
		}
		if c1.Detached() {
			t.Fatal("speculative prewarm evicted active stack #1")
		}
		if editDeltaBudget.Used() > editDeltaBudget.Limit() {
			t.Fatalf("budget exceeded: used=%d limit=%d", editDeltaBudget.Used(), editDeltaBudget.Limit())
		}
		for _, s := range steps {
			if s == "repository_packages" || s == "directory_index_all" {
				t.Fatalf("budget-capped prewarm falsely recorded tail step %q (steps=%v)", s, steps)
			}
		}
	})

	// (b) Active stack #1 leaves headroom <= reserve so stack #2 caps immediately
	// before step("start") without evicting stack #1 or creating a shell entry.
	t.Run("HeadroomAtOrBelowReserveCapsBeforeStart", func(t *testing.T) {
		limit := int64(64 << 10)
		restore := setEditDeltaCacheMaxBytesForTest(limit)
		defer restore()

		base1 := commitLayerBase{Reader: view.Reader, stack: []int64{7200001}}
		base2 := commitLayerBase{Reader: view.Reader, stack: []int64{7200002}}
		k1, _ := editDeltaBaseCacheKey(base1, c.builder.Store)
		k2, _ := editDeltaBaseCacheKey(base2, c.builder.Store)
		c1 := editDeltaBaseCache(k1)
		reserve := prewarmReserveBytes(limit)
		// Reserve down to Remaining() == reserve.
		needFill := limit - reserve
		storeEditDeltaProvides(k1, []providesRow{
			{edge: &graph.Edge{From: "f", To: "t", Context: strings.Repeat("b", int(needFill-200))}, repo: c.repoPrefix, file: c.repoPrefix + "/a/a.go"},
		})

		var steps []string
		editDeltaPrewarmStep = func(name string) { steps = append(steps, name) }
		t.Cleanup(func() { editDeltaPrewarmStep = nil })

		ok := c.builder.PrewarmEditDeltaStack(context.Background(), openFixed(base2), c.repoPrefix, c.workspaceID, c.projectID, []string{"a/a.go"})
		if !ok {
			t.Fatal("PrewarmEditDeltaStack should return true when capped before start")
		}
		if len(steps) != 0 {
			t.Fatalf("expected zero steps (no start), got %v", steps)
		}
		if c1.Detached() {
			t.Fatal("prewarm evicted active stack #1")
		}
		editDeltaStackReg.mu.Lock()
		_, hasK2 := editDeltaStackReg.byKey[k2]
		editDeltaStackReg.mu.Unlock()
		if hasK2 {
			t.Fatal("capped prewarm created shell entry for k2")
		}
	})

	// (c) !allowEvict at count cap (temporarily lowered to 8) on contract cache and go inventories.
	t.Run("NoEvictRefusesAtCountCap", func(t *testing.T) {
		prevStackMax := editDeltaMaxStackEntries
		prevContractMax := editDeltaMaxContractEntries
		editDeltaMaxStackEntries = 8
		editDeltaMaxContractEntries = 8
		t.Cleanup(func() {
			editDeltaMaxStackEntries = prevStackMax
			editDeltaMaxContractEntries = prevContractMax
		})
		restore := setEditDeltaCacheMaxBytesForTest(16 << 20)
		defer restore()

		st := new(int)
		for i := int64(1); i <= 8; i++ {
			ck, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{i}}, st, "r", "w", "p")
			ik, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{i}}, st, "r", "", "")
			storeEditDeltaContractRegistry(ck, []contracts.Contract{{ID: fmt.Sprintf("c%d", i), RepoPrefix: "r"}})
			storeEditDeltaGoInventory(ik, []string{"r/a.go"})
		}
		evBefore := EditDeltaCacheStats().Evictions
		ck9, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{9}}, st, "r", "w", "p")
		ik9, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{9}}, st, "r", "", "")
		storeEditDeltaContractRegistryFor(ck9, "", []contracts.Contract{{ID: "c9", RepoPrefix: "r"}}, false)
		storeEditDeltaGoInventoryWithEvict(ik9, []string{"r/a.go"}, false)

		if EditDeltaCacheStats().Evictions != evBefore {
			t.Fatalf("!allowEvict evicted at count cap: %d->%d", evBefore, EditDeltaCacheStats().Evictions)
		}
		if _, ok := keptEditDeltaContractRegistry(ck9); ok {
			t.Fatal("!allowEvict inserted contract beyond count cap")
		}
		if _, ok := cachedEditDeltaGoInventory(ik9); ok {
			t.Fatal("!allowEvict inserted goInventory beyond count cap")
		}
		ck1, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{1}}, st, "r", "w", "p")
		ik1, _ := editDeltaContractCacheKey(commitLayerBase{stack: []int64{1}}, st, "r", "", "")
		if _, ok := keptEditDeltaContractRegistry(ck1); !ok {
			t.Fatal("oldest contract entry was evicted")
		}
		if _, ok := cachedEditDeltaGoInventory(ik1); !ok {
			t.Fatal("oldest goInventory entry was evicted")
		}
	})

	// (d) !allowEvict sub-cache writes after mid-flight stack eviction refuse without
	// recreating entries or evicting active stacks.
	t.Run("NoEvictSubCachesAfterMidFlightStackEviction", func(t *testing.T) {
		prevStackMax := editDeltaMaxStackEntries
		editDeltaMaxStackEntries = 8
		t.Cleanup(func() { editDeltaMaxStackEntries = prevStackMax })
		restore := setEditDeltaCacheMaxBytesForTest(16 << 20)
		defer restore()

		st := new(int)
		for i := int64(1); i <= 8; i++ {
			k, _ := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{i}}, st)
			_ = editDeltaBaseCache(k)
		}
		evictedKey, _ := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{99}}, st)
		g := graph.New()
		g.AddNode(&graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go"})
		dw := graph.NewDeltaWriter(g, nil)

		evBefore := EditDeltaCacheStats().Evictions
		editDeltaPriorEdgesWithEvict(dw, evictedKey, false)([]string{"r/a.go::A"})
		if _, _, ok := (editDeltaBelowRowsSource{key: evictedKey, base: recordedGraph{g}, noEvict: true}).BelowFileRows("r/a.go"); !ok {
			t.Fatal("noEvict BelowFileRows returned ok=false")
		}
		storeEditDeltaProvidesWithEvict(evictedKey, []providesRow{{edge: &graph.Edge{From: "a", To: "b"}, repo: "r", file: "r/a.go"}}, false)
		storeEditDeltaDepsWithEvict(evictedKey, "r", []graph.RepoNodeIdentity{{ID: "dep::x", RepoPrefix: "r"}}, false)
		newEditDeltaParamIndexWithEvict(evictedKey, nil, false).index(g, map[string]struct{}{"r/a.go::A": {}})

		if stats := EditDeltaCacheStats(); stats.Stacks != 8 || stats.Evictions != evBefore {
			t.Fatalf("!allowEvict sub-cache writes disturbed stacks: stacks=%d evictions=%d->%d",
				stats.Stacks, evBefore, stats.Evictions)
		}
		editDeltaStackReg.mu.Lock()
		_, recreated := editDeltaStackReg.byKey[evictedKey]
		editDeltaStackReg.mu.Unlock()
		if recreated {
			t.Fatal("!allowEvict recreated evicted stack entry")
		}
	})

	// (e) Concurrent delta exhausts budget while prewarmYield blocks so with(...)
	// exits before open(ctx) and never emits the skipped phase's step(...).
	t.Run("ConcurrentDeltaExhaustsBudgetDuringYield", func(t *testing.T) {
		limit := fullBytes * 4
		restore := setEditDeltaCacheMaxBytesForTest(limit)
		defer restore()

		base := commitLayerBase{Reader: view.Reader, stack: []int64{7300001}}
		var opens atomic.Int64
		var steps []string
		var endDelta func()
		var exhaustedOnce sync.Once
		var openedAfterStart atomic.Int64
		var startedFlag atomic.Bool

		editDeltaPrewarmStep = func(name string) {
			steps = append(steps, name)
			if name == "start" {
				startedFlag.Store(true)
				// Block prewarmYield right before contract_registry runs, exhaust the
				// budget concurrently, and release the delta.
				endDelta = editDeltaBegin()
				go func() {
					time.Sleep(40 * time.Millisecond)
					exhaustedOnce.Do(func() {
						rem := editDeltaBudget.Remaining()
						editDeltaBudget.TryReserve(rem)
					})
					endDelta()
				}()
			}
		}
		t.Cleanup(func() {
			editDeltaPrewarmStep = nil
			if rem := editDeltaBudget.Used(); rem > 0 {
				editDeltaBudget.Release(rem)
			}
		})

		wrappedOpen := func(ctx context.Context) (LayerBase, func(), error) {
			opens.Add(1)
			if startedFlag.Load() {
				openedAfterStart.Add(1)
			}
			return base, func() {}, nil
		}
		ok := c.builder.PrewarmEditDeltaStack(context.Background(), wrappedOpen, c.repoPrefix, c.workspaceID, c.projectID, []string{"a/a.go"})
		if !ok {
			t.Fatal("expected PrewarmEditDeltaStack to return true")
		}
		if openedAfterStart.Load() != 0 {
			t.Fatalf("with() opened view %d times after yield despite exhausted budget", openedAfterStart.Load())
		}
		for _, s := range steps {
			if s == "contract_registry" {
				t.Fatalf("skipped phase contract_registry emitted step (steps=%v)", steps)
			}
		}
	})
}

func TestSingleFlightValueSurvivesUncachedEmptyAndPanic(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	// 1. Always-uncached non-empty value shared across leader and concurrent waiters.
	var loads atomic.Int64
	gate := make(chan struct{})
	leaderIn := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][]string, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = singleFlightValue("sf-test-nonempty",
				func() ([]string, bool) { return nil, false },
				func() []string {
					if loads.Add(1) == 1 {
						close(leaderIn)
						<-gate
					}
					return []string{"a", "b"}
				},
			)
		}(i)
	}
	<-leaderIn
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("expected 1 load, got %d", loads.Load())
	}
	for i, r := range results {
		if !reflect.DeepEqual(r, []string{"a", "b"}) {
			t.Fatalf("caller %d got %v, want [a b]", i, r)
		}
	}

	// 2. Typed-nil slice & nil interface return cleanly without panic.
	nilSlice := singleFlightValue("sf-test-nil-slice",
		func() ([]string, bool) { return nil, false },
		func() []string { return nil },
	)
	if nilSlice != nil {
		t.Fatalf("want nil slice, got %v", nilSlice)
	}
	nilAny := singleFlightValue("sf-test-nil-any",
		func() (any, bool) { return nil, false },
		func() any { return nil },
	)
	if nilAny != nil {
		t.Fatalf("want nil any, got %v", nilAny)
	}

	// 3. Double-check get() hit after winning LoadOrStore populates call.val for joined waiters.
	var getCalls atomic.Int64
	gateHit := make(chan struct{})
	inSecondGet := make(chan struct{})
	var waiterVal []string
	var wgHit sync.WaitGroup
	wgHit.Add(2)
	go func() {
		defer wgHit.Done()
		got := singleFlightValue("sf-test-doublecheck",
			func() ([]string, bool) {
				if getCalls.Add(1) == 1 {
					return nil, false
				}
				close(inSecondGet)
				<-gateHit
				return []string{"cached"}, true
			},
			func() []string {
				t.Error("load should not run when double-check get hits")
				return nil
			},
		)
		if !reflect.DeepEqual(got, []string{"cached"}) {
			t.Errorf("leader got %v", got)
		}
	}()
	<-inSecondGet
	go func() {
		defer wgHit.Done()
		waiterVal = singleFlightValue("sf-test-doublecheck",
			func() ([]string, bool) { return nil, false },
			func() []string {
				t.Error("waiter should receive leader's double-check value")
				return nil
			},
		)
	}()
	time.Sleep(15 * time.Millisecond)
	close(gateHit)
	wgHit.Wait()
	if !reflect.DeepEqual(waiterVal, []string{"cached"}) {
		t.Fatalf("waiter got %v, want [cached]", waiterVal)
	}

	// 4. Leader panic releases inflight key and lets waiter retry and succeed.
	panicGate := make(chan struct{})
	panicLeaderIn := make(chan struct{})
	var panicLoads atomic.Int64
	var waiterRecovered []string
	var wgPanic sync.WaitGroup
	wgPanic.Add(2)
	go func() {
		defer wgPanic.Done()
		defer func() { _ = recover() }()
		_ = singleFlightValue("sf-test-panic",
			func() ([]string, bool) { return nil, false },
			func() []string {
				if panicLoads.Add(1) == 1 {
					close(panicLeaderIn)
					<-panicGate
					panic("boom")
				}
				return []string{"unexpected"}
			},
		)
	}()
	<-panicLeaderIn
	go func() {
		defer wgPanic.Done()
		waiterRecovered = singleFlightValue("sf-test-panic",
			func() ([]string, bool) { return nil, false },
			func() []string { return []string{"recovered"} },
		)
	}()
	time.Sleep(15 * time.Millisecond)
	close(panicGate)
	wgPanic.Wait()
	if !reflect.DeepEqual(waiterRecovered, []string{"recovered"}) {
		t.Fatalf("waiter after leader panic got %v, want [recovered]", waiterRecovered)
	}
}

func TestEditDeltaCacheConcurrentWritesEvictionsAndInvalidations(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	restore := setEditDeltaCacheMaxBytesForTest(32 << 10)
	defer restore()

	storeA := new(int)
	storeB := new(int)
	g := graph.New()
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("r/f%d.go::Fn%d", i, i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "Fn", FilePath: fmt.Sprintf("r/f%d.go", i), RepoPrefix: "r", Language: "go"})
		g.AddEdge(&graph.Edge{From: id, To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: fmt.Sprintf("r/f%d.go", i), Line: i + 1})
	}

	var wg sync.WaitGroup
	// Workers writing to BaseProjectionCache, editDeltaStackReg sub-caches,
	// contract registry, and Go inventories concurrently with duplicate keys.
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			st := storeA
			if worker%2 == 1 {
				st = storeB
			}
			for iter := 0; iter < 50; iter++ {
				gen := int64((worker+iter)%6 + 1)
				layer := commitLayerBase{stack: []int64{gen}}
				bk, _ := editDeltaBaseCacheKey(layer, st)
				rk, _ := editDeltaRegistryKey(layer, st, "r", "ws", "proj")
				ik, _ := editDeltaContractCacheKey(layer, st, "r", "", "")

				bc := editDeltaBaseCache(bk)
				dw := graph.NewDeltaWriter(g, nil)
				dw.SetBaseProjectionCache(bc)
				_ = dw.NodePlacementsByIDs([]string{"r/f0.go::Fn0", "r/f1.go::Fn1"})
				editDeltaPriorEdges(dw, bk)([]string{"r/f0.go::Fn0"})
				_, _, _ = (editDeltaBelowRowsSource{key: bk, base: recordedGraph{g}}).BelowFileRows("r/f0.go")
				storeEditDeltaProvides(bk, []providesRow{{edge: &graph.Edge{From: "a", To: "b", Context: strings.Repeat("p", 128)}, repo: "r", file: "r/f0.go"}})
				storeEditDeltaDeps(bk, "r", []graph.RepoNodeIdentity{{ID: "dep::m", RepoPrefix: "r"}})
				newEditDeltaParamIndex(bk, nil).index(g, map[string]struct{}{"r/f0.go::Fn0": {}})
				storeEditDeltaContractRegistryFor(rk, bk, []contracts.Contract{{ID: "c1", SymbolID: strings.Repeat("s", 128), RepoPrefix: "r"}}, true)
				storeEditDeltaGoInventoryWithEvict(ik, []string{"r/f0.go", "r/f1.go"}, true)
			}
		}(w)
	}

	// Concurrent invalidation worker firing Retired / EpochAdvanced / StoreClosed.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for iter := 0; iter < 40; iter++ {
			st := storeA
			if iter%2 == 1 {
				st = storeB
			}
			gen := int64(iter%6 + 1)
			handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{
				StoreCore:    st,
				GenerationID: gen,
				Kind:         store_sqlite.GenerationInvalidationRetired,
			})
			handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{
				StoreCore:    st,
				GenerationID: gen,
				NewEpoch:     uint64(iter%3 + 1),
				Kind:         store_sqlite.GenerationInvalidationEpochAdvanced,
			})
		}
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{
			StoreCore: storeA,
			Kind:      store_sqlite.GenerationInvalidationStoreClosed,
		})
	}()

	wg.Wait()
	if editDeltaBudget.Used() > editDeltaBudget.Limit() {
		t.Fatalf("budget exceeded under concurrency: used=%d limit=%d", editDeltaBudget.Used(), editDeltaBudget.Limit())
	}
	resetAllEditDeltaStackCaches()
	if editDeltaBudget.Used() != 0 {
		t.Fatalf("after final reset, editDeltaBudget.Used()=%d, want 0", editDeltaBudget.Used())
	}
}

func TestEditDeltaPriorViewsIntraStackLRUEviction(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	makeKey := func(store any, gen int64) string {
		k, ok := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{gen}}, store)
		if !ok {
			t.Fatal("failed building base key")
		}
		return k
	}

	buildPriorGraph := func(ids []string, padLen int) (*graph.Graph, *graph.DeltaWriter) {
		g := graph.New()
		for _, id := range ids {
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "r/a.go"})
			g.AddEdge(&graph.Edge{
				From:     id,
				To:       "r/t.go::T",
				Kind:     graph.EdgeCalls,
				FilePath: "r/a.go",
				Line:     1,
				Context:  strings.Repeat("x", padLen),
			})
		}
		return g, graph.NewDeltaWriter(g, nil)
	}

	t.Run("SaturationAndTouchOnHitLRUOrder", func(t *testing.T) {
		// limit = 8192 => perStack = 4096 => priorMax = 1024.
		// Each ID with padLen=100 costs ~460 B (2 IDs fit = ~920 B <= 1024, 3rd forces eviction).
		restore := setEditDeltaCacheMaxBytesForTest(8192)
		defer restore()

		st := new(int)
		k := makeKey(st, 101)
		_, dw := buildPriorGraph([]string{"r/a.go::A1", "r/a.go::A2", "r/a.go::A3"}, 100)

		evBefore := EditDeltaCacheStats().Evictions
		intraBefore := EditDeltaCacheStats().IntraEvictions

		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A1"})
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A2"})
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("unexpected eviction while under priorMax: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}

		// Touch A1 so A1 becomes MRU and A2 becomes oldest (LRU).
		loadsBeforeTouch := priorViewLoads.Load()
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A1"})
		if priorViewLoads.Load() != loadsBeforeTouch {
			t.Fatal("expected A1 hit during touch")
		}

		// Insert A3 -> must evict oldest A2, preserve MRU A1, admit A3.
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A3"})
		if EditDeltaCacheStats().Evictions != evBefore {
			t.Fatalf("priorViews intra-stack eviction triggered cross-stack eviction: %d->%d", evBefore, EditDeltaCacheStats().Evictions)
		}
		if EditDeltaCacheStats().IntraEvictions <= intraBefore {
			t.Fatalf("expected IntraEvictions to increase: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}

		// A1 (touched MRU) and A3 (newly admitted) must hit.
		loadsBeforeCheck := priorViewLoads.Load()
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A1", "r/a.go::A3"})
		if priorViewLoads.Load() != loadsBeforeCheck {
			t.Fatalf("expected A1 and A3 to hit: loads %d->%d", loadsBeforeCheck, priorViewLoads.Load())
		}
		// A2 (evicted LRU) must miss (triggering a load).
		loadsBeforeA2 := priorViewLoads.Load()
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A2"})
		if priorViewLoads.Load() == loadsBeforeA2 {
			t.Fatal("expected evicted LRU A2 to miss")
		}
	})

	t.Run("AllowEvictFalseRefusesWithoutEvicting", func(t *testing.T) {
		// limit = 4096 => perStack = 2048 => priorMax = 512 (fits 1 entry of ~440 B).
		restore := setEditDeltaCacheMaxBytesForTest(4096)
		defer restore()

		st := new(int)
		k := makeKey(st, 102)
		_, dw := buildPriorGraph([]string{"r/a.go::A1", "r/a.go::A2"}, 80)

		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A1"})
		intraBefore := EditDeltaCacheStats().IntraEvictions

		editDeltaPriorEdgesWithEvict(dw, k, false)([]string{"r/a.go::A2"})
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("allowEvict=false evicted priorViews: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
		// A1 still hits; A2 was not admitted.
		loadsBefore := priorViewLoads.Load()
		editDeltaPriorEdgesWithEvict(dw, k, false)([]string{"r/a.go::A1"})
		if priorViewLoads.Load() != loadsBefore {
			t.Fatal("existing A1 was lost on allowEvict=false")
		}
		editDeltaStackReg.mu.Lock()
		_, hasA2 := editDeltaStackReg.byKey[k].priorViews["r/a.go::A2"]
		editDeltaStackReg.mu.Unlock()
		if hasA2 {
			t.Fatal("allowEvict=false admitted A2 past priorMax")
		}
	})

	t.Run("SameBatchGuardPreventsSelfCannibalization", func(t *testing.T) {
		// limit = 8192 => perStack = 4096 => priorMax = 1024 (fits 2 entries of ~460 B).
		restore := setEditDeltaCacheMaxBytesForTest(8192)
		defer restore()

		st := new(int)
		k := makeKey(st, 103)
		_, dw := buildPriorGraph([]string{"r/a.go::B1", "r/a.go::B2", "r/a.go::B3", "r/a.go::B4"}, 100)

		intraBefore := EditDeltaCacheStats().IntraEvictions
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::B1", "r/a.go::B2", "r/a.go::B3", "r/a.go::B4"})
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("same-batch self-cannibalized priorViews: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
		editDeltaStackReg.mu.Lock()
		nCached := len(editDeltaStackReg.byKey[k].priorViews)
		_, hasB1 := editDeltaStackReg.byKey[k].priorViews["r/a.go::B1"]
		_, hasB2 := editDeltaStackReg.byKey[k].priorViews["r/a.go::B2"]
		editDeltaStackReg.mu.Unlock()
		if nCached != 2 || !hasB1 || !hasB2 {
			t.Fatalf("expected prefix B1,B2 admitted (2 entries), got count=%d B1=%t B2=%t", nCached, hasB1, hasB2)
		}
	})

	t.Run("OversizedIDAndLoweredSetLimitOvershootRefuseWithoutEvicting", func(t *testing.T) {
		// limit = 8192 => perStack = 4096 => priorMax = 1024.
		restore := setEditDeltaCacheMaxBytesForTest(8192)
		defer restore()

		st := new(int)
		k := makeKey(st, 104)
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "r/a.go::Small", Kind: graph.KindFunction, Name: "Small", FilePath: "r/a.go"},
			{ID: "r/a.go::Huge", Kind: graph.KindFunction, Name: "Huge", FilePath: "r/a.go"},
			{ID: "r/a.go::Next", Kind: graph.KindFunction, Name: "Next", FilePath: "r/a.go"},
		}, []*graph.Edge{
			{From: "r/a.go::Small", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/a.go", Context: strings.Repeat("s", 100)},
			{From: "r/a.go::Huge", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/a.go", Context: strings.Repeat("h", 1200)},
			{From: "r/a.go::Next", To: "r/t.go::T", Kind: graph.EdgeCalls, FilePath: "r/a.go", Context: strings.Repeat("n", 100)},
		})
		dw := graph.NewDeltaWriter(g, nil)

		editDeltaPriorEdges(dw, k)([]string{"r/a.go::Small"})
		intraBefore := EditDeltaCacheStats().IntraEvictions

		// 1. Single oversized ID (> priorMax) must refuse without evicting Small.
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::Huge"})
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("oversized ID evicted existing priorViews: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}

		// 2. Lowered SetLimit overshoot: reserve external bytes so lowering the limit
		// to 4200 (perStack=2100, priorMax=525 >= Next ~464 B) leaves Used (~4466) >
		// limit (4200) with global shortfall > evictable (~466 B); must NOT evict Small.
		if !editDeltaBudget.TryReserve(4000) {
			t.Fatal("external reserve failed")
		}
		defer editDeltaBudget.Release(4000)
		editDeltaBudget.SetLimit(4200)
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::Next"})
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("lowered SetLimit overshoot evicted existing priorViews: %d->%d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
		// Small still hits.
		loadsBefore := priorViewLoads.Load()
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::Small"})
		if priorViewLoads.Load() != loadsBefore {
			t.Fatal("Small was lost after oversized/overshoot refusals")
		}
	})

	t.Run("ZombieEmptyShellPreventedWhenBudgetDisabledAfterLocalEviction", func(t *testing.T) {
		// limit = 4096 => perStack = 2048 => priorMax = 512 (fits 1 entry of ~440 B).
		restore := setEditDeltaCacheMaxBytesForTest(4096)
		defer restore()

		st := new(int)
		k := makeKey(st, 105)
		_, dw := buildPriorGraph([]string{"r/a.go::A1", "r/a.go::A2"}, 80)

		// Populate prior-only entry (base == nil, all other sub-caches empty).
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A1"})
		editDeltaStackReg.mu.Lock()
		entry := editDeltaStackReg.byKey[k]
		hasBase := entry != nil && entry.base != nil
		editDeltaStackReg.mu.Unlock()
		if entry == nil || hasBase {
			t.Fatalf("precondition failed: entry=%v hasBase=%t", entry, hasBase)
		}

		intraBefore := EditDeltaCacheStats().IntraEvictions
		var hookFired atomic.Bool
		editDeltaPriorAfterLocalEvictHook = func() {
			hookFired.Store(true)
			editDeltaBudget.SetLimit(0)
		}
		t.Cleanup(func() { editDeltaPriorAfterLocalEvictHook = nil })

		// Trigger local eviction of sole entry A1; hook disables budget before TryReserve.
		editDeltaPriorEdges(dw, k)([]string{"r/a.go::A2"})

		if !hookFired.Load() {
			t.Fatal("editDeltaPriorAfterLocalEvictHook did not fire")
		}
		if EditDeltaCacheStats().IntraEvictions <= intraBefore {
			t.Fatalf("expected IntraEvictions > %d, got %d", intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
		if stats := EditDeltaCacheStats(); stats.Stacks != 0 {
			t.Fatalf("zombie empty shell remained: Stacks=%d", stats.Stacks)
		}
		editDeltaStackReg.mu.Lock()
		byKeyLen := len(editDeltaStackReg.byKey)
		lruLen := len(editDeltaStackReg.lru)
		editDeltaStackReg.mu.Unlock()
		if byKeyLen != 0 || lruLen != 0 {
			t.Fatalf("zombie shell left registry non-empty: byKey=%d lru=%d", byKeyLen, lruLen)
		}
		if editDeltaBudget.Used() != 0 {
			t.Fatalf("editDeltaBudget.Used()=%d, want 0", editDeltaBudget.Used())
		}
	})

	t.Run("ResetEvictionInvalidationAndResetAllCleanLRUAndBudget", func(t *testing.T) {
		restore := setEditDeltaCacheMaxBytesForTest(1 << 20)
		defer restore()

		st := new(int)
		_, dw := buildPriorGraph([]string{"r/a.go::A1", "r/a.go::A2"}, 40)
		intraBefore := EditDeltaCacheStats().IntraEvictions

		// 1. resetEditDeltaPriorViews() nils priorLRUHead/priorLRUTail and releases bytes.
		kReset := makeKey(st, 201)
		_ = editDeltaBaseCache(kReset) // keep entry attached so we inspect its fields directly
		editDeltaPriorEdges(dw, kReset)([]string{"r/a.go::A1", "r/a.go::A2"})
		editDeltaStackReg.mu.Lock()
		eReset := editDeltaStackReg.byKey[kReset]
		headBefore := eReset.priorLRUHead
		tailBefore := eReset.priorLRUTail
		editDeltaStackReg.mu.Unlock()
		if headBefore == nil || tailBefore == nil {
			t.Fatal("precondition: priorLRUHead/tail nil after insert")
		}
		resetEditDeltaPriorViews()
		editDeltaStackReg.mu.Lock()
		if eReset.priorLRUHead != nil || eReset.priorLRUTail != nil || eReset.priorViews != nil || eReset.priorBytes != 0 {
			editDeltaStackReg.mu.Unlock()
			t.Fatal("resetEditDeltaPriorViews did not nil priorLRUHead/priorLRUTail/priorViews")
		}
		editDeltaStackReg.mu.Unlock()
		if editDeltaBudget.Used() != 0 {
			t.Fatalf("after resetEditDeltaPriorViews, Used=%d want 0", editDeltaBudget.Used())
		}
		resetAllEditDeltaStackCaches()

		// 2. Whole-stack eviction nils priorLRUHead/priorLRUTail and releases bytes.
		kEvict := makeKey(st, 202)
		editDeltaPriorEdges(dw, kEvict)([]string{"r/a.go::A1", "r/a.go::A2"})
		editDeltaStackReg.mu.Lock()
		eEvict := editDeltaStackReg.byKey[kEvict]
		editDeltaStackReg.mu.Unlock()
		if _, ok := popOldestEditDeltaStack("", ""); !ok {
			t.Fatal("popOldestEditDeltaStack did not evict kEvict")
		}
		if eEvict.priorLRUHead != nil || eEvict.priorLRUTail != nil || eEvict.priorViews != nil || eEvict.priorBytes != 0 {
			t.Fatal("stack eviction did not nil priorLRUHead/priorLRUTail")
		}
		if editDeltaBudget.Used() != 0 {
			t.Fatalf("after stack eviction, Used=%d want 0", editDeltaBudget.Used())
		}

		// 3. Generation invalidation nils priorLRUHead/priorLRUTail and releases bytes.
		kInv := makeKey(st, 203)
		editDeltaPriorEdges(dw, kInv)([]string{"r/a.go::A1", "r/a.go::A2"})
		editDeltaStackReg.mu.Lock()
		eInv := editDeltaStackReg.byKey[kInv]
		editDeltaStackReg.mu.Unlock()
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{
			StoreCore:    st,
			GenerationID: 203,
			Kind:         store_sqlite.GenerationInvalidationRetired,
		})
		if eInv.priorLRUHead != nil || eInv.priorLRUTail != nil || eInv.priorViews != nil || eInv.priorBytes != 0 {
			t.Fatal("generation invalidation did not nil priorLRUHead/priorLRUTail")
		}
		if editDeltaBudget.Used() != 0 {
			t.Fatalf("after generation invalidation, Used=%d want 0", editDeltaBudget.Used())
		}

		// 4. resetAllEditDeltaStackCaches() nils priorLRUHead/priorLRUTail and releases bytes.
		kAll := makeKey(st, 204)
		editDeltaPriorEdges(dw, kAll)([]string{"r/a.go::A1", "r/a.go::A2"})
		editDeltaStackReg.mu.Lock()
		eAll := editDeltaStackReg.byKey[kAll]
		editDeltaStackReg.mu.Unlock()
		resetAllEditDeltaStackCaches()
		if eAll.priorLRUHead != nil || eAll.priorLRUTail != nil || eAll.priorViews != nil || eAll.priorBytes != 0 {
			t.Fatal("resetAllEditDeltaStackCaches did not nil priorLRUHead/priorLRUTail")
		}
		if editDeltaBudget.Used() != 0 {
			t.Fatalf("after resetAllEditDeltaStackCaches, Used=%d want 0", editDeltaBudget.Used())
		}
		if EditDeltaCacheStats().IntraEvictions != intraBefore {
			t.Fatalf("reset/invalidation paths unexpectedly changed IntraEvictions: %d->%d",
				intraBefore, EditDeltaCacheStats().IntraEvictions)
		}
	})
}
