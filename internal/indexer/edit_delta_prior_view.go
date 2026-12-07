package indexer

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// A changed file's prior adjacency, kept per stack.
//
// Before re-deriving a changed file the engine reads its prior nodes' in- and
// out-edges (the prior view): through a delta, a composed read of every layer
// for every node of the file, 0.8-1.1 s for config.go on a large store and
// up to 19 s cold. The delta has written nothing when it reads them, so they
// are the stack's rows, the same for every delta over the stack that edits
// the file: they are kept per stack and node identity. Over a dirty chain they
// are kept for the stack below the chain, and the layers above it are
// composed over them per read.

// priorViewLoads counts the identities read through the composition (tests).
var priorViewLoads atomic.Int64

type priorViewLRUElem struct {
	prev, next *priorViewLRUElem
	id         string
	bytes      int64
	gen        uint64
}

type priorAdjacency struct {
	in, out []*graph.Edge
	bytes   int64
	lru     *priorViewLRUElem
}

// editDeltaPriorAfterLocalEvictHook, when non-nil, is invoked in tests
// right after local priorViews eviction releases bytes to editDeltaBudget
// (before TryReserve), enabling deterministic zombie-shell verification.
var editDeltaPriorAfterLocalEvictHook func()

func copyEdges(in []*graph.Edge) []*graph.Edge {
	if in == nil {
		return nil
	}
	out := make([]*graph.Edge, 0, len(in))
	for _, e := range in {
		if e == nil {
			continue
		}
		c := *e
		if e.Meta != nil {
			c.Meta = make(map[string]any, len(e.Meta))
			for k, v := range e.Meta {
				c.Meta[k] = v
			}
		}
		out = append(out, &c)
	}
	return out
}

// editDeltaPriorEdges answers a prior view's adjacency reads for a delta over
// the stack key: from the stack's kept rows while the delta has written
// nothing, reading and keeping the identities not kept yet.
func editDeltaPriorEdges(dw *graph.DeltaWriter, key string) func(ids []string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool) {
	return editDeltaPriorEdgesWithEvict(dw, key, true)
}

