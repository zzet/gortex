package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/search/trigram"
)

const (
	// boundedPatchLimit is how many changed files a bounded search patches
	// into an outdated text index itself. A patch costs a few milliseconds
	// per file in a large repository, and the caller's whole slice is 75ms.
	// More changes than this are left to a background refresh.
	boundedPatchLimit = 16
	// boundedTrigramLockWait is how long a bounded search waits for the text
	// index lock. It covers another search's patch; a build holds the lock for
	// a whole corpus read, and the caller is better off scanning meanwhile.
	boundedTrigramLockWait = 10 * time.Millisecond
)

// The routes a bounded literal search can take, as reported to its caller.
const (
	boundedRouteIndex        = "index"
	boundedRoutePatchedIndex = "patched_index"
	boundedRouteNoIndex      = "scan_no_index"
	boundedRouteOutdated     = "scan_outdated_index"
	boundedRouteIndexBusy    = "scan_index_busy"
)

// GrepTextBounded searches already-indexed files without triggering the lazy
// full trigram build. A current warm searcher supplies candidate filtering;
// otherwise the same bounded scanner runs over a sorted snapshot of known
// files. The boolean result is true when a cap or cancellation may have hidden
// additional matches.
func (idx *Indexer) GrepTextBounded(
	ctx context.Context,
	query string,
	limit int,
	maxFiles int,
) ([]trigram.Match, bool) {
	if idx == nil || query == "" {
		return nil, false
	}
	if searcher := idx.prepareTrigramSearcher(false); searcher != nil {
		matches, stats := searcher.GrepBounded(ctx, query, limit, maxFiles)
		return matches, stats.Incomplete
	}

	paths := idx.knownFilePaths()
	matches, stats := trigram.GrepPathsBounded(ctx, idx.rootPath, paths, query, limit, maxFiles)
	return matches, stats.Incomplete
}

// GrepLiteralBounded is the localization-specific variant. It filters out
// substring-only occurrences, prioritizes production files, and retains at
// most one representative per file so a test-heavy path prefix cannot consume
// the global recall budget.
//
// Unlike GrepTextBounded it patches a slightly outdated text index, and it
// counts as search demand: a repository asked often enough gets an index
// built in the background, for the searches that follow.
func (idx *Indexer) GrepLiteralBounded(
	ctx context.Context,
	query string,
	limit int,
	maxFiles int,
) ([]trigram.Match, bool) {
	matches, incomplete, _ := idx.grepLiteralBounded(ctx, query, limit, maxFiles)
	return matches, incomplete
}

func (idx *Indexer) grepLiteralBounded(
	ctx context.Context,
	query string,
	limit int,
	maxFiles int,
) (matches []trigram.Match, incomplete bool, route string) {
	if idx == nil || query == "" {
		return nil, false, ""
	}
	searcher, route := idx.boundedTrigramSearcher(ctx)
	if searcher != nil {
		matches, stats := searcher.GrepLiteralBounded(
			ctx, query, limit, maxFiles, isProductionSourcePath,
		)
		return matches, stats.Incomplete, route
	}

	paths := idx.knownFilePaths()
	matches, stats := trigram.GrepLiteralPathsBounded(
		ctx, idx.rootPath, paths, query, limit, maxFiles, isProductionSourcePath,
	)
	return matches, stats.Incomplete, route
}

// boundedTrigramSearcher returns a current text index for a search that has
// only milliseconds, or nil when the caller must scan files. It never builds
// one itself: a build outlasts the caller, so an earned one runs in the
// background.
func (idx *Indexer) boundedTrigramSearcher(ctx context.Context) (*trigram.Searcher, string) {
	if !idx.lockTrigramBriefly(ctx) {
		return nil, boundedRouteIndexBusy
	}
	gen := idx.indexGen.Load()
	if idx.trigramSearcher != nil && idx.trigramGen == gen {
		return idx.useTrigramSearcherAndUnlock(), boundedRouteIndex
	}

	route := boundedRouteNoIndex
	if idx.trigramSearcher != nil {
		route = boundedRouteOutdated
	}
	// Changed files are noted only while a searcher is live.
	if idx.canPatchTrigramLocked() && len(idx.trigramDirty) <= boundedPatchLimit {
		for rel := range idx.trigramDirty {
			if ctx.Err() != nil {
				// The files patched so far stay patched; the next search
				// goes on with the rest.
				idx.trigramMu.Unlock()
				return nil, route
			}
			idx.trigramSearcher.Update(rel)
			delete(idx.trigramDirty, rel)
		}
		idx.trigramGen = gen
		return idx.useTrigramSearcherAndUnlock(), boundedRoutePatchedIndex
	}
	idx.trigramMu.Unlock()

	if idx.trigramBudget().earnsBuild(idx) {
		idx.refreshTrigramInBackground()
	}
	return nil, route
}

