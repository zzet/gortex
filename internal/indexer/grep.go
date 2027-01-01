package indexer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"sort"
	"sync"

	"github.com/zzet/gortex/internal/search/trigram"
)

// GrepText searches for query across the indexed repo. It returns up to limit
// matching lines (all matches for a non-positive limit). A repository earns a
// trigram index on repeated demand; until then the search streams known files.
//
// A search stops when ctx is done and returns the matches found so far. A
// caller that must distinguish this from a complete result checks ctx.Err().
func (idx *Indexer) GrepText(ctx context.Context, query string, limit int) []trigram.Match {
	return idx.GrepTextPathsExcept(ctx, query, nil, nil, limit)
}

// GrepTextPaths applies repo-relative prefixes and globs before the limit, so
// out-of-scope matches cannot consume the page (#827). Empty means unscoped.
func (idx *Indexer) GrepTextPaths(ctx context.Context, query string, prefixes []string, limit int) []trigram.Match {
	return idx.GrepTextPathsExcept(ctx, query, prefixes, nil, limit)
}

// warmTrigramSearcher returns the current trigram searcher, rebuilding it
// when the index generation has moved since the cached searcher was
// built. Returns nil before anything has been indexed, and nil when the
// budget forbids building at all — callers must have a streaming fallback.
func (idx *Indexer) warmTrigramSearcher() *trigram.Searcher {
	budget := idx.trigramBudget()
	if !budget.allowsBuild() {
		return nil
	}

	// A repo already holding a current index skips the demand gate: the
	// build is paid for, so re-earning it would only throw it away.
	if !idx.hasWarmTrigramSearcher() && !budget.earnsBuild(idx) {
		return nil
	}

	return idx.prepareTrigramSearcher(true)
}

// prepareTrigramSearcher applies tool writes and refreshes the cache lease.
// Without build permission only an already-current searcher may be used:
// bounded and scoped literal searches cannot trigger a build.
func (idx *Indexer) prepareTrigramSearcher(allowBuild bool) *trigram.Searcher {
	// Keep the lock across a build to collapse concurrent requests into one.
	idx.trigramMu.Lock()
	gen := idx.indexGen.Load()
	if !allowBuild && (idx.trigramSearcher == nil || idx.trigramGen != gen) {
		idx.trigramMu.Unlock()
		return nil
	}
	if idx.trigramSearcher != nil && idx.trigramGen != gen {
		// An incremental pass moved the generation but only touched a few
		// files. Re-reading those beats re-reading the corpus.
		idx.patchTrigramLocked(context.Background(), gen, trigramPatchLimit)
	}
	if idx.trigramSearcher == nil || idx.trigramGen != gen {
		if root := idx.rootPath; root != "" {
			// Saves do not wait for the build. Record them before the first
			// file is read and before the generation the build counts for.
			idx.trigramDirty.record()
			gen = idx.indexGen.Load()
			idx.trigramSearcher = trigram.BuildUnless(root, idx.knownFilePaths(), idx.extractionLifecycle.closing)
			idx.trigramGen = gen
			if idx.trigramSearcher == nil {
				idx.trigramDirty.stop()
			}
		}
	}
	return idx.useTrigramSearcherAndUnlock()
}

// useTrigramSearcherAndUnlock applies tool writes to the current searcher,
// refreshes its cache lease and returns it. The caller holds trigramMu, which
// this releases, and has brought the searcher to the index generation.
func (idx *Indexer) useTrigramSearcherAndUnlock() *trigram.Searcher {
	searcher := idx.trigramSearcher
	var release func()
	var bytes int64
	if searcher != nil {
		idx.applyToolWritesLocked()
		release = idx.trigramReleaseLocked()
		bytes = searcher.ApproxIndexBytes()
	}
	idx.trigramMu.Unlock()

	// Touch only after dropping trigramMu: an over-budget touch may release a
	// different repo, whose callback takes that repo's trigramMu. The lease
	// captured above prevents a delayed callback from racing a later re-touch.
	if release != nil {
		idx.trigramBudget().touch(idx, release, bytes)
	}
	return searcher
}

// trigramPatchLimit is how many changed files an incremental patch will
// absorb before a full rebuild is the cheaper option. Patching costs one
// read per changed file plus posting churn; past roughly this fraction of
// a repo, rebuilding from a single pass wins.
const trigramPatchLimit = 256

// patchTrigramLocked re-reads the changed files into the live searcher and
// reports whether that brought it to gen. It does nothing when more than limit
// files changed, or when none was named: then the pass that moved the
// generation cannot be patched in. When ctx ends first, the files read so far
// stay patched and the next search goes on with the rest.
//
// The caller holds trigramMu and has loaded gen before the call, so a file
// noted for a later generation is at worst read early.
func (idx *Indexer) patchTrigramLocked(ctx context.Context, gen uint64, limit int) bool {
	changed := idx.trigramDirty.take(limit)
	if len(changed) == 0 {
		return false
	}
	for rel := range changed {
		if ctx.Err() != nil {
			idx.trigramDirty.putBack(changed)
			return false
		}
		idx.trigramSearcher.Update(rel)
		delete(changed, rel)
	}
	idx.trigramGen = gen
	return true
}

