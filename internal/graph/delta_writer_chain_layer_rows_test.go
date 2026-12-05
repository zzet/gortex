package graph

import (
	"iter"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// detachedChainLayer is a published chain layer that carries a node at a
// path it does not cover (a restated identity), as a generation layer's
// mask-backed rows at an unclaimed path do.
type detachedChainLayer struct {
	*OverlayLayer
	generation int64
	detached   *Node
}

func (l *detachedChainLayer) GenerationID() int64 { return l.generation }

func (l *detachedChainLayer) OwnsNodeIdentity(id string) bool {
	return id == l.detached.ID || l.OverlayLayer.OwnsNodeIdentity(id)
}

func (l *detachedChainLayer) NodeByID(id string) *Node {
	if id == l.detached.ID {
		return l.detached
	}
	return l.OverlayLayer.NodeByID(id)
}

func (l *detachedChainLayer) Nodes() iter.Seq[*Node] {
	return func(yield func(*Node) bool) {
		if !yield(l.detached) {
			return
		}
		for n := range l.OverlayLayer.Nodes() {
			if !yield(n) {
				return
			}
		}
	}
}

func (l *detachedChainLayer) DetachedFileNodes(filePath string) []*Node {
	if filePath == l.detached.FilePath {
		return []*Node{l.detached}
	}
	return nil
}

func (l *detachedChainLayer) DetachedNodeSummaries() iter.Seq[*Node] {
	return func(yield func(*Node) bool) { yield(l.detached) }
}

func (l *detachedChainLayer) DetachedRepoNodes(repoPrefix string) []*Node {
	if l.detached.RepoPrefix == repoPrefix {
		return []*Node{l.detached}
	}
	return nil
}

// A chain layer's node at a path it does not cover is served from its kept
// rows exactly as the layer itself serves it.
func TestChainLayerRowsServeADetachedNode(t *testing.T) {
	base := New()
	base.AddNode(&Node{ID: "r/a.go", Kind: KindFile, Name: "a.go", FilePath: "r/a.go", RepoPrefix: "r"})
	base.AddNode(&Node{ID: "r/a.go::A", Kind: KindFunction, Name: "A", FilePath: "r/a.go", RepoPrefix: "r"})
	base.AddNode(&Node{ID: "r/b.go", Kind: KindFile, Name: "b.go", FilePath: "r/b.go", RepoPrefix: "r"})
	chain := &detachedChainLayer{OverlayLayer: NewOverlayLayer(), generation: 7,
		detached: &Node{ID: "r/a.go::Restated", Kind: KindFunction, Name: "Restated", FilePath: "r/a.go", RepoPrefix: "r"}}
	chain.MarkFile("r/b.go", false)
	chain.AddNode("r/b.go", &Node{ID: "r/b.go", Kind: KindFile, Name: "b.go", FilePath: "r/b.go", RepoPrefix: "r"})
	below := NewOverlaidViewWithLayer(base, chain)

	render := func(m map[string][]*Node) []string {
		var out []string
		for p, nodes := range m {
			for _, n := range nodes {
				out = append(out, p+"="+n.ID)
			}
		}
		sort.Strings(out)
		return out
	}
	plain := NewDeltaWriter(below, nil)
	want := render(plain.GetFileNodesByPaths([]string{"r/a.go", "r/b.go"}))
	keeper := NewChainLayerRows(0, 0)
	for i := 0; i < 2; i++ {
		cached := NewDeltaWriter(below, nil)
		cached.SetBaseProjectionCache(NewBaseProjectionCache())
		cached.SetChainGenerations([]int64{7}, []uint64{0})
		cached.SetChainLayerRows(keeper)
		got := render(cached.GetFileNodesByPaths([]string{"r/a.go", "r/b.go"}))
		if len(got) != len(want) {
			t.Fatalf("read %d: %v, want %v", i, got, want)
		}
		for j := range got {
			if got[j] != want[j] {
				t.Fatalf("read %d: %v, want %v", i, got, want)
			}
		}
		kinds := []NodeKind{KindFunction}
		gotKinds := cached.NodesInFilesByKind([]string{"r/a.go"}, kinds)
		wantKinds := plain.NodesInFilesByKind([]string{"r/a.go"}, kinds)
		if len(gotKinds) != len(wantKinds) {
			t.Fatalf("read %d: %d functions at a.go, want %d", i, len(gotKinds), len(wantKinds))
		}
	}
	if !keeper.Holds(7, 0) {
		t.Fatal("the chain layer was not kept")
	}
	found := false
	for _, line := range want {
		if line == "r/a.go=r/a.go::Restated" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fixture precondition: the uncached read does not serve the detached node: %v", want)
	}
}

// blockingChainLayer is a chain layer whose row scan parks until release is
// closed, so a test can invalidate its generation while a keeper load of it
// is in flight. entered is closed when the scan starts.
type blockingChainLayer struct {
	*OverlayLayer
	generation int64
	entered    chan struct{}
	release    chan struct{}
	once       sync.Once
}

func newBlockingChainLayer(generation int64, nodes int) *blockingChainLayer {
	return &blockingChainLayer{
		OverlayLayer: chainRowsTestLayer(nodes),
		generation:   generation,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
}

func (l *blockingChainLayer) GenerationID() int64 { return l.generation }

func (l *blockingChainLayer) Nodes() iter.Seq[*Node] {
	return func(yield func(*Node) bool) {
		l.once.Do(func() { close(l.entered) })
		<-l.release
		for n := range l.OverlayLayer.Nodes() {
			if !yield(n) {
				return
			}
		}
	}
}

// panickingChainLayer is a chain layer whose row scan panics.
type panickingChainLayer struct{ *OverlayLayer }

func (l *panickingChainLayer) Nodes() iter.Seq[*Node] {
	return func(func(*Node) bool) { panic("chain layer scan failed") }
}

// chainRowsTestLayer is a layer of n function nodes in r/a.go.
func chainRowsTestLayer(n int) *OverlayLayer {
	l := NewOverlayLayer()
	for i := 0; i < n; i++ {
		name := "Fn" + string(rune('A'+i))
		l.AddNode("r/a.go", &Node{ID: "r/a.go::" + name, Kind: KindFunction, Name: name, FilePath: "r/a.go", RepoPrefix: "r"})
	}
	return l
}

type chainRowsGetResult struct {
	rows *layerRows
	ok   bool
}

// startParkedGet runs keeper.get(key, l) on another goroutine and returns once
// the load is parked inside l's scan, with its load registered in flight.
func startParkedGet(t *testing.T, keeper *ChainLayerRows, key chainLayerKey, l *blockingChainLayer) <-chan chainRowsGetResult {
	t.Helper()
	done := make(chan chainRowsGetResult, 1)
	go func() {
		rows, ok := keeper.get(key, l)
		done <- chainRowsGetResult{rows, ok}
	}()
	awaitEntered(t, l)
	return done
}

func awaitEntered(t *testing.T, l *blockingChainLayer) {
	t.Helper()
	select {
	case <-l.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the layer scan never started")
	}
}

func awaitGet(t *testing.T, done <-chan chainRowsGetResult) chainRowsGetResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("the keeper load never finished")
		return chainRowsGetResult{}
	}
}

