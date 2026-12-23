//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

func openInvalidatedKeysTestStore(t *testing.T, name string) *store_sqlite.Store {
	t.Helper()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func invalidatedKeysTestClose(t *testing.T, s *store_sqlite.Store) {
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
			live := openInvalidatedKeysTestStore(t, "live")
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
			closed := openInvalidatedKeysTestStore(t, "closed")
			invalidatedKeysTestClose(t, closed)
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
		live := openInvalidatedKeysTestStore(t, "prewarm-live")
		key, ok := editDeltaBaseCacheKey(wholeStack(), live)
		if !ok {
			t.Fatal("fixture precondition: no base-cache key")
		}
		if _, admitted := editDeltaBaseCacheForPrewarm(key, live, 0); !admitted || editDeltaStackEntryCount() == 0 {
			t.Fatal("fixture precondition: prewarm admitted nothing for a live store")
		}

		resetAllEditDeltaStackCaches()
		closed := openInvalidatedKeysTestStore(t, "prewarm-closed")
		key, _ = editDeltaBaseCacheKey(wholeStack(), closed)
		invalidatedKeysTestClose(t, closed)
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

	live := openInvalidatedKeysTestStore(t, "live")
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
	closed := openInvalidatedKeysTestStore(t, "closed")
	invalidatedKeysTestClose(t, closed)
	baseKey, _ := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{1}}, closed)
	if !editDeltaKeyInvalidated(baseKey) {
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

	s := openInvalidatedKeysTestStore(t, "reused")
	markEditDeltaStoreClosed(s.CoreIdentity())
	base := commitLayerBase{Reader: graph.New(), stack: []int64{1}}
	key, _ := editDeltaBaseCacheKey(base, s)
	rows := []providesRow{{edge: &graph.Edge{From: "r/a.go::A", To: "p"}, repo: "r", file: "r/a.go"}}
	storeEditDeltaProvides(key, rows)
	if _, ok := cachedEditDeltaProvides(key); ok {
		t.Fatal("fixture precondition: a key-only admission ignored the recorded token")
	}
	installEditDeltaStackCache(graph.NewDeltaWriter(base, nil), base, s)
	if editDeltaKeyInvalidated(key) {
		t.Fatal("the installer kept a live store's token recorded closed")
	}
	if editDeltaStackEntryCount() == 0 {
		t.Fatal("the installer refused a live store at a reused address")
	}
	storeEditDeltaProvides(key, rows)
	if _, ok := cachedEditDeltaProvides(key); !ok {
		t.Fatal("a key-only admission refused a live store after its installer ran")
	}

	closed := openInvalidatedKeysTestStore(t, "closing")
	invalidatedKeysTestClose(t, closed)
	if editDeltaStoreLive(closed) {
		t.Fatal("a closed store was reported live")
	}
	closedKey, _ := editDeltaBaseCacheKey(base, closed)
	if !editDeltaKeyInvalidated(closedKey) {
		t.Fatal("checking a closed store cleared its token")
	}
}

// reusableTestCore is a store core whose address a later store reuses: the
// same pointer, so the same token, reports Closed for the old store and live
// for the new one.
type reusableTestCore struct{ closed atomic.Bool }

func (c *reusableTestCore) Closed() bool { return c.closed.Load() }

type reusableTestStore struct{ core *reusableTestCore }

func (s reusableTestStore) CoreIdentity() any { return s.core }
func (s reusableTestStore) Closed() bool      { return s.core.Closed() }

func editDeltaGenRecordCount() int {
	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	return editDeltaInvalidated.retired.len() + editDeltaInvalidated.epochFloor.len()
}

func injectEditDeltaGenRecord(token string, gen int64) {
	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	editDeltaInvalidated.retired.put(editDeltaStoreGen{token, gen}, struct{}{}, editDeltaMaxRetiredGenerations)
}