// noteTrigramDirty records that an incremental pass changed these
// repo-relative paths, so the next search patches them into a live
// searcher instead of rebuilding the corpus. Deletions are included: the
// patch re-stats each path and drops one that is gone.
//
// Paths accumulate only while a searcher is live or being built; with neither
// there is nothing to patch and the next search builds from the current corpus.
// A save calls this, so it never takes trigramMu.
//
// Tool-write notes outlive this call: the pass moves the generation only
// after it returns, and until then a live searcher learns of an edit from
// its note alone. With no searcher, a settled note has nothing left to do.
func (idx *Indexer) noteTrigramDirty(paths ...string) {
	if idx == nil || len(paths) == 0 {
		return
	}
	// Taken first: a write noted after a build has started keeps its note.
	written := idx.toolWrites.snapshot()
	if !idx.trigramDirty.note(paths) {
		idx.toolWrites.retire(written, idx.toolWriteSettled)
	}
}

// noteToolWrite records that a tool has just written a repo-relative path
// that no index pass has read yet. The next search reads the file's current
// bytes: a live searcher patches its postings first, and a streaming search
// walks the file even before the index tracks it.
func (idx *Indexer) noteToolWrite(rel string) {
	if idx == nil || rel == "" {
		return
	}
	idx.toolWrites.note(filepath.ToSlash(rel))
}

// applyToolWritesLocked reads every noted tool write into the live searcher,
// then retires the notes that have settled. The caller holds trigramMu and a
// live searcher.
func (idx *Indexer) applyToolWritesLocked() {
	applied := idx.toolWrites.snapshot()
	if len(applied) == 0 {
		return
	}
	for rel := range applied {
		idx.trigramSearcher.Update(rel)
	}
	idx.toolWrites.retire(applied, idx.toolWriteSettled)
}

// toolWriteSettled reports whether a note on rel is no longer needed once the
// searcher holds its bytes, or once there is no searcher: a tracked file is
// covered by its reindex, which marks it dirty, and by every build, and a
// missing file has nothing left to find. A file no pass has tracked yet keeps
// its note, so knownFilePaths still offers it to streaming searches and
// rebuilds.
func (idx *Indexer) toolWriteSettled(rel string) bool {
	idx.mtimeMu.RLock()
	_, tracked := idx.fileMtimes[rel]
	idx.mtimeMu.RUnlock()
	if tracked {
		return true
	}
	_, err := os.Stat(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
	return errors.Is(err, fs.ErrNotExist)
}

// toolWriteSet holds the paths tools wrote that the text index has not read
// yet, each with the sequence number of its newest note, so a note made
// while a search applied an older one is not retired with it.
type toolWriteSet struct {
	mu    sync.Mutex
	seq   uint64
	paths map[string]uint64
}

func (s *toolWriteSet) note(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paths == nil {
		s.paths = make(map[string]uint64)
	}
	s.seq++
	s.paths[rel] = s.seq
}

func (s *toolWriteSet) snapshot() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.paths) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(s.paths))
	for rel, seq := range s.paths {
		out[rel] = seq
	}
	return out
}

// retire drops each applied note that has not been made again since and that
// done says is no longer needed.
func (s *toolWriteSet) retire(applied map[string]uint64, done func(rel string) bool) {
	for rel, seq := range applied {
		if !done(rel) {
			continue
		}
		s.mu.Lock()
		if s.paths[rel] == seq {
			delete(s.paths, rel)
		}
		s.mu.Unlock()
	}
}

// hasTrigramSearcher reports whether this repo already holds an allocated
// searcher (warm or stale), without building or rebuilding one.
func (idx *Indexer) hasTrigramSearcher() bool {
	if idx == nil {
		return false
	}
	idx.trigramMu.Lock()
	defer idx.trigramMu.Unlock()
	return idx.trigramSearcher != nil
}

// hasWarmTrigramSearcher reports whether this repo already holds a built
// searcher, without building one. Callers that can stream instead use it
// to keep a broad fan-out from building an index per repo.
func (idx *Indexer) hasWarmTrigramSearcher() bool {
	if idx == nil {
		return false
	}
	gen := idx.indexGen.Load()
	idx.trigramMu.Lock()
	defer idx.trigramMu.Unlock()
	return idx.trigramSearcher != nil && idx.trigramGen == gen
}

// trigramBudget returns the budget this Indexer participates in, defaulting
// to the process-wide one so an Indexer built without wiring is still bounded.
func (idx *Indexer) trigramBudget() *trigramBudget {
	if idx.trigramBudgetOverride != nil {
		return idx.trigramBudgetOverride
	}
	return processTrigramBudget
}

// releaseTrigramSearcher drops this repo's built trigram index. Called by the
// budget when the repo has gone idle or has been pushed out by more recently
// used repos. Safe to call when nothing is built; the next search rebuilds
// from disk, which costs latency but never correctness — the searcher is only
// a candidate filter over files Grep re-reads anyway.
func (idx *Indexer) releaseTrigramSearcher() {
	if idx == nil {
		return
	}
	idx.trigramMu.Lock()
	idx.trigramLease++
	idx.trigramSearcher = nil
	idx.trigramGen = 0
	idx.trigramDirty.stop()
	idx.trigramMu.Unlock()
}