func inflightLoads(c *ChainLayerRows) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inflight)
}

func tooLargeHas(c *ChainLayerRows, key chainLayerKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.tooLarge[key]
	return ok
}

func minEpochOf(c *ChainLayerRows, generation int64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.minEpoch[generation]
}

// A load in flight when ForgetBeforeEpoch supersedes its epoch is not
// admitted, nor is a later load at the superseded epoch; the new epoch and
// other generations still load, and the epoch floor never moves down.
func TestChainLayerRowsRejectsInFlightLoadOnForgetBeforeEpoch(t *testing.T) {
	keeper := NewChainLayerRows(0, 0)
	blocking := newBlockingChainLayer(7, 2)
	done := startParkedGet(t, keeper, chainLayerKey{generation: 7, epoch: 0}, blocking)
	if got := inflightLoads(keeper); got != 1 {
		t.Fatalf("fixture precondition: %d loads in flight, want 1", got)
	}
	keeper.ForgetBeforeEpoch(7, 1)
	close(blocking.release)
	r := awaitGet(t, done)
	if r.ok || r.rows != nil {
		t.Fatal("the load in flight across ForgetBeforeEpoch was admitted")
	}
	if keeper.Holds(7, 0) {
		t.Fatal("the superseded epoch is kept")
	}
	if layers, rows, hits, loads, declined := keeper.Counters(); layers|rows|hits|loads|declined != 0 {
		t.Fatalf("counters %d %d %d %d %d after a rejected load, want all 0", layers, rows, hits, loads, declined)
	}
	if got := inflightLoads(keeper); got != 0 {
		t.Fatalf("%d loads still registered in flight", got)
	}
	if tooLargeHas(keeper, chainLayerKey{7, 0}) {
		t.Fatal("the rejected load left a tooLarge marker")
	}

	if _, ok := keeper.get(chainLayerKey{7, 0}, chainRowsTestLayer(1)); ok || keeper.Holds(7, 0) {
		t.Fatal("a load at the superseded epoch started after ForgetBeforeEpoch was admitted")
	}
	if _, ok := keeper.get(chainLayerKey{7, 1}, chainRowsTestLayer(1)); !ok || !keeper.Holds(7, 1) {
		t.Fatal("the current epoch was not admitted")
	}
	if _, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); !ok || !keeper.Holds(8, 0) {
		t.Fatal("an unrelated generation was not admitted")
	}

	keeper.ForgetBeforeEpoch(7, 0)
	if got := minEpochOf(keeper, 7); got != 1 {
		t.Fatalf("ForgetBeforeEpoch(7, 0) moved the floor to %d, want 1", got)
	}
	keeper.ForgetBeforeEpoch(7, 2)
	keeper.ForgetBeforeEpoch(7, 1)
	if got := minEpochOf(keeper, 7); got != 2 {
		t.Fatalf("an out-of-order ForgetBeforeEpoch moved the floor to %d, want 2", got)
	}
	keeper.mu.Lock()
	tracked := len(keeper.minEpochOrder)
	keeper.mu.Unlock()
	if tracked != 1 {
		t.Fatalf("generation 7 tracked %d times in minEpochOrder, want 1", tracked)
	}
}