// Store closure is terminal for its generation records. A retirement or
// correction delivered after the close records nothing, even once the bounded
// closed set dropped the token, and a later store at the reused address
// inherits no generation record: neither through its first installer nor
// through its own first generation event.
func TestEditDeltaStoreClosureTerminalForGenerationRecords(t *testing.T) {
	resetEditDeltaInvalidated()
	t.Cleanup(resetEditDeltaInvalidated)
	lateEvents := func(core any) {
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: 1, Kind: store_sqlite.GenerationInvalidationRetired})
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: 2, NewEpoch: 3, Kind: store_sqlite.GenerationInvalidationEpochAdvanced})
	}

	t.Run("RealStoreLateEvent", func(t *testing.T) {
		resetEditDeltaInvalidated()
		s := openInvalidatedKeysTestStore(t, "late")
		core := s.CoreIdentity()
		invalidatedKeysTestClose(t, s)
		lateEvents(core)
		if n := editDeltaGenRecordCount(); n != 0 {
			t.Fatalf("generation events after the store closed left %d records", n)
		}
		// The core itself says it closed once the bounded set drops its token.
		for range editDeltaMaxClosedStores {
			markEditDeltaStoreClosed(new(int))
		}
		lateEvents(core)
		if n := editDeltaGenRecordCount(); n != 0 {
			t.Fatalf("generation events for a closed store whose token was dropped left %d records", n)
		}
	})

	core := &reusableTestCore{}
	store := reusableTestStore{core}
	token := editDeltaStoreToken(core)
	key := func(gens string) string { return token + "\x00*\x00\x00\x00" + gens }
	closeOld := func() {
		core.closed.Store(true)
		markEditDeltaStoreClosed(core)
	}

	t.Run("LateEventThenReuse", func(t *testing.T) {
		resetEditDeltaInvalidated()
		closeOld()
		lateEvents(core)
		if n := editDeltaGenRecordCount(); n != 0 {
			t.Fatalf("generation events after the store closed left %d records", n)
		}
		core.closed.Store(false)
		if !editDeltaStoreLive(store) {
			t.Fatal("a live store at a reused address was refused")
		}
		for _, gens := range []string{"1", "2", "2.0"} {
			if editDeltaKeyInvalidated(key(gens)) {
				t.Errorf("the reused address inherited the closed store's records: key %q invalidated", gens)
			}
		}
	})

	t.Run("LateEventAfterClosedTokenDropped", func(t *testing.T) {
		resetEditDeltaInvalidated()
		closeOld()
		for range editDeltaMaxClosedStores {
			markEditDeltaStoreClosed(new(int))
		}
		if editDeltaKeyInvalidated(key("9")) {
			t.Fatal("fixture precondition: the closed token was not dropped")
		}
		lateEvents(core)
		if n := editDeltaGenRecordCount(); n != 0 {
			t.Fatalf("generation events for a closed core whose token was dropped left %d records", n)
		}
	})

	t.Run("UnknownCoreLateEvent", func(t *testing.T) {
		resetEditDeltaInvalidated()
		bare := new(int)
		markEditDeltaStoreClosed(bare)
		lateEvents(bare)
		if n := editDeltaGenRecordCount(); n != 0 {
			t.Fatalf("generation events for a closed token left %d records", n)
		}
	})

	t.Run("ReuseClearsObsoleteRecords", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			reuse func()
			gen1  bool
		}{
			{"Installer", func() {
				if !editDeltaStoreLive(store) {
					t.Fatal("a live store at a reused address was refused")
				}
			}, false},
			{"GenerationEvent", func() {
				handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: 1, Kind: store_sqlite.GenerationInvalidationRetired})
			}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetEditDeltaInvalidated()
				closeOld()
				injectEditDeltaGenRecord(token, 7)
				core.closed.Store(false)
				tc.reuse()
				for gens, want := range map[string]bool{"7": false, "2": false, "1": tc.gen1} {
					if got := editDeltaKeyInvalidated(key(gens)); got != want {
						t.Errorf("key %q invalidated = %v, want %v", gens, got, want)
					}
				}
			})
		}
	})
}

