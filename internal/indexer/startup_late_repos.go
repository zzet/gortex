package indexer

import (
	"context"
	"fmt"
	"sort"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// LateStartupRepos are the repositories a startup indexed in batch mode after
// its shared passes had picked theirs, usually because somebody added one while
// the daemon was starting. Batch mode only parses a repository and leaves the
// resolve, the contracts, the semantic enrichment and the derived links to the
// shared passes, so nothing would run them for these before the next startup.
type LateStartupRepos struct {
	repos []*Indexer
	// unresolved are the ones no shared resolve has covered, tail the ones
	// whose contracts and enrichment no shared tail has completed.
	unresolved map[string]struct{}
	tail       []*Indexer
}

// Prefixes lists the repositories in order. It is empty when there are none.
func (l LateStartupRepos) Prefixes() []string {
	prefixes := make([]string, 0, len(l.repos))
	for _, idx := range l.repos {
		prefixes = append(prefixes, idx.repoPrefix)
	}
	return prefixes
}

// LateStartupRepos returns the repositories that still owe passes once batch
// mode has ended. From then on the answer is final: ending batch mode waits for
// every index that runs in it, and a later index runs all its passes itself.
//
// What a repository owes is in its deferred-passes record. An owed enrichment
// alone does not say that the shared passes left the repository out, because one
// that failed or stopped partial stays recorded too. The other two do: the
// shared tail always completes the contracts, and a resolve is late only while
// the index still waits for a shared one. Everything read here is in memory, and
// no repository lane is taken, which a long re-index could be holding.
func (mi *MultiIndexer) LateStartupRepos() LateStartupRepos {
	late := LateStartupRepos{unresolved: make(map[string]struct{})}
	for _, idx := range mi.registeredIndexers() {
		row, recorded := idx.outstandingDeferredPasses()
		if !recorded {
			continue
		}
		unresolved := false
		if row.HasPass(graph.DeferredPassResolve) {
			pending, failed := idx.startupResolvePending()
			// The startup repeats a shared resolve that failed by itself.
			unresolved = pending && !failed
		}
		tail := row.HasPass(graph.DeferredPassContracts)
		if !unresolved && !tail {
			continue
		}
		late.repos = append(late.repos, idx)
		if unresolved {
			late.unresolved[idx.repoPrefix] = struct{}{}
		}
		if tail {
			late.tail = append(late.tail, idx)
		}
	}
	return late
}

// registeredIndexers returns the indexers of the tracked repositories in order.
// The registry lock is released before the caller asks them anything: their own
// locks can be held across a store write.
func (mi *MultiIndexer) registeredIndexers() []*Indexer {
	mi.mu.RLock()
	indexers := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		indexers = append(indexers, idx)
	}
	mi.mu.RUnlock()
	sort.Slice(indexers, func(i, j int) bool {
		return indexers[i].repoPrefix < indexers[j].repoPrefix
	})
	return indexers
}

// startupResolvePending reports whether a whole index left its resolve to a
// shared pass that has not completed, and whether such a pass tried and failed.
func (idx *Indexer) startupResolvePending() (pending, failed bool) {
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	work := idx.warmResolution
	if work == nil || work.frontier != nil || work.resolved {
		return false, false
	}
	return true, work.abandoned
}

// lateLinksPending reports whether a repository is being indexed in batch mode
// or still waits for a shared resolve.
func (mi *MultiIndexer) lateLinksPending() bool {
	if mi.batchTracks.Load() > 0 {
		return true
	}
	for _, idx := range mi.registeredIndexers() {
		if pending, _ := idx.startupResolvePending(); pending {
			return true
		}
	}
	return false
}

// ResolveLateStartupRepos binds the references in the late repositories and the
// ones between them and the others. Of the pending references in the graph it
// reads those of these repositories and those whose target names no repository.
// RunPreEnrichResolveFiles does not fit: a repository that was indexed as a
// whole has no file frontier, which sends that form to the whole graph.
//
// Their resolve stays recorded as owed until FinishLateStartupRepos has derived
// their links.
func (mi *MultiIndexer) ResolveLateStartupRepos(ctx context.Context, late LateStartupRepos) (err error) {
	if len(late.unresolved) == 0 {
		return nil // an empty scope would mean the whole graph
	}
	pending := mi.warmResolutionPasses(late.unresolved)
	defer func() {
		if err != nil {
			abandonWarmResolutions(pending)
		}
	}()
	// The module nodes come first, imports bind to them.
	for _, idx := range late.repos {
		var wasPending bool
		if err := mi.runDeferredGoModAdmitted(idx, goModCoordinated, &wasPending); err != nil {
			mi.logger.Info("deferred go.mod drain skipped repository",
				zap.String("repo_prefix", idx.repoPrefix), zap.Error(err))
		}
	}
	if err := mi.runMasterResolveHookedContext(ctx, late.unresolved, true, nil); err != nil {
		return err
	}
	for _, idx := range late.repos {
		if _, owed := late.unresolved[idx.repoPrefix]; !owed {
			continue
		}
		if err := mi.ResolveRecoveredRepo(ctx, idx.repoPrefix); err != nil && mi.GetIndexer(idx.repoPrefix) == idx {
			return fmt.Errorf("resolve references between %s and the other repositories: %w", idx.repoPrefix, err)
		}
	}
	return finishWarmResolutions(pending)
}

// FinishLateStartupRepos runs the rest: contracts, enrichment and the derived
// links. resolved says whether ResolveLateStartupRepos succeeded. The record of
// the owed resolve goes last, because it is what makes the next startup run the
// derived passes again after a stop in between.
func (mi *MultiIndexer) FinishLateStartupRepos(ctx context.Context, late LateStartupRepos, resolved bool) DeferredPassesResult {
	var result DeferredPassesResult
	if len(late.tail) > 0 {
		result = mi.beginDeferredPasses(ctx, nil, late.tail, false).FinishTailResult()
	}
	var done []string
	for _, idx := range late.repos {
		if ctx.Err() != nil {
			return result
		}
		if err := mi.deriveLateStartupLinks(ctx, idx); err != nil {
			mi.logger.Warn("startup: derived links of a late repository are incomplete",
				zap.String("repo", idx.repoPrefix), zap.Error(err))
			continue
		}
		if _, owed := late.unresolved[idx.repoPrefix]; owed && resolved {
			done = append(done, idx.repoPrefix)
		}
	}
	mi.ReconcileContractEdges()
	mi.clearDeferredPassFor(done, graph.DeferredPassResolve)
	return result
}

// deriveLateStartupLinks runs the derived passes for one repository. It holds
// that repository's lane, as an index outside batch mode does for the same
// passes, and not the write side of the batch gate: waiting for that would stop
// every edit in every repository until an index that is running has finished.
func (mi *MultiIndexer) deriveLateStartupLinks(ctx context.Context, idx *Indexer) error {
	return mi.coordinateRepositoryTopologyMutation(ctx, idx, func() error {
		finishTopologyMutation := mi.beginRepositoryTopologyMutation(ctx)
		defer finishTopologyMutation(true)
		refusedBefore := refusedRebinds(mi.graph)
		mi.runGlobalGraphPassesTopologyHeld(ctx, map[string]struct{}{idx.repoPrefix: {}}, false)
		if err := ctx.Err(); err != nil {
			return err
		}
		// Those passes do not report a refused write themselves.
		if refusedRebinds(mi.graph) != refusedBefore {
			return resolver.ErrReindexWriteRefused
		}
		return nil
	})
}
