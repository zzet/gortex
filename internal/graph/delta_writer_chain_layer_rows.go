package graph

import (
	"sync"
	"sync/atomic"
)

// A dirty chain's layers, kept across deltas.
//
// The per-stack caches are kept for the stack below a dirty chain, and every
// delta over the chain composes the chain's layers per read (SetChainGenerations).
// A chain layer is a published generation, immutable until a derived-row
// correction moves its correction epoch: its own rows are the same for every
// delta that stands on it, which a chain of consecutive edits is — each edit's
// delta stands on every layer the edits before it published. Without a kept
// copy each delta re-read each chain layer's adjacency, names and file nodes
// through the generation's projections, about 5 µs per identity per layer.
//
// ChainLayerRows keeps each chain layer's whole rows (the rows a layer with no
// projection is answered from, rowsFor) per generation and correction epoch,
// indexed for the composition's reads. A layer past the per-layer bound is not
// kept: it is read through its projections as before. The caller drops a
// generation that stops being servable (Forget, Retire) or whose correction
// epoch moved (ForgetBeforeEpoch).
//
// A miss loads the layer's rows outside the keeper's lock, so an invalidation
// can land while a load is in flight. Every load is registered while it runs:
// an invalidation that covers its key marks it, and the load is then not
// admitted. The keeper also remembers, per generation, the epoch floor
// ForgetBeforeEpoch set and the generations Retire ended (both bounded), so a
// delta that snapshotted its epochs before the invalidation cannot put the
// old rows back after it. Optional live checks of the epoch (SetEpochCheck)
// and of the owner's liveness (SetLiveCheck) close the window before the
// invalidation is delivered at all.

// ChainLayerRowsDefaultEntries and ChainLayerRowsDefaultRows bound a
// ChainLayerRows: the layers kept, and the node and edge rows they hold
// together. A chain is at most 16 layers while a fold runs; the rows bound is
// about 150 MB at the 500 bytes a decoded row takes.
const (
	ChainLayerRowsDefaultEntries = 64
	ChainLayerRowsDefaultRows    = 300_000
	// chainLayerRowsMaxPerLayer is the most rows one kept layer may hold.
	chainLayerRowsMaxPerLayer = 60_000
	// chainLayerRowsMaxRetired is the most retired generations remembered;
	// the oldest is forgotten past it.
	chainLayerRowsMaxRetired = 4096
	// chainLayerRowsMaxMinEpochs is the most per-generation epoch floors
	// remembered; the oldest is forgotten past it.
	chainLayerRowsMaxMinEpochs = 4096
)

type chainLayerKey struct {
	generation int64
	epoch      uint64
}

// chainLayerLoad is one miss loading outside the keeper's lock; an
// invalidation that covers its key marks it invalidated.
type chainLayerLoad struct {
	key         chainLayerKey
	invalidated bool
}

// ChainLayerRows keeps immutable chain layers' rows across deltas.
type ChainLayerRows struct {
	mu         sync.Mutex
	maxEntries int
	maxRows    int
	entries    map[chainLayerKey]*layerRows
	order      []chainLayerKey // least recently used first
	rows       int
	hits       int
	loads      int
	declined   int
	tooLarge   map[chainLayerKey]struct{}

	closed        bool
	minEpoch      map[int64]uint64 // per generation, the lowest admissible epoch
	minEpochOrder []int64          // generations in minEpoch, oldest first
	retired       map[int64]struct{}
	retiredOrder  []int64 // generations in retired, oldest first
	inflight      map[*chainLayerLoad]struct{}
	epochCheck    atomic.Pointer[func(int64) uint64]
	liveCheck     atomic.Pointer[func() bool]
}