// lockTrigramBriefly takes trigramMu unless it stays held for longer than a
// bounded search can afford to wait.
func (idx *Indexer) lockTrigramBriefly(ctx context.Context) bool {
	if idx.trigramMu.TryLock() {
		return true
	}
	giveUp := time.NewTimer(boundedTrigramLockWait)
	defer giveUp.Stop()
	retry := time.NewTicker(time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-giveUp.C:
			return idx.trigramMu.TryLock()
		case <-retry.C:
			if idx.trigramMu.TryLock() {
				return true
			}
		}
	}
}

// refreshTrigramInBackground brings the text index up to date for later
// searches, patching or building it as an ordinary search would. Close waits
// for it, and it stops early once Close has begun.
func (idx *Indexer) refreshTrigramInBackground() {
	if !idx.trigramRefreshing.CompareAndSwap(false, true) {
		return
	}
	release, err := idx.extractionLifecycle.admit()
	if err != nil {
		idx.trigramRefreshing.Store(false)
		return
	}
	go func() {
		defer release()
		defer idx.trigramRefreshing.Store(false)
		idx.prepareTrigramSearcher(true)
	}()
}

func isProductionSourcePath(path string) bool {
	return !IsTestFile(path)
}

// GrepTextForRepoBounded is the single-repository MultiIndexer bridge. It
// intentionally cannot fan out: source-literal localization must remain bound
// to the active repository even when the daemon tracks many repositories.
func (mi *MultiIndexer) GrepTextForRepoBounded(
	ctx context.Context,
	repoPrefix string,
	query string,
	limit int,
	maxFiles int,
) ([]trigram.Match, bool) {
	if mi == nil || repoPrefix == "" {
		return nil, false
	}
	idx := mi.GetIndexer(repoPrefix)
	if idx == nil {
		return nil, false
	}
	matches, incomplete := idx.GrepTextBounded(ctx, query, limit, maxFiles)
	return stampGrepMatchPaths(idx.RepoPrefix(), matches), incomplete
}

type BoundedRepoLiteralResult struct {
	Matches    []trigram.Match
	Incomplete bool
	Owned      bool
	Configured bool
	RepoPrefix string
	// Route names how the candidate files were found: through the text index,
	// or by scanning files and why.
	Route string
}

// GrepLiteralForRepoBounded is the single-repository bridge for the
// localization-specific literal policy. Ownership and configured state are
// captured under one MultiIndexer lock, so an unresolved repository cannot
// race into a direct-backend fallback.
func (mi *MultiIndexer) GrepLiteralForRepoBounded(
	ctx context.Context,
	repoPrefix string,
	query string,
	limit int,
	maxFiles int,
) BoundedRepoLiteralResult {
	idx, configured := mi.boundedRepoIndexer(repoPrefix)
	if idx == nil {
		return BoundedRepoLiteralResult{Configured: configured}
	}
	matches, incomplete, route := idx.grepLiteralBounded(ctx, query, limit, maxFiles)
	graphPrefix := idx.RepoPrefix()
	return BoundedRepoLiteralResult{
		Matches:    stampGrepMatchPaths(graphPrefix, matches),
		Incomplete: incomplete,
		Owned:      true,
		Configured: true,
		RepoPrefix: graphPrefix,
		Route:      route,
	}
}

// boundedRepoIndexer resolves ownership and the presence of any configured
// repository atomically. Empty prefix remains valid only for one registered
// indexer, regardless of the registry key used to store it.
func (mi *MultiIndexer) boundedRepoIndexer(repoPrefix string) (*Indexer, bool) {
	if mi == nil {
		return nil, false
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	configured := len(mi.indexers) > 0
	if repoPrefix != "" {
		return mi.indexers[repoPrefix], configured
	}
	if len(mi.indexers) != 1 {
		return nil, configured
	}
	for _, idx := range mi.indexers {
		return idx, true
	}
	return nil, configured
}
