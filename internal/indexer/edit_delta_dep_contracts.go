package indexer

import (
	"iter"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// The resolver's dependency-module index reads a repository's dep:: contract
// identities (one per go.mod requirement). Through a delta that was a composed
// full-row read of every contract node of the repository (3.3 s on a large
// store), the same on every delta over a stack: dep:: contracts come from the
// module manifests, and a per-file delta over source files re-derives none.
// They are kept per stack and repository, unless the delta's change set holds
// a manifest (go.mod, go.work), when the delta's own view is read.

func cachedEditDeltaDeps(stackKey, repo string) ([]graph.RepoNodeIdentity, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return nil, false
	}
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	if entry := editDeltaStackReg.byKey[stackKey]; entry != nil && entry.deps != nil {
		if de, ok := entry.deps[repo]; ok {
			touchStackLRULocked(stackKey)
			return de.rows, true
		}
	}
	return nil, false
}

func storeEditDeltaDeps(stackKey, repo string, rows []graph.RepoNodeIdentity) {
	storeEditDeltaDepsWithEvict(stackKey, repo, rows, true)
}

func storeEditDeltaDepsWithEvict(stackKey, repo string, rows []graph.RepoNodeIdentity, allowEvict bool) {
	newBytes := estimateDepRowsBytes(repo, rows)
	limit := editDeltaBudget.Limit()
	if limit <= 0 {
		return
	}
	if newBytes > limit {
		if !allowEvict {
			return
		}
		editDeltaStackReg.mu.Lock()
		var oldBytes int64
		if entry := editDeltaStackReg.byKey[stackKey]; entry != nil && entry.deps != nil {
			if existing, ok := entry.deps[repo]; ok {
				oldBytes = existing.bytes
				delete(entry.deps, repo)
				entry.depsBytes -= oldBytes
				if entry.isEmpty() {
					delete(editDeltaStackReg.byKey, stackKey)
					removeStackKeyFromLRULocked(stackKey)
				}
			}
		}
		editDeltaStackReg.mu.Unlock()
		if oldBytes > 0 {
			editDeltaBudget.Release(oldBytes)
		}
		return
	}
	if !editDeltaBudget.HasHeadroom(newBytes) {
		editDeltaStackReg.mu.Lock()
		if editDeltaBudget.Limit() <= 0 {
			editDeltaStackReg.mu.Unlock()
			return
		}
		need := newBytes
		if entry := editDeltaStackReg.byKey[stackKey]; entry != nil && entry.deps != nil {
			if existing, ok := entry.deps[repo]; ok {
				oldBytes := existing.bytes
				if newBytes <= oldBytes {
					entry.deps[repo] = depCacheEntry{rows: rows, bytes: newBytes}
					entry.depsBytes += newBytes - oldBytes
					touchStackLRULocked(stackKey)
					editDeltaStackReg.mu.Unlock()
					if diff := oldBytes - newBytes; diff > 0 {
						editDeltaBudget.Release(diff)
					}
					return
				}
				need = newBytes - oldBytes
			}
		}
		editDeltaStackReg.mu.Unlock()
		if allowEvict && need > 0 && !editDeltaBudget.HasHeadroom(need) && !editDeltaKeyInvalidated(stackKey) {
			evictEditDeltaForHeadroom(stackKey, stackKey, need, false)
		}
	}

	var detached []*graph.BaseProjectionCache
	editDeltaStackReg.mu.Lock()
	if editDeltaBudget.Limit() > 0 && !editDeltaKeyInvalidated(stackKey) {
		entry := editDeltaStackReg.byKey[stackKey]
		var existing depCacheEntry
		hasExisting := false
		if entry != nil && entry.deps != nil {
			existing, hasExisting = entry.deps[repo]
		}
		if hasExisting {
			oldBytes := existing.bytes
			if newBytes <= oldBytes {
				entry.deps[repo] = depCacheEntry{rows: rows, bytes: newBytes}
				entry.depsBytes += newBytes - oldBytes
				touchStackLRULocked(stackKey)
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
			} else if editDeltaBudget.TryReserve(newBytes - oldBytes) {
				entry.deps[repo] = depCacheEntry{rows: rows, bytes: newBytes}
				entry.depsBytes += newBytes - oldBytes
				touchStackLRULocked(stackKey)
			} else if allowEvict {
				delete(entry.deps, repo)
				entry.depsBytes -= oldBytes
				editDeltaBudget.Release(oldBytes)
				if entry.isEmpty() {
					delete(editDeltaStackReg.byKey, stackKey)
					removeStackKeyFromLRULocked(stackKey)
				}
			}
		} else if allowEvict || entry != nil {
			if editDeltaBudget.TryReserve(newBytes) {
				if entry == nil {
					entry, detached = getOrCreateStackEntryLocked(stackKey)
				} else {
					touchStackLRULocked(stackKey)
				}
				if entry.deps == nil {
					entry.deps = make(map[string]depCacheEntry)
				}
				entry.deps[repo] = depCacheEntry{rows: rows, bytes: newBytes}
				entry.depsBytes += newBytes
			}
		}
	}
	editDeltaStackReg.mu.Unlock()
	for _, b := range detached {
		b.Detach()
	}
}