// NewChainLayerRows returns an empty keeper bounded to maxEntries layers and
// maxRows rows (defaults for non-positive bounds).
func NewChainLayerRows(maxEntries, maxRows int) *ChainLayerRows {
	if maxEntries <= 0 {
		maxEntries = ChainLayerRowsDefaultEntries
	}
	if maxRows <= 0 {
		maxRows = ChainLayerRowsDefaultRows
	}
	return &ChainLayerRows{
		maxEntries: maxEntries, maxRows: maxRows,
		entries:  make(map[chainLayerKey]*layerRows),
		tooLarge: make(map[chainLayerKey]struct{}),
	}
}

// SetEpochCheck installs a live correction-epoch source: a key is admitted
// (hit or load) only while its epoch is at least fn(generation). fn must not
// block, take locks ordered against the keeper's invalidation callers, or
// call back into the keeper; it runs outside the keeper's lock. A nil fn
// removes the check.
func (c *ChainLayerRows) SetEpochCheck(fn func(generation int64) uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if fn == nil {
		c.epochCheck.Store(nil)
		return
	}
	c.epochCheck.Store(&fn)
}

// SetLiveCheck installs the liveness of what the keeper's rows come from (its
// store): nothing is admitted, hit or load, while fn reports false. Like the
// epoch check, fn must not block, take locks ordered against the keeper's
// invalidation callers, or call back into the keeper; it runs outside the
// keeper's lock. A nil fn removes the check.
func (c *ChainLayerRows) SetLiveCheck(fn func() bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if fn == nil {
		c.liveCheck.Store(nil)
		return
	}
	c.liveCheck.Store(&fn)
}

// Close drops every kept layer and all invalidation state, rejects every
// load in flight, and makes the keeper admit nothing from then on. The
// cumulative hits, loads and declined counts are kept.
func (c *ChainLayerRows) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.entries = nil
	c.order = nil
	c.tooLarge = nil
	c.minEpoch = nil
	c.minEpochOrder = nil
	c.retired = nil
	c.retiredOrder = nil
	c.rows = 0
	for load := range c.inflight {
		load.invalidated = true
	}
	c.inflight = nil
	c.epochCheck.Store(nil)
	c.liveCheck.Store(nil)
}

// Forget drops every kept epoch of generation and rejects the loads of it in
// flight. Later loads are admitted: Forget is for a generation that may be
// servable again (a failed or canceled open), and keeps the epoch floor
// ForgetBeforeEpoch recorded. Retire is the terminal form.
func (c *ChainLayerRows) Forget(generation int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.forgetLocked(generation)
}

// Retire drops every kept epoch of a generation that will never be servable
// again, rejects the loads of it in flight, and refuses every later load of
// it.
func (c *ChainLayerRows) Retire(generation int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.forgetLocked(generation)
	c.deleteMinEpochLocked(generation)
	c.recordRetiredLocked(generation)
}

func (c *ChainLayerRows) forgetLocked(generation int64) {
	kept := c.order[:0]
	for _, key := range c.order {
		if key.generation == generation {
			c.rows -= len(c.entries[key].nodes) + len(c.entries[key].edges)
			delete(c.entries, key)
			continue
		}
		kept = append(kept, key)
	}
	clear(c.order[len(kept):])
	c.order = kept
	for key := range c.tooLarge {
		if key.generation == generation {
			delete(c.tooLarge, key)
		}
	}
	for load := range c.inflight {
		if load.key.generation == generation {
			load.invalidated = true
		}
	}
}

// ForgetBeforeEpoch drops every kept epoch of generation strictly older than
// minEpoch, including any tooLarge markers for those superseded epochs, and
// refuses to admit any epoch older than minEpoch from then on, in flight or
// not.
func (c *ChainLayerRows) ForgetBeforeEpoch(generation int64, minEpoch uint64) {
	if c == nil || minEpoch == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	kept := c.order[:0]
	for _, key := range c.order {
		if key.generation == generation && key.epoch < minEpoch {
			c.rows -= len(c.entries[key].nodes) + len(c.entries[key].edges)
			delete(c.entries, key)
			continue
		}
		kept = append(kept, key)
	}
	clear(c.order[len(kept):])
	c.order = kept
	for key := range c.tooLarge {
		if key.generation == generation && key.epoch < minEpoch {
			delete(c.tooLarge, key)
		}
	}
	for load := range c.inflight {
		if load.key.generation == generation && load.key.epoch < minEpoch {
			load.invalidated = true
		}
	}
	c.recordMinEpochLocked(generation, minEpoch)
}