// Forget rejects the loads of its generation in flight but lets it load again
// (keeping the epoch floor); Retire rejects them and every later load. Loads
// of other generations are untouched by either.
func TestChainLayerRowsRejectsInFlightLoadOnForgetAndRetire(t *testing.T) {
	t.Run("Forget", func(t *testing.T) {
		keeper := NewChainLayerRows(0, 0)
		keeper.ForgetBeforeEpoch(7, 1)
		blocking7 := newBlockingChainLayer(7, 2)
		blocking8 := newBlockingChainLayer(8, 2)
		done7 := startParkedGet(t, keeper, chainLayerKey{7, 1}, blocking7)
		done8 := startParkedGet(t, keeper, chainLayerKey{8, 0}, blocking8)
		if got := inflightLoads(keeper); got != 2 {
			t.Fatalf("fixture precondition: %d loads in flight, want 2", got)
		}
		keeper.Forget(7)
		close(blocking7.release)
		close(blocking8.release)
		if r := awaitGet(t, done7); r.ok || keeper.Holds(7, 1) {
			t.Fatal("the load of generation 7 in flight across Forget was admitted")
		}
		if r := awaitGet(t, done8); !r.ok || !keeper.Holds(8, 0) {
			t.Fatal("Forget(7) rejected a load of generation 8")
		}
		if _, ok := keeper.get(chainLayerKey{7, 0}, chainRowsTestLayer(1)); ok {
			t.Fatal("Forget dropped generation 7's epoch floor")
		}
		if _, ok := keeper.get(chainLayerKey{7, 1}, chainRowsTestLayer(1)); !ok || !keeper.Holds(7, 1) {
			t.Fatal("Forget refused later loads of a generation that is still live")
		}
	})
	t.Run("Retire", func(t *testing.T) {
		keeper := NewChainLayerRows(0, 0)
		blocking7 := newBlockingChainLayer(7, 2)
		blocking8 := newBlockingChainLayer(8, 2)
		done7 := startParkedGet(t, keeper, chainLayerKey{7, 0}, blocking7)
		done8 := startParkedGet(t, keeper, chainLayerKey{8, 0}, blocking8)
		if got := inflightLoads(keeper); got != 2 {
			t.Fatalf("fixture precondition: %d loads in flight, want 2", got)
		}
		keeper.Retire(7)
		keeper.Retire(7)
		close(blocking7.release)
		close(blocking8.release)
		if r := awaitGet(t, done7); r.ok || keeper.Holds(7, 0) {
			t.Fatal("the load of generation 7 in flight across Retire was admitted")
		}
		keeper.mu.Lock()
		retired, retiredOrder := len(keeper.retired), len(keeper.retiredOrder)
		keeper.mu.Unlock()
		if retired != 1 || retiredOrder != 1 {
			t.Fatalf("retired %d / retiredOrder %d after retiring one generation twice, want 1 / 1", retired, retiredOrder)
		}
		if r := awaitGet(t, done8); !r.ok || !keeper.Holds(8, 0) {
			t.Fatal("Retire(7) rejected a load of generation 8")
		}
		for _, epoch := range []uint64{0, 1} {
			if _, ok := keeper.get(chainLayerKey{7, epoch}, chainRowsTestLayer(1)); ok || keeper.Holds(7, epoch) {
				t.Fatalf("a load of retired generation 7 at epoch %d was admitted", epoch)
			}
		}
	})
}