// Each invalidation record set stays bounded, dropping its oldest record.
func TestEditDeltaInvalidationRecordsBounded(t *testing.T) {
	resetEditDeltaInvalidated()
	t.Cleanup(resetEditDeltaInvalidated)
	core := new(int)
	token := editDeltaStoreToken(core)
	for gen := int64(1); gen <= editDeltaMaxRetiredGenerations+8; gen++ {
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: gen, Kind: store_sqlite.GenerationInvalidationRetired})
	}
	for gen := int64(1); gen <= editDeltaMaxEpochFloors+8; gen++ {
		handleEditDeltaGenerationInvalidation(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: gen, NewEpoch: 1, Kind: store_sqlite.GenerationInvalidationEpochAdvanced})
	}
	cores := make([]*int, editDeltaMaxClosedStores+8)
	for i := range cores {
		cores[i] = new(int)
		markEditDeltaStoreClosed(cores[i])
	}
	markEditDeltaStoreClosed(cores[len(cores)-1])

	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	for _, c := range []struct {
		name          string
		n, order, max int
		first, last   bool
	}{
		{"closed", editDeltaInvalidated.closed.len(), len(editDeltaInvalidated.closed.order), editDeltaMaxClosedStores,
			has(editDeltaInvalidated.closed.m, editDeltaStoreToken(cores[0])), has(editDeltaInvalidated.closed.m, editDeltaStoreToken(cores[len(cores)-1]))},
		{"retired", editDeltaInvalidated.retired.len(), len(editDeltaInvalidated.retired.order), editDeltaMaxRetiredGenerations,
			has(editDeltaInvalidated.retired.m, editDeltaStoreGen{token, 1}), has(editDeltaInvalidated.retired.m, editDeltaStoreGen{token, editDeltaMaxRetiredGenerations + 8})},
		{"epochFloor", editDeltaInvalidated.epochFloor.len(), len(editDeltaInvalidated.epochFloor.order), editDeltaMaxEpochFloors,
			has(editDeltaInvalidated.epochFloor.m, editDeltaStoreGen{token, 1}), has(editDeltaInvalidated.epochFloor.m, editDeltaStoreGen{token, editDeltaMaxEpochFloors + 8})},
	} {
		if c.n != c.max || c.order != c.n {
			t.Errorf("%s: records %d / order %d, want %d / %d", c.name, c.n, c.order, c.max, c.max)
		}
		if c.first || !c.last {
			t.Errorf("%s: kept the oldest record (%v) or dropped the newest (%v)", c.name, c.first, !c.last)
		}
	}
}