// canAdmitLocked reports whether key may be served or admitted under the
// keeper's own invalidation state.
func (c *ChainLayerRows) canAdmitLocked(key chainLayerKey) bool {
	if c.closed {
		return false
	}
	if _, gone := c.retired[key.generation]; gone {
		return false
	}
	if floor, ok := c.minEpoch[key.generation]; ok && key.epoch < floor {
		return false
	}
	return true
}

// stale reports whether the live checks refuse key: the owner is no longer
// live (SetLiveCheck), or key's epoch is behind its generation's current
// correction epoch (SetEpochCheck). It runs outside c.mu.
func (c *ChainLayerRows) stale(key chainLayerKey) bool {
	if live := c.liveCheck.Load(); live != nil && !(*live)() {
		return true
	}
	fn := c.epochCheck.Load()
	if fn == nil {
		return false
	}
	return key.epoch < (*fn)(key.generation)
}

func (c *ChainLayerRows) recordRetiredLocked(generation int64) {
	if _, ok := c.retired[generation]; ok {
		return
	}
	if c.retired == nil {
		c.retired = make(map[int64]struct{})
	}
	c.retired[generation] = struct{}{}
	c.retiredOrder = append(c.retiredOrder, generation)
	if len(c.retiredOrder) > chainLayerRowsMaxRetired {
		delete(c.retired, c.retiredOrder[0])
		c.retiredOrder = shiftOldest(c.retiredOrder)
	}
}

func (c *ChainLayerRows) recordMinEpochLocked(generation int64, minEpoch uint64) {
	if _, gone := c.retired[generation]; gone {
		return
	}
	if floor, ok := c.minEpoch[generation]; ok {
		if minEpoch > floor {
			c.minEpoch[generation] = minEpoch
		}
		return
	}
	if c.minEpoch == nil {
		c.minEpoch = make(map[int64]uint64)
	}
	c.minEpoch[generation] = minEpoch
	c.minEpochOrder = append(c.minEpochOrder, generation)
	if len(c.minEpochOrder) > chainLayerRowsMaxMinEpochs {
		delete(c.minEpoch, c.minEpochOrder[0])
		c.minEpochOrder = shiftOldest(c.minEpochOrder)
	}
}

func (c *ChainLayerRows) deleteMinEpochLocked(generation int64) {
	if _, ok := c.minEpoch[generation]; !ok {
		return
	}
	delete(c.minEpoch, generation)
	for i, g := range c.minEpochOrder {
		if g == generation {
			copy(c.minEpochOrder[i:], c.minEpochOrder[i+1:])
			c.minEpochOrder[len(c.minEpochOrder)-1] = 0
			c.minEpochOrder = c.minEpochOrder[:len(c.minEpochOrder)-1]
			return
		}
	}
}

// shiftOldest drops order's first element in place, keeping its backing
// array so a full bounded list allocates nothing more.
func shiftOldest(order []int64) []int64 {
	copy(order, order[1:])
	order[len(order)-1] = 0
	return order[:len(order)-1]
}