func editDeltaPriorEdgesWithEvict(dw *graph.DeltaWriter, key string, allowEvict bool) func(ids []string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool) {
	return func(ids []string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool) {
		if dw == nil || !dw.Untouched() {
			return nil, nil, false
		}
		inBy := make(map[string][]*graph.Edge, len(ids))
		outBy := make(map[string][]*graph.Edge, len(ids))
		seen := make(map[string]struct{}, len(ids))
		var missing []string
		var curPriorBytes int64
		var existedInPhase1 bool

		// Phase 1: read hits without creating shell entries.
		editDeltaStackReg.mu.Lock()
		if editDeltaBudget.Limit() > 0 {
			if entry := editDeltaStackReg.byKey[key]; entry != nil {
				existedInPhase1 = true
				curPriorBytes = entry.priorBytes
				touchStackLRULocked(key)
				for _, id := range ids {
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					if adj, ok := entry.priorViews[id]; ok {
						entry.touchPriorLRULocked(adj.lru)
						if len(adj.in) > 0 {
							inBy[id] = adj.in
						}
						if len(adj.out) > 0 {
							outBy[id] = adj.out
						}
						continue
					}
					missing = append(missing, id)
				}
			} else {
				for _, id := range ids {
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					missing = append(missing, id)
				}
			}
		} else {
			for _, id := range ids {
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				missing = append(missing, id)
			}
		}
		editDeltaStackReg.mu.Unlock()

		// Phase 2: load missing unlocked and populate inBy/outBy unconditionally.
		if len(missing) > 0 {
			priorViewLoads.Add(int64(len(missing)))
			sort.Strings(missing)
			in, inOK := dw.EdgesBelowChainByNodeIDs(missing, true)
			out, outOK := dw.EdgesBelowChainByNodeIDs(missing, false)
			if !inOK || !outOK {
				return nil, nil, false
			}
			for _, id := range missing {
				if len(in[id]) > 0 {
					inBy[id] = in[id]
				}
				if len(out[id]) > 0 {
					outBy[id] = out[id]
				}
			}

			limit := editDeltaBudget.Limit()
			priorMax := perStackMaxBytes(limit) / 4
			remPriorAvail := max(int64(0), priorMax-curPriorBytes)
			if limit > 0 && priorMax > 0 && (allowEvict || (existedInPhase1 && remPriorAvail > 0)) {
				prepared := make([]priorAdjacency, len(missing))
				var admittableCost int64
				var anyEligible bool
				for i, id := range missing {
					inCopy := copyEdges(in[id])
					outCopy := copyEdges(out[id])
					bytes := graph.EstimateMapEntryBytes(len(id)) +
						graph.EstimateEdgesBytes(inCopy) +
						graph.EstimateEdgesBytes(outCopy)
					prepared[i] = priorAdjacency{in: inCopy, out: outCopy, bytes: bytes}
					if bytes <= priorMax && bytes <= limit {
						anyEligible = true
					}
					if bytes <= remPriorAvail && bytes <= limit {
						admittableCost += bytes
						remPriorAvail -= bytes
					}
				}
				if admittableCost > 0 && allowEvict {
					req := min(admittableCost, limit)
					if req > 0 && !editDeltaBudget.HasHeadroom(req) && !editDeltaKeyInvalidated(key) {
						evictEditDeltaForHeadroom(key, key, req, false)
					}
				}

				if anyEligible && (allowEvict || admittableCost > 0) {
					// Phase 3: admit under editDeltaStackReg.mu with intra-stack LRU eviction.
					var detached []*graph.BaseProjectionCache
					editDeltaStackReg.mu.Lock()
					curLimit := editDeltaBudget.Limit()
					curPriorMax := perStackMaxBytes(curLimit) / 4
					entry := editDeltaStackReg.byKey[key]
					if curLimit > 0 && curPriorMax > 0 && (allowEvict || entry != nil) && !editDeltaKeyInvalidated(key) {
						var curGen uint64
						var batchBytes int64
						if entry != nil {
							entry.priorBatchGen++
							curGen = entry.priorBatchGen
						}
						insertPrior := func(id string, adj priorAdjacency) {
							if entry == nil {
								var d []*graph.BaseProjectionCache
								entry, d = getOrCreateStackEntryLocked(key)
								detached = append(detached, d...)
								entry.priorBatchGen++
								curGen = entry.priorBatchGen
							}
							if entry.priorViews == nil {
								entry.priorViews = make(map[string]priorAdjacency)
							}
							elem := &priorViewLRUElem{id: id, bytes: adj.bytes, gen: curGen}
							adj.lru = elem
							entry.priorViews[id] = adj
							entry.pushPriorLRULocked(elem)
							entry.priorBytes += adj.bytes
							batchBytes += adj.bytes
						}
						for i, id := range missing {
							adj := prepared[i]
							if entry != nil && entry.priorViews != nil {
								if _, exists := entry.priorViews[id]; exists {
									continue
								}
							}
							lim := editDeltaBudget.Limit()
							curPriorMax = perStackMaxBytes(lim) / 4
							if lim <= 0 || curPriorMax <= 0 {
								break
							}
							if adj.bytes > curPriorMax || adj.bytes > lim {
								continue
							}
							curPrior := int64(0)
							if entry != nil {
								curPrior = entry.priorBytes
							}
							if curPrior-(curPriorMax-adj.bytes) <= 0 && editDeltaBudget.TryReserve(adj.bytes) {
								insertPrior(id, adj)
								continue
							}
							if !allowEvict || entry == nil {
								continue
							}
							evictable := max(int64(0), entry.priorBytes-batchBytes)
							if entry.priorBytes-(curPriorMax-adj.bytes) > evictable {
								continue
							}
							if editDeltaBudget.Used()-(lim-adj.bytes) > evictable {
								continue
							}
							var freed int64
							for entry.priorBytes-(curPriorMax-adj.bytes) > 0 {
								f, ok := entry.popOldestPriorLocked(curGen)
								if !ok {
									break
								}
								freed += f
							}
							if freed > 0 {
								editDeltaBudget.Release(freed)
								if hook := editDeltaPriorAfterLocalEvictHook; hook != nil {
									hook()
								}
							}
							lim = editDeltaBudget.Limit()
							curPriorMax = perStackMaxBytes(lim) / 4
							if lim <= 0 || curPriorMax <= 0 || adj.bytes > lim || adj.bytes > curPriorMax {
								continue
							}
							reserved := false
							if entry.priorBytes-(curPriorMax-adj.bytes) <= 0 && editDeltaBudget.TryReserve(adj.bytes) {
								reserved = true
							}
							for step := 0; step < 8 && !reserved; step++ {
								stepLim := editDeltaBudget.Limit()
								stepPriorMax := perStackMaxBytes(stepLim) / 4
								if stepLim <= 0 || stepPriorMax <= 0 || adj.bytes > stepLim || adj.bytes > stepPriorMax {
									break
								}
								globalNeed := editDeltaBudget.Used() - (stepLim - adj.bytes)
								localNeed := entry.priorBytes - (stepPriorMax - adj.bytes)
								need := max(globalNeed, localNeed)
								if need <= 0 {
									if editDeltaBudget.TryReserve(adj.bytes) {
										reserved = true
										break
									}
									continue
								}
								remEvict := max(int64(0), entry.priorBytes-batchBytes)
								if need > remEvict {
									break
								}
								var stepFreed int64
								for stepFreed < need {
									f, ok := entry.popOldestPriorLocked(curGen)
									if !ok {
										break
									}
									stepFreed += f
								}
								if stepFreed == 0 {
									break
								}
								editDeltaBudget.Release(stepFreed)
								if entry.priorBytes-(stepPriorMax-adj.bytes) <= 0 && editDeltaBudget.TryReserve(adj.bytes) {
									reserved = true
									break
								}
							}
							if !reserved {
								continue
							}
							insertPrior(id, adj)
						}
						if entry != nil {
							if entry.isEmpty() {
								delete(editDeltaStackReg.byKey, key)
								removeStackKeyFromLRULocked(key)
							} else {
								touchStackLRULocked(key)
							}
						}
					}
					editDeltaStackReg.mu.Unlock()
					for _, b := range detached {
						b.Detach()
					}
				}
			}
		}

		// The overlay copies every row it serves and composes dirty-chain layers.
		return dw.OverlayEdgesAboveChain(ids, inBy, true), dw.OverlayEdgesAboveChain(ids, outBy, false), true
	}
}

// priorEdgesSources maps a delta's store to its prior adjacency source.
var priorEdgesSources sync.Map // graph.Store -> func([]string) (in, out, ok)

func setPriorEdgesSource(g graph.Store, source func([]string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool)) {
	if source == nil {
		priorEdgesSources.Delete(g)
		return
	}
	priorEdgesSources.Store(g, source)
}

func priorEdgesSourceOf(g graph.Store) func([]string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool) {
	if g == nil {
		return nil
	}
	source, ok := priorEdgesSources.Load(g)
	if !ok {
		return nil
	}
	return source.(func([]string) (map[string][]*graph.Edge, map[string][]*graph.Edge, bool))
}