func has[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// A generation's records invalidate exactly the keys they name: a retired
// generation every key over it, an epoch floor the keys at an older epoch,
// and a materializer forget nothing. An epoch floor only rises, and a store's
// generation records go when it closes.
func TestEditDeltaGenerationRecordsInvalidateTheirKeys(t *testing.T) {
	resetEditDeltaInvalidated()
	t.Cleanup(resetEditDeltaInvalidated)
	core := new(int)
	token := editDeltaStoreToken(core)
	key := func(gens string) string { return token + "\x00*\x00\x00\x00" + gens }
	emit := func(kind store_sqlite.GenerationInvalidationKind, gen int64, epoch uint64, authoritative bool) {
		handleEditDeltaGenerationInvalidationWith(store_sqlite.GenerationInvalidation{StoreCore: core, GenerationID: gen, NewEpoch: epoch, Kind: kind}, authoritative)
	}

	emit(store_sqlite.GenerationInvalidationRetired, 3, 0, false)
	if editDeltaKeyInvalidated(key("3")) {
		t.Fatal("a materializer forget invalidated its generation's keys")
	}
	emit(store_sqlite.GenerationInvalidationRetired, 3, 0, true)
	emit(store_sqlite.GenerationInvalidationEpochAdvanced, 5, 2, true)
	emit(store_sqlite.GenerationInvalidationEpochAdvanced, 5, 1, true)
	for k, want := range map[string]bool{
		key("3"): true, key("2\x003"): true, key("2"): false,
		key("5"): true, key("5.1"): true, key("5.2"): false, key("5.3"): false,
		key("2\x005.1"): true, key("2\x005.2"): false,
	} {
		if got := editDeltaKeyInvalidated(k); got != want {
			t.Errorf("key %q invalidated = %v, want %v", k, got, want)
		}
	}
	other := new(int)
	if editDeltaKeyInvalidated(editDeltaStoreToken(other) + "\x00*\x00\x00\x003") {
		t.Fatal("another store's generation 3 was invalidated")
	}

	markEditDeltaStoreClosed(core)
	editDeltaInvalidated.Lock()
	retired, floors := editDeltaInvalidated.retired.len(), editDeltaInvalidated.epochFloor.len()
	editDeltaInvalidated.Unlock()
	if retired != 0 || floors != 0 {
		t.Fatalf("closing the store kept %d retired and %d epoch-floor records", retired, floors)
	}
	if !editDeltaKeyInvalidated(key("2")) {
		t.Fatal("a closed store's key was not invalidated")
	}
}

// Every edit-delta cache admits nothing for a stack whose generation was
// retired or corrected while the store stays open, and a materializer forget
// refuses nothing.
func TestEditDeltaCacheAdmissionsAfterGenerationInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ev            store_sqlite.GenerationInvalidation
		authoritative bool
		refused       bool
	}{
		{"Retired", store_sqlite.GenerationInvalidation{GenerationID: 1, Kind: store_sqlite.GenerationInvalidationRetired}, true, true},
		{"EpochAdvanced", store_sqlite.GenerationInvalidation{GenerationID: 1, NewEpoch: 1, Kind: store_sqlite.GenerationInvalidationEpochAdvanced}, true, true},
		{"MaterializerForget", store_sqlite.GenerationInvalidation{GenerationID: 1, Kind: store_sqlite.GenerationInvalidationRetired}, false, false},
		{"OtherGeneration", store_sqlite.GenerationInvalidation{GenerationID: 2, Kind: store_sqlite.GenerationInvalidationRetired}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAllEditDeltaStackCaches()
			t.Cleanup(resetAllEditDeltaStackCaches)
			store := openInvalidatedKeysTestStore(t, "gen")
			ev := tc.ev
			ev.StoreCore = store.CoreIdentity()
			handleEditDeltaGenerationInvalidationWith(ev, tc.authoritative)
			admitEveryEditDeltaCache(t, store)
			got := countEditDeltaCaches()
			if tc.refused {
				if got != (editDeltaCacheCounts{}) {
					t.Fatalf("admissions over an invalidated generation left entries: %+v", got)
				}
				if stats := EditDeltaCacheStats(); stats.UsedBytes != 0 || stats.Stacks != 0 {
					t.Fatalf("an invalidated generation holds edit-delta budget: %+v", stats)
				}
				return
			}
			for name, n := range map[string]int{
				"stacks": got.stacks, "provides": got.provides, "deps": got.deps, "belowRows": got.belowRows,
				"paramIndex": got.paramIndex, "contracts": got.contracts, "inventories": got.inventories,
				"ownership": got.ownership, "fingerprints": got.fingerprints, "prewarm": got.prewarm,
			} {
				if n == 0 {
					t.Fatalf("%s was refused: %+v", name, got)
				}
			}
		})
	}
}

// blockingRecordedGraph parks GetFileNodes until released, so a below-row
// cache miss can be held in its unlocked read across an invalidation.
type blockingRecordedGraph struct {
	recordedGraph
	entered chan struct{}
	release chan struct{}
}