// A load past the bound that an invalidation overtakes leaves no tooLarge
// marker and is not counted as declined.
func TestChainLayerRowsRejectsInFlightTooLargeOnInvalidation(t *testing.T) {
	key := chainLayerKey{7, 0}
	t.Run("Control", func(t *testing.T) {
		keeper := NewChainLayerRows(0, 1)
		blocking := newBlockingChainLayer(7, 3)
		done := startParkedGet(t, keeper, key, blocking)
		close(blocking.release)
		if r := awaitGet(t, done); r.ok {
			t.Fatal("fixture precondition: a layer past the bound was admitted")
		}
		if _, _, _, _, declined := keeper.Counters(); declined != 1 || !tooLargeHas(keeper, key) {
			t.Fatal("fixture precondition: a layer past the bound was not declined")
		}
	})
	for name, invalidate := range map[string]func(*ChainLayerRows){
		"ForgetBeforeEpoch": func(c *ChainLayerRows) { c.ForgetBeforeEpoch(7, 1) },
		"Forget":            func(c *ChainLayerRows) { c.Forget(7) },
		"Retire":            func(c *ChainLayerRows) { c.Retire(7) },
		"Close":             func(c *ChainLayerRows) { c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			keeper := NewChainLayerRows(0, 1)
			blocking := newBlockingChainLayer(7, 3)
			done := startParkedGet(t, keeper, key, blocking)
			invalidate(keeper)
			close(blocking.release)
			if r := awaitGet(t, done); r.ok || r.rows != nil {
				t.Fatal("an invalidated load past the bound was admitted")
			}
			if tooLargeHas(keeper, key) {
				t.Fatal("an invalidated load left a tooLarge marker")
			}
			if _, _, _, _, declined := keeper.Counters(); declined != 0 {
				t.Fatalf("declined = %d for an invalidated load, want 0", declined)
			}
		})
	}
}

