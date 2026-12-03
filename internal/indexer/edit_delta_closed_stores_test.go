package indexer

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

func openClosedStoresTestStore(t *testing.T, name string) *store_sqlite.Store {
	t.Helper()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func closedStoresTestClose(t *testing.T, s *store_sqlite.Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func editDeltaStackEntryCount() int {
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	return len(editDeltaStackReg.byKey)
}

// Each installer of a stack's base-projection cache admits a registry entry
// for a live store and none for a store whose Close already finished.
func TestEditDeltaStackCacheInstallersAdmitNothingAfterStoreClose(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	wholeStack := func() commitLayerBase {
		return commitLayerBase{Reader: graph.New(), stack: []int64{1}}
	}
	chainSplit := func() commitLayerBase {
		ov := graph.NewOverlayLayer()
		ov.AddNode("r/a.go", &graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
		reader := graph.NewOverlaidViewWithLayer(graph.New(), &chainGenLayer{OverlayLayer: ov, gen: 2})
		return commitLayerBase{Reader: reader, stack: []int64{1, 2}, chainDepth: 1}
	}
	for _, tc := range []struct {
		name  string
		base  func() commitLayerBase
		chain bool
	}{
		{"WholeStack", wholeStack, false},
		{"ChainSplit", chainSplit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAllEditDeltaStackCaches()
			live := openClosedStoresTestStore(t, "live")
			base := tc.base()
			dw := graph.NewDeltaWriter(base, nil)
			installEditDeltaStackCache(dw, base, live)
			if editDeltaStackEntryCount() == 0 {
				t.Fatal("fixture precondition: the installer admitted nothing for a live store")
			}
			if tc.chain != (dw.ChainLayers() > 0) {
				t.Fatalf("fixture precondition: chain split = %v, want %v", dw.ChainLayers() > 0, tc.chain)
			}

			resetAllEditDeltaStackCaches()
			closed := openClosedStoresTestStore(t, "closed")
			closedStoresTestClose(t, closed)
			base = tc.base()
			dw = graph.NewDeltaWriter(base, nil)
			installEditDeltaStackCache(dw, base, closed)
			if n := editDeltaStackEntryCount(); n != 0 {
				t.Fatalf("the installer admitted %d stack entries for a closed store", n)
			}
			if stats := EditDeltaCacheStats(); stats.UsedBytes != 0 || stats.Stacks != 0 {
				t.Fatalf("a closed store holds edit-delta budget: %+v", stats)
			}
			if dw.ChainLayerRowsKeeper() != nil {
				t.Fatal("a closed store's delta got a chain-layer keeper")
			}
		})
	}

	t.Run("Prewarm", func(t *testing.T) {
		resetAllEditDeltaStackCaches()
		live := openClosedStoresTestStore(t, "prewarm-live")
		key, ok := editDeltaBaseCacheKey(wholeStack(), live)
		if !ok {
			t.Fatal("fixture precondition: no base-cache key")
		}
		if _, admitted := editDeltaBaseCacheForPrewarm(key, live, 0); !admitted || editDeltaStackEntryCount() == 0 {
			t.Fatal("fixture precondition: prewarm admitted nothing for a live store")
		}

		resetAllEditDeltaStackCaches()
		closed := openClosedStoresTestStore(t, "prewarm-closed")
		key, _ = editDeltaBaseCacheKey(wholeStack(), closed)
		closedStoresTestClose(t, closed)
		if c, admitted := editDeltaBaseCacheForPrewarm(key, closed, 0); admitted || c != nil {
			t.Fatal("prewarm admitted a closed store's stack")
		}
		if n := editDeltaStackEntryCount(); n != 0 {
			t.Fatalf("prewarm admitted %d stack entries for a closed store", n)
		}
	})
}

// editDeltaCacheCounts is how many entries each edit-delta cache holds.
type editDeltaCacheCounts struct {
	stacks, provides, deps, belowRows, paramIndex            int
	contracts, inventories, ownership, fingerprints, prewarm int
}

func countEditDeltaCaches() editDeltaCacheCounts {
	var c editDeltaCacheCounts
	editDeltaStackReg.mu.Lock()
	c.stacks = len(editDeltaStackReg.byKey)
	for _, e := range editDeltaStackReg.byKey {
		if e.hasProvides {
			c.provides++
		}
		c.deps += len(e.deps)
		c.belowRows += len(e.belowRows)
		c.paramIndex += len(e.paramIndex)
	}
	editDeltaStackReg.mu.Unlock()
	editDeltaContractCache.Lock()
	c.contracts = len(editDeltaContractCache.entries)
	editDeltaContractCache.Unlock()
	editDeltaGoInventories.Lock()
	c.inventories = len(editDeltaGoInventories.entries)
	editDeltaGoInventories.Unlock()
	editDeltaGoOwnershipLookups.Lock()
	c.ownership = len(editDeltaGoOwnershipLookups.entries)
	editDeltaGoOwnershipLookups.Unlock()
	editDeltaPriorFingerprints.Lock()
	c.fingerprints = len(editDeltaPriorFingerprints.entries)
	editDeltaPriorFingerprints.Unlock()
	editDeltaPrewarmed.Range(func(any, any) bool { c.prewarm++; return true })
	return c
}

// admitEveryEditDeltaCache runs one admission into every edit-delta cache for
// a stack of store, the way an edit and a prewarm do.
func admitEveryEditDeltaCache(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	layer := commitLayerBase{stack: []int64{1}}
	baseKey, ok := editDeltaBaseCacheKey(layer, store)
	if !ok {
		t.Fatal("fixture precondition: no base-cache key")
	}
	regKey, _ := editDeltaRegistryKey(layer, store, "r", "ws", "proj")
	invKey, _ := editDeltaContractCacheKey(layer, store, "r", "", "")

	g := graph.New()
	g.AddNode(&graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
	dw := graph.NewDeltaWriter(g, nil)
	dw.SetBaseProjectionCache(editDeltaBaseCache(baseKey))
	_ = dw.NodePlacementsByIDs([]string{"r/a.go::A"})
	editDeltaPriorEdges(dw, baseKey)([]string{"r/a.go::A"})
	if _, _, ok := (editDeltaBelowRowsSource{key: baseKey, base: recordedGraph{g}}).BelowFileRows("r/a.go"); !ok {
		t.Fatal("BelowFileRows returned ok=false")
	}
	storeEditDeltaProvides(baseKey, []providesRow{{edge: &graph.Edge{From: "r/a.go::A", To: "p"}, repo: "r", file: "r/a.go"}})
	storeEditDeltaDeps(baseKey, "r", []graph.RepoNodeIdentity{{ID: "dep::x", RepoPrefix: "r"}})
	newEditDeltaParamIndex(baseKey, nil).index(g, map[string]struct{}{"r/a.go::A": {}})
	storeEditDeltaContractRegistry(regKey, []contracts.Contract{{ID: "c1", RepoPrefix: "r"}})
	storeEditDeltaGoInventory(invKey, []string{"r/a.go"})
	ownKey := goOwnershipLookupKey("stack\x00"+invKey, "/root", []string{"r/a.go"})
	storeEditDeltaGoOwnershipWithMeta(ownKey, parseEditDeltaKeyMeta(invKey), map[string]resolver.GoPackageOwnershipLookup{})
	storePriorFingerprintsWithStack(invKey+"\x00a.go", invKey, priorFingerprints{})
	admitEditDeltaPrewarmMarker("wt\x001\x00"+baseKey, baseKey, store)
}

// Every edit-delta cache admits for a live store and admits nothing for a
// store whose Close already finished: no stack entry, no row cache, no budget.
func TestEditDeltaCacheAdmissionsAfterStoreClose(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	live := openClosedStoresTestStore(t, "live")
	admitEveryEditDeltaCache(t, live)
	got := countEditDeltaCaches()
	for name, n := range map[string]int{
		"stacks": got.stacks, "provides": got.provides, "deps": got.deps, "belowRows": got.belowRows,
		"paramIndex": got.paramIndex, "contracts": got.contracts, "inventories": got.inventories,
		"ownership": got.ownership, "fingerprints": got.fingerprints, "prewarm": got.prewarm,
	} {
		if n == 0 {
			t.Fatalf("fixture precondition: a live store admitted nothing into %s: %+v", name, got)
		}
	}

	resetAllEditDeltaStackCaches()
	closed := openClosedStoresTestStore(t, "closed")
	closedStoresTestClose(t, closed)
	baseKey, _ := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{1}}, closed)
	if !editDeltaKeyStoreClosed(baseKey) {
		t.Fatal("closing the store did not record it closed")
	}
	admitEveryEditDeltaCache(t, closed)
	if got := countEditDeltaCaches(); got != (editDeltaCacheCounts{}) {
		t.Fatalf("a closed store's admissions left entries: %+v", got)
	}
	if stats := EditDeltaCacheStats(); stats.UsedBytes != 0 || stats.Stacks != 0 {
		t.Fatalf("a closed store holds edit-delta budget: %+v", stats)
	}
}

// A live store at an address a closed store held is not refused: its first
// installer clears the token, and key-only admissions work from then on. A
// closing store's token is never cleared.
func TestEditDeltaClosedStoreTokenClearedForLiveStore(t *testing.T) {
	resetAllEditDeltaStackCaches()
	t.Cleanup(resetAllEditDeltaStackCaches)

	s := openClosedStoresTestStore(t, "reused")
	markEditDeltaStoreClosed(s.CoreIdentity())
	base := commitLayerBase{Reader: graph.New(), stack: []int64{1}}
	key, _ := editDeltaBaseCacheKey(base, s)
	rows := []providesRow{{edge: &graph.Edge{From: "r/a.go::A", To: "p"}, repo: "r", file: "r/a.go"}}
	storeEditDeltaProvides(key, rows)
	if _, ok := cachedEditDeltaProvides(key); ok {
		t.Fatal("fixture precondition: a key-only admission ignored the recorded token")
	}
	installEditDeltaStackCache(graph.NewDeltaWriter(base, nil), base, s)
	if editDeltaKeyStoreClosed(key) {
		t.Fatal("the installer kept a live store's token recorded closed")
	}
	if editDeltaStackEntryCount() == 0 {
		t.Fatal("the installer refused a live store at a reused address")
	}
	storeEditDeltaProvides(key, rows)
	if _, ok := cachedEditDeltaProvides(key); !ok {
		t.Fatal("a key-only admission refused a live store after its installer ran")
	}

	closed := openClosedStoresTestStore(t, "closing")
	closedStoresTestClose(t, closed)
	if editDeltaStoreLive(closed) {
		t.Fatal("a closed store was reported live")
	}
	closedKey, _ := editDeltaBaseCacheKey(base, closed)
	if !editDeltaKeyStoreClosed(closedKey) {
		t.Fatal("checking a closed store cleared its token")
	}
}

// The closed-store set stays bounded, dropping the oldest token.
func TestEditDeltaClosedStoresBounded(t *testing.T) {
	resetEditDeltaClosedStores()
	t.Cleanup(resetEditDeltaClosedStores)
	cores := make([]*int, editDeltaMaxClosedStores+8)
	for i := range cores {
		cores[i] = new(int)
		markEditDeltaStoreClosed(cores[i])
	}
	markEditDeltaStoreClosed(cores[len(cores)-1])
	editDeltaClosedStores.Lock()
	n, order := len(editDeltaClosedStores.tokens), len(editDeltaClosedStores.order)
	_, first := editDeltaClosedStores.tokens[editDeltaStoreToken(cores[0])]
	_, last := editDeltaClosedStores.tokens[editDeltaStoreToken(cores[len(cores)-1])]
	editDeltaClosedStores.Unlock()
	if n != editDeltaMaxClosedStores || order != n {
		t.Fatalf("tokens %d / order %d, want %d / %d", n, order, editDeltaMaxClosedStores, editDeltaMaxClosedStores)
	}
	if first || !last {
		t.Fatalf("kept the oldest token (%v) or dropped the newest (%v)", first, !last)
	}
}