func (b blockingRecordedGraph) GetFileNodes(path string) []*graph.Node {
	close(b.entered)
	<-b.release
	return b.recordedGraph.GetFileNodes(path)
}

// A below-row cache miss whose unlocked read spans its generation's
// retirement or correction, with the store still open, neither admits rows
// nor evicts the live entry it would have displaced for headroom.
func TestEditDeltaBelowRowsMissPausedAcrossInvalidation(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "r/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
	g.AddNode(&graph.Node{ID: "r/a.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "r/a.go", RepoPrefix: "r"})
	g.AddEdge(&graph.Edge{From: "r/a.go::A", To: "r/a.go::B", Kind: graph.EdgeCalls, FilePath: "r/a.go"})
	rows := recordedGraph{g}
	cost := estimateBelowRowsBytes("r/a.go", rows.GetFileNodes("r/a.go"), rows.RecordedEdgesAt([]string{"r/a.go"}))

	for _, tc := range []struct {
		name    string
		ev      *store_sqlite.GenerationInvalidation
		refused bool
	}{
		{"NoInvalidation", nil, false},
		{"Retired", &store_sqlite.GenerationInvalidation{GenerationID: 1, Kind: store_sqlite.GenerationInvalidationRetired}, true},
		{"EpochAdvanced", &store_sqlite.GenerationInvalidation{GenerationID: 1, NewEpoch: 1, Kind: store_sqlite.GenerationInvalidationEpochAdvanced}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Room for one path's rows: the second fill must evict the first.
			restore := setEditDeltaCacheMaxBytesForTest(2*cost - 1)
			t.Cleanup(restore)
			t.Cleanup(resetEditDeltaInvalidated)
			store := openInvalidatedKeysTestStore(t, "paused")
			liveKey, ok := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{2}}, store)
			if !ok {
				t.Fatal("fixture precondition: no base-cache key")
			}
			key, _ := editDeltaBaseCacheKey(commitLayerBase{stack: []int64{1}}, store)
			if _, _, ok := (editDeltaBelowRowsSource{key: liveKey, base: rows}).BelowFileRows("r/a.go"); !ok {
				t.Fatal("BelowFileRows returned ok=false")
			}
			if _, ok := cachedEditDeltaBelowRows(liveKey, "r/a.go"); !ok {
				t.Fatal("fixture precondition: the live entry was not kept")
			}

			parked := blockingRecordedGraph{recordedGraph: rows, entered: make(chan struct{}), release: make(chan struct{})}
			done := make(chan bool)
			go func() {
				_, _, ok := (editDeltaBelowRowsSource{key: key, base: parked}).BelowFileRows("r/a.go")
				done <- ok
			}()
			select {
			case <-parked.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the cache miss never reached its read")
			}
			if tc.ev != nil {
				ev := *tc.ev
				ev.StoreCore = store.CoreIdentity()
				handleEditDeltaGenerationInvalidation(ev)
			}
			close(parked.release)
			select {
			case ok := <-done:
				if !ok {
					t.Fatal("the paused miss returned ok=false")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the paused miss never returned")
			}

			_, admitted := cachedEditDeltaBelowRows(key, "r/a.go")
			_, liveKept := cachedEditDeltaBelowRows(liveKey, "r/a.go")
			if tc.refused {
				if admitted {
					t.Fatal("rows read across the invalidation were admitted")
				}
				if !liveKept {
					t.Fatal("the refused fill evicted the live entry")
				}
				if used := EditDeltaCacheStats().UsedBytes; used != cost {
					t.Fatalf("budget used = %d, want the live entry's %d", used, cost)
				}
				return
			}
			if !admitted || liveKept {
				t.Fatalf("fixture precondition: the fill admitted=%v and kept the live entry=%v, want it admitted by evicting the live entry", admitted, liveKept)
			}
		})
	}
}