// depContractRows reads the dep:: contract identities of one repository.
func depContractRows(g graph.Store, repo string) []graph.RepoNodeIdentity {
	var rows []graph.RepoNodeIdentity
	for row := range graph.RepoNodeIdentitiesSeq(g, []string{repo}, graph.KindContract) {
		if strings.HasPrefix(row.ID, "dep::") {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}

// changeSetHasManifest reports whether a change set holds a module manifest.
func changeSetHasManifest(changedRel []string) bool {
	for _, rel := range changedRel {
		switch path.Base(rel) {
		case "go.mod", "go.work":
			return true
		}
	}
	return false
}

// installEditDeltaDeps sets the per-stack dependency-contract source on idx's
// resolver; a change set holding a manifest installs nothing, and neither
// does a dirty chain below the delta that speaks for a manifest or a dep::
// identity (chainTouched, graph paths): the rows are kept for the stack below
// the chain. It returns the release of the source's record in
// editDeltaDepSources, which the delta runs when it ends: the record holds the
// delta's resolver and view.
func installEditDeltaDeps(idx *Indexer, key string, changedRel []string, chainTouched map[string]struct{}) func() {
	if idx == nil || idx.resolver == nil || key == "" || changeSetHasManifest(changedRel) {
		return func() {}
	}
	for p := range chainTouched {
		if p == "dep" || changeSetHasManifest([]string{p}) {
			return func() {}
		}
	}
	view := idx.graph
	source := func(repos []string) iter.Seq[graph.RepoNodeIdentity] {
		return func(yield func(graph.RepoNodeIdentity) bool) {
			for _, repo := range repos {
				repoKey := key + "\x00" + repo
				rows := singleFlightValue("deps\x00"+repoKey,
					func() ([]graph.RepoNodeIdentity, bool) { return cachedEditDeltaDeps(key, repo) },
					func() []graph.RepoNodeIdentity {
						loaded := depContractRows(view, repo)
						storeEditDeltaDeps(key, repo, loaded)
						return loaded
					},
				)
				for _, row := range rows {
					if !yield(row) {
						return
					}
				}
			}
		}
	}
	idx.resolver.SetDepContractSource(source)
	owner := idx.resolver
	editDeltaDepSources.Store(owner, source)
	return func() { editDeltaDepSources.Delete(owner) }
}

// editDeltaDepSources records, per resolver, the installed source while its
// delta runs (tests).
var editDeltaDepSources sync.Map // *resolver.Resolver -> func([]string) iter.Seq[graph.RepoNodeIdentity]