// The live epoch check rejects a stale epoch before any invalidation reaches
// the keeper: a load in flight, a kept hit, but not a newer epoch.
func TestChainLayerRowsEpochCheckRejectsBeforeCallback(t *testing.T) {
	var ep7, ep8 atomic.Uint64
	keeper := NewChainLayerRows(0, 0)
	keeper.SetEpochCheck(func(gen int64) uint64 {
		switch gen {
		case 7:
			return ep7.Load()
		case 8:
			return ep8.Load()
		}
		return 0
	})

	blocking := newBlockingChainLayer(7, 2)
	done := startParkedGet(t, keeper, chainLayerKey{7, 0}, blocking)
	ep7.Store(1)
	close(blocking.release)
	if r := awaitGet(t, done); r.ok || keeper.Holds(7, 0) {
		t.Fatal("a load whose epoch went stale in flight was admitted")
	}
	if _, _, _, loads, _ := keeper.Counters(); loads != 0 {
		t.Fatalf("loads = %d after a stale load, want 0", loads)
	}

	if _, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); !ok || !keeper.Holds(8, 0) {
		t.Fatal("fixture precondition: generation 8 at its current epoch was not admitted")
	}
	ep8.Store(1)
	if rows, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); ok || rows != nil {
		t.Fatal("a kept layer whose epoch went stale was served")
	}
	if _, ok := keeper.get(chainLayerKey{8, 2}, chainRowsTestLayer(1)); !ok {
		t.Fatal("an epoch ahead of the live epoch was refused")
	}

	keeper.SetEpochCheck(nil)
	if keeper.epochCheck.Load() != nil {
		t.Fatal("SetEpochCheck(nil) left a check installed")
	}
	if _, ok := keeper.get(chainLayerKey{7, 0}, chainRowsTestLayer(1)); !ok {
		t.Fatal("generation 7 at epoch 0 was refused with no epoch check and no floor")
	}
}

// Close rejects a load in flight, drops every kept layer and the epoch check,
// keeps the cumulative counts, and turns every later call into a no-op.
func TestChainLayerRowsCloseRejectsInFlightLoadAndClears(t *testing.T) {
	keeper := NewChainLayerRows(0, 0)
	keeper.SetEpochCheck(func(int64) uint64 { return 0 })
	if _, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); !ok {
		t.Fatal("fixture precondition: generation 8 was not admitted")
	}
	blocking := newBlockingChainLayer(7, 2)
	done := startParkedGet(t, keeper, chainLayerKey{7, 0}, blocking)
	keeper.Close()
	close(blocking.release)
	if r := awaitGet(t, done); r.ok || keeper.Holds(7, 0) {
		t.Fatal("the load in flight across Close was admitted")
	}
	if keeper.Holds(8, 0) {
		t.Fatal("Close kept a layer")
	}
	if layers, rows, hits, loads := keeper.Stats(); layers != 0 || rows != 0 || hits != 0 || loads != 1 {
		t.Fatalf("Stats() = %d %d %d %d after Close, want 0 0 0 1", layers, rows, hits, loads)
	}
	if got := inflightLoads(keeper); got != 0 {
		t.Fatalf("%d loads registered in flight after Close", got)
	}
	if keeper.epochCheck.Load() != nil {
		t.Fatal("Close kept the epoch check")
	}

	keeper.Forget(8)
	keeper.Retire(8)
	keeper.ForgetBeforeEpoch(8, 3)
	keeper.SetEpochCheck(func(int64) uint64 { return 0 })
	if keeper.epochCheck.Load() != nil {
		t.Fatal("SetEpochCheck after Close installed a check")
	}
	keeper.mu.Lock()
	allocated := keeper.retired != nil || keeper.minEpoch != nil
	keeper.mu.Unlock()
	if allocated {
		t.Fatal("an invalidation after Close allocated keeper state")
	}
	if _, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); ok || keeper.Holds(8, 0) {
		t.Fatal("a closed keeper admitted a load")
	}

	var nilKeeper *ChainLayerRows
	nilKeeper.Retire(7)
	nilKeeper.Close()
	nilKeeper.SetEpochCheck(func(int64) uint64 { return 0 })
	if rows, ok := nilKeeper.get(chainLayerKey{7, 0}, chainRowsTestLayer(1)); ok || rows != nil {
		t.Fatal("a nil keeper served rows")
	}
}

