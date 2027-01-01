package indexer

import (
	"context"
	"regexp"

	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/search/trigram"
)

// GrepTextPathsExcept leaves pending files to the caller's verified source
// scan. Neither those files nor out-of-scope files consume the result limit.
func (idx *Indexer) GrepTextPathsExcept(ctx context.Context, query string, prefixes []string, excluded map[string]struct{}, limit int) []trigram.Match {
	if query == "" || ctx.Err() != nil {
		return nil
	}
	filters := graphpath.CompileFilters(prefixes)
	var searcher *trigram.Searcher
	if len(filters) == 0 {
		searcher = idx.warmTrigramSearcher()
	} else if filters.Broad() {
		// Use current postings if warm and bypass a stale cache without
		// rebuilding it. When cold (no cache yet), count repeated broad-glob
		// searches toward the demand gate instead of streaming from disk forever.
		if idx.hasTrigramSearcher() {
			searcher = idx.prepareTrigramSearcher(false)
		} else {
			searcher = idx.warmTrigramSearcher()
		}
	}
	if searcher != nil {
		return searcher.GrepPathsExcept(ctx, query, filters, excluded, limit)
	}
	// Narrow scopes read only selected files and see edits before reindexing.
	paths := idx.selectedGrepPaths(filters, excluded)
	matches, _ := trigram.GrepPathsBounded(ctx, idx.rootPath, paths, query, limit, 0)
	return matches
}

// GrepRegexpPathsExcept excludes pending files before the regexp page limit.
func (idx *Indexer) GrepRegexpPathsExcept(ctx context.Context, pattern string, prefixes []string, excluded map[string]struct{}, limit int) ([]trigram.Match, error) {
	if pattern == "" || ctx.Err() != nil {
		return nil, nil
	}
	expression, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	filters := graphpath.CompileFilters(prefixes)
	if searcher := idx.warmTrigramSearcher(); searcher != nil {
		return searcher.GrepRegexpPathsExcept(ctx, expression, extractRegexLiterals(pattern), filters, excluded, limit), nil
	}
	paths := idx.selectedGrepPaths(filters, excluded)
	matches, _ := trigram.GrepRegexpPathsBounded(ctx, idx.rootPath, paths, expression, "", limit, 0)
	return matches, nil
}

// selectedGrepPaths filters the private, sorted snapshot in place, keeping
// the same order and pre-limit exclusions as the trigram candidate scan.
func (idx *Indexer) selectedGrepPaths(filters graphpath.Filters, excluded map[string]struct{}) []string {
	paths := idx.knownFilePaths()
	if len(filters) == 0 && len(excluded) == 0 {
		return paths
	}
	kept := paths[:0]
	for _, rel := range paths {
		if _, skip := excluded[rel]; !skip && filters.Match(rel) {
			kept = append(kept, rel)
		}
	}
	return kept
}

// GrepTextForReposPathsExcept retains the existing per-repository cap while
// leaving pending files to the tool's exact scan before its final request cap.
func (mi *MultiIndexer) GrepTextForReposPathsExcept(ctx context.Context, query string, repoAllow map[string]bool, shared []string, perRepo map[string][]string, excluded map[string]map[string]struct{}, limit int) []trigram.Match {
	var matches []trigram.Match
	for _, job := range mi.grepRepoJobs(repoAllow) {
		prefixes, allowed := EffectivePathPrefixes(job.prefix, shared, perRepo)
		if !allowed {
			continue
		}
		matches = append(matches, stampGrepMatchPaths(job.prefix, job.idx.GrepTextPathsExcept(ctx, query, prefixes, excluded[job.prefix], limit))...)
	}
	return matches
}

// GrepRegexpForReposPathsExcept is the regexp counterpart of that scoped union.
func (mi *MultiIndexer) GrepRegexpForReposPathsExcept(ctx context.Context, pattern string, repoAllow map[string]bool, shared []string, perRepo map[string][]string, excluded map[string]map[string]struct{}, limit int) ([]trigram.Match, error) {
	var matches []trigram.Match
	for _, job := range mi.grepRepoJobs(repoAllow) {
		prefixes, allowed := EffectivePathPrefixes(job.prefix, shared, perRepo)
		if !allowed {
			continue
		}
		current, err := job.idx.GrepRegexpPathsExcept(ctx, pattern, prefixes, excluded[job.prefix], limit)
		if err != nil {
			return nil, err
		}
		matches = append(matches, stampGrepMatchPaths(job.prefix, current)...)
	}
	return matches, nil
}
