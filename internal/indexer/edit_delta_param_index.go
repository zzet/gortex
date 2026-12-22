package indexer

import (
	"maps"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// The dataflow pass's callee parameter index, kept per stack.
//
// Rewriting a changed file's arg_of edges onto parameter nodes reads, for
// every callee the file passes arguments to, the param_of edges into it and
// the parameter nodes — composed through every layer of the stack, 2.5-9 s
// per delta on a large store for a few hundred callees. A callee's parameters
// are declared in the callee's own file, so for a callee outside the delta's
// change set they are the stack's, the same on every delta over it: they are
// kept per stack, and only the change set's callees are read per delta.

// editDeltaParamIndex is one delta's reader of the stack's parameter index.
type editDeltaParamIndex struct {
	key        string
	changed    map[string]struct{} // graph paths of the change set
	allowEvict bool
	hits       int
	misses     int
}

func newEditDeltaParamIndex(key string, changedGraphPaths []string) *editDeltaParamIndex {
	return newEditDeltaParamIndexWithEvict(key, changedGraphPaths, true)
}

func newEditDeltaParamIndexWithEvict(key string, changedGraphPaths []string, allowEvict bool) *editDeltaParamIndex {
	changed := make(map[string]struct{}, len(changedGraphPaths))
	for _, p := range changedGraphPaths {
		changed[p] = struct{}{}
	}
	return &editDeltaParamIndex{key: key, changed: changed, allowEvict: allowEvict}
}

// newEditDeltaParamIndexOver is newEditDeltaParamIndex for a delta over dw:
// a path the dirty chain below the delta speaks for is read through the delta
// like the change set's, since the kept tables are the stack's below the
// chain.
func newEditDeltaParamIndexOver(dw *graph.DeltaWriter, key string, changedGraphPaths []string) *editDeltaParamIndex {
	changed := append([]string(nil), changedGraphPaths...)
	for p := range dw.ChainTouchedPaths() {
		changed = append(changed, p)
	}
	return newEditDeltaParamIndex(key, changed)
}

// cachedEditDeltaParamIndexSnapshot returns a race-free snapshot of the
// parameter index cached under stackKey (tests).
func cachedEditDeltaParamIndexSnapshot(stackKey string) map[string]map[int]string {
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	entry := editDeltaStackReg.byKey[stackKey]
	if entry == nil || len(entry.paramIndex) == 0 {
		return nil
	}
	snap := make(map[string]map[int]string, len(entry.paramIndex))
	for id, pe := range entry.paramIndex {
		if pe.table != nil {
			snap[id] = maps.Clone(pe.table)
		} else {
			snap[id] = nil
		}
	}
	return snap
}

// ownerPath is the graph path a node identity is declared at (its prefix
// before "::"), empty for an identity that names none.
func ownerPath(id string) string {
	if i := strings.Index(id, "::"); i > 0 {
		return id[:i]
	}
	return ""
}

// index answers buildParamPositionIndex for callees: the stack's tables for
// callees declared outside the change set (read once per stack), and a read
// through g for the rest.
func (p *editDeltaParamIndex) index(g graph.Store, callees map[string]struct{}) map[string]map[int]string {
	out := make(map[string]map[int]string, len(callees))
	own := make(map[string]struct{})
	missing := make(map[string]struct{})

	// Phase 1: read hits without capturing an internal map pointer or creating
	// a shell entry.
	var existedInPhase1 bool
	editDeltaStackReg.mu.Lock()
	limitEnabled := editDeltaBudget.Limit() > 0
	var entry *editDeltaStackEntry
	if limitEnabled {
		entry = editDeltaStackReg.byKey[p.key]
		if entry != nil {
			existedInPhase1 = true
			touchStackLRULocked(p.key)
		}
	}
	for id := range callees {
		if _, changed := p.changed[ownerPath(id)]; changed || ownerPath(id) == "" {
			own[id] = struct{}{}
			continue
		}
		if entry != nil && entry.paramIndex != nil {
			if pe, ok := entry.paramIndex[id]; ok {
				p.hits++
				if len(pe.table) > 0 {
					out[id] = pe.table
				}
				continue
			}
		}
		missing[id] = struct{}{}
	}
	editDeltaStackReg.mu.Unlock()

	p.misses += len(missing)
	if len(missing) > 0 {
		// Phase 2: load unlocked and populate out directly.
		loaded := paramPositionIndexByFile(g, missing)
		for id := range missing {
			if len(loaded[id]) > 0 {
				out[id] = loaded[id]
			}
		}
		limit := editDeltaBudget.Limit()
		if limit > 0 && (p.allowEvict || existedInPhase1) {
			missingIDs := make([]string, 0, len(missing))
			for id := range missing {
				missingIDs = append(missingIDs, id)
			}
			sort.Strings(missingIDs)
			costs := make([]int64, len(missingIDs))
			var admittableCost int64
			for i, id := range missingIDs {
				cost := estimateParamTableBytes(id, loaded[id])
				costs[i] = cost
				if cost <= limit {
					admittableCost += cost
				}
			}
			if admittableCost > 0 {
				if p.allowEvict {
					req := min(admittableCost, limit)
					if req > 0 && !editDeltaBudget.HasHeadroom(req) && !editDeltaKeyInvalidated(p.key) {
						evictEditDeltaForHeadroom(p.key, p.key, req, false)
					}
				}
				// Phase 3: reserve strictly before lazy entry creation.
				var detached []*graph.BaseProjectionCache
				editDeltaStackReg.mu.Lock()
				if editDeltaBudget.Limit() > 0 {
					curEntry := editDeltaStackReg.byKey[p.key]
					if (p.allowEvict || curEntry != nil) && !editDeltaKeyInvalidated(p.key) {
						for i, id := range missingIDs {
							if curEntry != nil && curEntry.paramIndex != nil {
								if _, exists := curEntry.paramIndex[id]; exists {
									continue
								}
							}
							if !editDeltaBudget.TryReserve(costs[i]) {
								continue
							}
							if curEntry == nil {
								curEntry, detached = getOrCreateStackEntryLocked(p.key)
							}
							if curEntry.paramIndex == nil {
								curEntry.paramIndex = make(map[string]paramIndexEntry)
							}
							curEntry.paramIndex[id] = paramIndexEntry{table: loaded[id], bytes: costs[i]}
							curEntry.paramBytes += costs[i]
						}
						if curEntry != nil {
							touchStackLRULocked(p.key)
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
	for id, table := range paramPositionIndexByFile(g, own) {
		out[id] = table
	}
	return out
}

// paramPositionIndexByFile answers buildParamPositionIndex for Go callees
// from their own files' parameter nodes: a Go parameter node is declared in
// its owner's file, identified <owner>#param:<name> with its position in
// Meta, and its param_of edge points at the owner. Reading the callees'
// files' parameter nodes (kept per stack by a delta's projection cache) costs
// O(callee files), where the param_of in-edge read of a popular callee reads
// its every incoming edge of every kind. Other callees keep the edge read.
func paramPositionIndexByFile(g graph.Store, callees map[string]struct{}) map[string]map[int]string {
	finder, ok := g.(graph.NodesInFilesByKindFinder)
	byFile := make(map[string][]string)
	rest := make(map[string]struct{})
	for id := range callees {
		file := ownerPath(id)
		if !ok || file == "" || !strings.HasSuffix(file, ".go") {
			rest[id] = struct{}{}
			continue
		}
		byFile[file] = append(byFile[file], id)
	}
	out := make(map[string]map[int]string, len(callees))
	if len(byFile) > 0 {
		files := make([]string, 0, len(byFile))
		for file := range byFile {
			files = append(files, file)
		}
		sort.Strings(files)
		wanted := make(map[string]struct{}, len(callees))
		for _, ids := range byFile {
			for _, id := range ids {
				wanted[id] = struct{}{}
			}
		}
		params := finder.NodesInFilesByKind(files, []graph.NodeKind{graph.KindParam})
		sort.Slice(params, func(i, j int) bool { return params[i].ID < params[j].ID })
		for _, n := range params {
			if n == nil || n.Kind != graph.KindParam || n.Language != "go" {
				continue
			}
			i := strings.Index(n.ID, "#param:")
			if i <= 0 {
				continue
			}
			owner := n.ID[:i]
			if _, want := wanted[owner]; !want {
				continue
			}
			pos, ok := intFromMeta(n.Meta, "position")
			if !ok {
				continue
			}
			table := out[owner]
			if table == nil {
				table = make(map[int]string)
				out[owner] = table
			}
			if _, exists := table[pos]; !exists {
				table[pos] = n.ID
			}
		}
	}
	for id, table := range buildParamPositionIndex(g, rest) {
		out[id] = table
	}
	return out
}