// trigramReleaseLocked returns a callback tied to the current cache-use lease.
// The caller must hold trigramMu. A re-touch advances the lease before the old
// callback can take the mutex, making a delayed timer/LRU release a no-op.
func (idx *Indexer) trigramReleaseLocked() func() {
	idx.trigramLease++
	lease := idx.trigramLease
	return func() { idx.releaseTrigramSearcherLease(lease) }
}

func (idx *Indexer) releaseTrigramSearcherLease(lease uint64) {
	idx.trigramMu.Lock()
	if idx.trigramLease == lease {
		idx.trigramSearcher = nil
		idx.trigramGen = 0
		idx.trigramDirty.stop()
	}
	idx.trigramMu.Unlock()
}

// GrepRegexp runs a trigram-accelerated regular-expression search for
// pattern across the indexed repo, returning up to limit matching lines
// (a non-positive limit returns every match). The pattern's mandatory
// literal runs are extracted and used to pre-filter the candidate file
// set via the trigram index; the compiled regexp then verifies each
// candidate line. pathPrefix, when non-empty, restricts the scan to
// files under that forward-slash repo-relative prefix.
//
// A pattern that does not compile returns an error so the caller can
// surface it; an empty pattern returns no matches and no error.
func (idx *Indexer) GrepRegexp(ctx context.Context, pattern, pathPrefix string, limit int) ([]trigram.Match, error) {
	if pattern == "" || ctx.Err() != nil {
		return nil, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if s := idx.warmTrigramSearcher(); s != nil {
		literals := extractRegexLiterals(pattern)
		return s.GrepRegexp(re, literals, pathPrefix, limit), nil
	}
	// See GrepText: stream rather than build an index this repo has not
	// earned. Without a trigram pre-filter every known file is scanned,
	// which is what the literal-free branch of the warm path does anyway.
	matches, _ := trigram.GrepRegexpPathsBounded(
		ctx, idx.rootPath, idx.knownFilePaths(), re, pathPrefix, limit, 0,
	)
	return matches, nil
}

// GrepRegexpPaths applies the same path filters as GrepTextPaths before
// limiting regexp matches (#845).
func (idx *Indexer) GrepRegexpPaths(ctx context.Context, pattern string, prefixes []string, limit int) ([]trigram.Match, error) {
	return idx.GrepRegexpPathsExcept(ctx, pattern, prefixes, nil, limit)
}

// knownFilePaths returns a sorted snapshot of the repo's indexed files plus
// the files tools wrote that no pass has tracked yet — the corpus every
// streaming search walks, and the one Build indexes.
//
// Safe to call while holding trigramMu: mtimeMu and the tool-write lock are
// leaf locks, and the build path took mtimeMu in exactly this order before.
func (idx *Indexer) knownFilePaths() []string {
	if idx == nil {
		return nil
	}
	pending := idx.toolWrites.snapshot()
	idx.mtimeMu.RLock()
	paths := make([]string, 0, len(idx.fileMtimes)+len(pending))
	for rel := range idx.fileMtimes {
		paths = append(paths, rel)
	}
	for rel := range pending {
		if _, tracked := idx.fileMtimes[rel]; !tracked {
			paths = append(paths, rel)
		}
	}
	idx.mtimeMu.RUnlock()
	sort.Strings(paths)
	return paths
}

// extractRegexLiterals returns the literal substrings the regexp must
// contain on every match. It parses the pattern with regexp/syntax and
// walks the syntax tree for OpLiteral runs that are mandatory — i.e.
// reached through OpConcat / OpCapture only, never under an alternation
// or a zero-min repetition. Each such run is rendered to its UTF-8
// bytes; runs shorter than three bytes are dropped (they cannot be
// trigram-filtered). A pattern that does not parse yields no literals,
// which is safe: the caller falls back to scanning every file.
func extractRegexLiterals(pattern string) []string {
	reSyn, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(re *syntax.Regexp)
	walk = func(re *syntax.Regexp) {
		switch re.Op {
		case syntax.OpLiteral:
			// A case-folded literal stands for every casing of the text, but the
			// index is case-sensitive.
			if s := string(re.Rune); len(s) >= 3 && re.Flags&syntax.FoldCase == 0 {
				out = append(out, s)
			}
		case syntax.OpConcat, syntax.OpCapture:
			// A concatenation / capture preserves the mandatory nature
			// of each child, so recurse into all of them.
			for _, sub := range re.Sub {
				walk(sub)
			}
		case syntax.OpPlus:
			// x+ guarantees at least one x — its literal is mandatory.
			for _, sub := range re.Sub {
				walk(sub)
			}
			// Other ops (OpAlternate, OpStar, OpQuest, OpRepeat with
			// Min==0, character classes, anchors) do not contribute a
			// guaranteed literal — stop descending.
		}
	}
	walk(reSyn)
	return out
}