// The retired and epoch-floor sets stay bounded, and a scan that panics
// leaves no load registered and the keeper usable.
func TestChainLayerRowsBoundedInvalidationStateAndPanicSafety(t *testing.T) {
	keeper := NewChainLayerRows(0, 0)
	for gen := int64(1); gen <= chainLayerRowsMaxRetired+32; gen++ {
		keeper.Retire(gen)
	}
	keeper.Retire(chainLayerRowsMaxRetired + 32)
	const floorBase = 1_000_000
	for i := int64(0); i < chainLayerRowsMaxMinEpochs+32; i++ {
		keeper.ForgetBeforeEpoch(floorBase+i, 1)
	}
	for i := int64(32); i < 64; i++ {
		keeper.ForgetBeforeEpoch(floorBase+i, 2)
	}
	keeper.Retire(floorBase + 40)
	keeper.ForgetBeforeEpoch(floorBase+40, 5)

	keeper.mu.Lock()
	retired, retiredOrder := len(keeper.retired), len(keeper.retiredOrder)
	floors, floorOrder := len(keeper.minEpoch), len(keeper.minEpochOrder)
	_, firstRetired := keeper.retired[1]
	_, lastRetired := keeper.retired[chainLayerRowsMaxRetired+32]
	_, retiredFloor := keeper.minEpoch[floorBase+40]
	updated := keeper.minEpoch[floorBase+50]
	keeper.mu.Unlock()
	if retired > chainLayerRowsMaxRetired || retired != retiredOrder {
		t.Fatalf("retired %d / retiredOrder %d, want equal and at most %d", retired, retiredOrder, chainLayerRowsMaxRetired)
	}
	if floors > chainLayerRowsMaxMinEpochs || floors != floorOrder {
		t.Fatalf("minEpoch %d / minEpochOrder %d, want equal and at most %d", floors, floorOrder, chainLayerRowsMaxMinEpochs)
	}
	if firstRetired || !lastRetired {
		t.Fatalf("retired kept the oldest generation (%v) or dropped the newest (%v)", firstRetired, !lastRetired)
	}
	if retiredFloor {
		t.Fatal("a retired generation kept an epoch floor")
	}
	if updated != 2 {
		t.Fatalf("floor of an updated generation = %d, want 2", updated)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panicking scan did not panic")
			}
		}()
		keeper.get(chainLayerKey{3, 0}, &panickingChainLayer{chainRowsTestLayer(1)})
	}()
	if got := inflightLoads(keeper); got != 0 {
		t.Fatalf("%d loads registered in flight after a panicking scan", got)
	}
	if _, ok := keeper.get(chainLayerKey{floorBase + 50, 2}, chainRowsTestLayer(1)); !ok || !keeper.Holds(floorBase+50, 2) {
		t.Fatal("the keeper did not load after a panicking scan")
	}
}