// Stats reports the kept layers, their rows, and the reads served from and
// loaded into the keeper.
func (c *ChainLayerRows) Stats() (layers, rows, hits, loads int) {
	if c == nil {
		return 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.rows, c.hits, c.loads
}

// Counters reports the kept layers and rows, and the reads served (hits),
// loaded (loads) and declined over the per-layer bound, cumulative.
func (c *ChainLayerRows) Counters() (layers, rows, hits, loads, declined int) {
	if c == nil {
		return 0, 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.rows, c.hits, c.loads, c.declined
}

// Holds reports whether a generation's rows are kept at epoch.
func (c *ChainLayerRows) Holds(generation int64, epoch uint64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[chainLayerKey{generation, epoch}]
	return ok
}

// get returns the kept rows of key, loading them from l on a miss; false when
// the layer is past the per-layer bound, when key is invalidated (Forget,
// Retire, ForgetBeforeEpoch, Close, or the live epoch and liveness checks)
// before or while it loads, or on a nil keeper. The caller then reads the
// layer directly.
func (c *ChainLayerRows) get(key chainLayerKey, l OverlayLayerReader) (*layerRows, bool) {
	if c == nil || c.stale(key) {
		return nil, false
	}
	c.mu.Lock()
	if !c.canAdmitLocked(key) {
		c.mu.Unlock()
		return nil, false
	}
	if rows, ok := c.entries[key]; ok {
		c.hits++
		c.touchLocked(key)
		c.mu.Unlock()
		return rows, true
	}
	if _, big := c.tooLarge[key]; big {
		c.declined++
		c.mu.Unlock()
		return nil, false
	}
	load := &chainLayerLoad{key: key}
	if c.inflight == nil {
		c.inflight = make(map[*chainLayerLoad]struct{})
	}
	c.inflight[load] = struct{}{}
	c.mu.Unlock()

	cleaned := false
	defer func() {
		if !cleaned {
			c.mu.Lock()
			delete(c.inflight, load)
			c.mu.Unlock()
		}
	}()
	rows := &layerRows{}
	for n := range l.Nodes() {
		if n != nil {
			rows.nodes = append(rows.nodes, n)
		}
		if len(rows.nodes) > chainLayerRowsMaxPerLayer {
			break
		}
	}
	if len(rows.nodes) <= chainLayerRowsMaxPerLayer {
		for e := range l.Edges() {
			if e != nil {
				rows.edges = append(rows.edges, e)
			}
			if len(rows.nodes)+len(rows.edges) > chainLayerRowsMaxPerLayer {
				break
			}
		}
	}
	size := len(rows.nodes) + len(rows.edges)
	staleNow := c.stale(key)

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, load)
	cleaned = true
	if load.invalidated || staleNow || !c.canAdmitLocked(key) {
		return nil, false
	}
	if size > chainLayerRowsMaxPerLayer || size > c.maxRows {
		c.tooLarge[key] = struct{}{}
		c.declined++
		return nil, false
	}
	if kept, ok := c.entries[key]; ok {
		c.touchLocked(key)
		return kept, true
	}
	rows.index()
	rows.indexForChain()
	c.loads++
	c.entries[key] = rows
	c.order = append(c.order, key)
	c.rows += size
	for len(c.order) > 0 && (len(c.order) > c.maxEntries || c.rows > c.maxRows) {
		oldest := c.order[0]
		c.order = c.order[1:]
		c.rows -= len(c.entries[oldest].nodes) + len(c.entries[oldest].edges)
		delete(c.entries, oldest)
	}
	return rows, true
}

func (c *ChainLayerRows) touchLocked(key chainLayerKey) {
	for i, k := range c.order {
		if k == key {
			c.order = append(append(c.order[:i:i], c.order[i+1:]...), key)
			return
		}
	}
}

// indexForChain adds the indexes the chain's reads use: nodes by name and by
// file, edges by the file they are recorded at.
func (r *layerRows) indexForChain() {
	r.byName = make(map[string][]*Node)
	r.byNodeFile = make(map[string][]*Node)
	for _, n := range r.nodes {
		if n.Name != "" {
			r.byName[n.Name] = append(r.byName[n.Name], n)
		}
		r.byNodeFile[n.FilePath] = append(r.byNodeFile[n.FilePath], n)
	}
	r.byEdgeFile = make(map[string][]*Edge)
	for _, e := range r.edges {
		r.byEdgeFile[e.FilePath] = append(r.byEdgeFile[e.FilePath], e)
	}
}

// ChainLayerRowsKeeper is the keeper SetChainLayerRows installed, nil when
// none.
func (dw *DeltaWriter) ChainLayerRowsKeeper() *ChainLayerRows { return dw.chainRows }

// SetChainLayerRows installs the keeper chain layers are read through.
func (dw *DeltaWriter) SetChainLayerRows(c *ChainLayerRows) { dw.chainRows = c }

// chainRowsFor returns a chain layer's kept rows: false for a layer that is
// not one of the chain's (SetChainGenerations), with no keeper installed, or
// past the per-layer bound.
func (dw *DeltaWriter) chainRowsFor(l OverlayLayerReader) (*layerRows, bool) {
	if dw.chainRows == nil || len(dw.chainGens) == 0 || l == OverlayLayerReader(dw.layer) {
		return nil, false
	}
	id, ok := l.(GenerationLayerIdentity)
	if !ok {
		return nil, false
	}
	gen := id.GenerationID()
	for j, g := range dw.chainGens {
		if g != gen {
			continue
		}
		var epoch uint64
		if j < len(dw.chainEpochs) {
			epoch = dw.chainEpochs[j]
		}
		return dw.chainRows.get(chainLayerKey{generation: gen, epoch: epoch}, l)
	}
	return nil, false
}

// layerDetachedFileNodes is a layer's nodes at a path it does not cover.
// A layer that serves no detached rows has none composed, kept or not.
func (dw *DeltaWriter) layerDetachedFileNodes(l OverlayLayerReader, path string) []*Node {
	detached, ok := l.(OverlayDetachedNodeReader)
	if !ok {
		return nil
	}
	if rows, ok := dw.chainRowsFor(l); ok {
		if l.HasFile(path) {
			return nil
		}
		return rows.byNodeFile[path]
	}
	return detached.DetachedFileNodes(path)
}

// layerFileNodes is a layer's nodes at a path it covers.
func (dw *DeltaWriter) layerFileNodes(l OverlayLayerReader, path string) []*Node {
	if rows, ok := dw.chainRowsFor(l); ok {
		return rows.byNodeFile[path]
	}
	return l.FileNodes(path)
}

// layerRecordedEdgesAt is a layer's own edges recorded at paths.
func (dw *DeltaWriter) layerRecordedEdgesAt(l OverlayLayerReader, paths []string) []*Edge {
	uniq := UniqueRecordingPaths(paths)
	if rows, ok := dw.chainRowsFor(l); ok {
		var out []*Edge
		for _, p := range uniq {
			out = append(out, rows.byEdgeFile[p]...)
		}
		return out
	}
	if reader, ok := l.(OverlayLayerRecordedEdgeReader); ok {
		return reader.LayerRecordedEdgesAt(uniq)
	}
	want := make(map[string]struct{}, len(uniq))
	for _, p := range uniq {
		want[p] = struct{}{}
	}
	var out []*Edge
	for e := range l.Edges() {
		if e == nil {
			continue
		}
		if _, here := want[e.FilePath]; here {
			out = append(out, e)
		}
	}
	return out
}

// chainRecordedLevel is one chain view level's recorded-edge composition
// (overlaidRecordedEdges) with the layer's own rows read through the delta.
type chainRecordedLevel struct {
	dw   *DeltaWriter
	view *OverlaidView
	base RecordedEdgeReader
}

func (p chainRecordedLevel) RecordedEdgesAt(paths []string) []*Edge {
	uniq := UniqueRecordingPaths(paths)
	if len(uniq) == 0 {
		return nil
	}
	var out []*Edge
	for _, e := range p.base.RecordedEdgesAt(uniq) {
		if p.view.baseEdgeVisible(e) {
			out = append(out, e)
		}
	}
	return append(out, p.dw.layerRecordedEdgesAt(p.view.layer, uniq)...)
}