// A delta reading a chain layer whose load is overtaken by ForgetBeforeEpoch
// answers from the layer itself, and the keeper keeps nothing.
func TestChainLayerRowsDeltaWriterFallbackOnInFlightInvalidation(t *testing.T) {
	keeper := NewChainLayerRows(0, 0)
	blocking := newBlockingChainLayer(7, 0)
	blocking.AddNode("r/a.go", &Node{ID: "r/a.go::ChainFn", Kind: KindFunction, Name: "ChainFn", FilePath: "r/a.go", RepoPrefix: "r"})
	dw := NewDeltaWriter(NewOverlaidViewWithLayer(New(), blocking), nil)
	dw.SetBaseProjectionCache(NewBaseProjectionCache())
	dw.SetChainGenerations([]int64{7}, []uint64{0})
	dw.SetChainLayerRows(keeper)

	done := make(chan []*Node, 1)
	go func() { done <- dw.ChainFileNodesAt("r/a.go", nil) }()
	awaitEntered(t, blocking)
	if got := inflightLoads(keeper); got != 1 {
		t.Fatalf("fixture precondition: %d keeper loads in flight, want 1", got)
	}
	keeper.ForgetBeforeEpoch(7, 1)
	close(blocking.release)
	var nodes []*Node
	select {
	case nodes = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("ChainFileNodesAt never returned")
	}
	found := false
	for _, n := range nodes {
		if n.ID == "r/a.go::ChainFn" {
			found = true
		}
	}
	if !found {
		t.Fatalf("ChainFileNodesAt = %v, want r/a.go::ChainFn from the layer", nodes)
	}
	if keeper.Holds(7, 0) {
		t.Fatal("the superseded chain layer was kept")
	}
}

// The liveness check refuses a load in flight and a kept hit once the owner
// stops being live, admits again while it is live, and is removed by
// SetLiveCheck(nil) and by Close.
func TestChainLayerRowsLiveCheckRejectsAfterOwnerCloses(t *testing.T) {
	var live atomic.Bool
	live.Store(true)
	keeper := NewChainLayerRows(0, 0)
	keeper.SetLiveCheck(live.Load)

	if _, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); !ok || !keeper.Holds(8, 0) {
		t.Fatal("fixture precondition: a live keeper did not admit")
	}
	blocking := newBlockingChainLayer(7, 2)
	done := startParkedGet(t, keeper, chainLayerKey{7, 0}, blocking)
	if got := inflightLoads(keeper); got != 1 {
		t.Fatalf("fixture precondition: %d loads in flight, want 1", got)
	}
	live.Store(false)
	close(blocking.release)
	if r := awaitGet(t, done); r.ok || keeper.Holds(7, 0) {
		t.Fatal("a load in flight when the owner stopped being live was admitted")
	}
	if rows, ok := keeper.get(chainLayerKey{8, 0}, chainRowsTestLayer(1)); ok || rows != nil {
		t.Fatal("a kept layer was served after the owner stopped being live")
	}
	if _, ok := keeper.get(chainLayerKey{9, 0}, chainRowsTestLayer(1)); ok || keeper.Holds(9, 0) {
		t.Fatal("a load started after the owner stopped being live was admitted")
	}
	if _, _, _, loads, declined := keeper.Counters(); loads != 1 || declined != 0 {
		t.Fatalf("loads %d / declined %d after refused loads, want 1 / 0", loads, declined)
	}

	keeper.SetLiveCheck(nil)
	if keeper.liveCheck.Load() != nil {
		t.Fatal("SetLiveCheck(nil) left a check installed")
	}
	if _, ok := keeper.get(chainLayerKey{9, 0}, chainRowsTestLayer(1)); !ok {
		t.Fatal("a keeper with no liveness check refused a load")
	}

	keeper.SetLiveCheck(live.Load)
	keeper.Close()
	if keeper.liveCheck.Load() != nil {
		t.Fatal("Close kept the liveness check")
	}
	keeper.SetLiveCheck(live.Load)
	if keeper.liveCheck.Load() != nil {
		t.Fatal("SetLiveCheck after Close installed a check")
	}
	var nilKeeper *ChainLayerRows
	nilKeeper.SetLiveCheck(live.Load)
}
