package trigram

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/pathguard"
)

// Match is one line of one file that contains the query literal.
type Match struct {
	Path string `json:"path"` // forward-slash repo-relative path
	Line int    `json:"line"` // 1-based line number
	Text string `json:"text"` // the matching line
}

// Searcher is a trigram-accelerated literal code search over a fixed
// set of files. Build it once against a repo's file list, then Grep it
// repeatedly. It is safe for concurrent Grep calls.
type Searcher struct {
	root string
	ix   *Index
	// An observed alias can depend on bytes outside that path's own delta.
	pathAliases atomic.Bool

	// mu guards the path metadata below against a concurrent Update.
	// Index has its own lock for the postings. Existing path entries are
	// never rewritten — Update only appends — so a reader that snapshots
	// the slice header under RLock can range it without holding the lock.
	mu        sync.RWMutex
	paths     []string          // docID -> forward-slash repo-relative path
	pathIndex map[string]uint32 // reverse of paths, for Update
	// pathSorted records that Build was handed its paths in ascending
	// order, so docID order was path order. outOfOrder records that an
	// Update since appended a path that sorts before one already held.
	// Together they decide whether a search must re-order its candidates
	// by path to keep the file-then-line order a full Build of the same
	// corpus returns; see orderedDocIDs.
	pathSorted bool
	outOfOrder bool
}

// Build reads every file — forward-slash repo-relative paths under
// root — and indexes its content. A file that cannot be read is left
// unindexed (it never matches) but keeps its docID slot so the rest
// stay aligned.
//
// Two further classes are kept out, and like an unreadable file they
// never match:
//
//   - Binary content (IsBinary). A literal text query cannot meaningfully
//     match compressed or encoded bytes, and indexing them costs roughly
//     50x the file's own size — a single 2 MiB PNG measured 101 MiB of
//     index.
//   - Anything over maxIndexedBytes, a per-document sanity ceiling well
//     above any file a person greps.
//
// A path that is a symlink out of root is treated as unreadable. The
// indexer walk already refuses to admit one, so this is the second of two
// independent barriers: it keeps a corpus assembled by some other route
// (a stale on-disk file list, a caller building its own relPaths) from
// turning this searcher into an arbitrary-file-read primitive.
func Build(root string, relPaths []string) *Searcher {
	return BuildUnless(root, relPaths, nil)
}

// BuildUnless is Build that gives up and returns nil once stopped reports
// true. It asks before each file, so an owner that is closing does not wait
// for the rest of a large corpus. A nil stopped never gives up.
func BuildUnless(root string, relPaths []string, stopped func() bool) *Searcher {
	s := &Searcher{
		root:       root,
		paths:      make([]string, len(relPaths)),
		pathIndex:  make(map[string]uint32, len(relPaths)),
		pathSorted: true,
	}
	b := newBuilder()
	confine := pathguard.NewConfiner(root)
	for i, rel := range relPaths {
		if stopped != nil && stopped() {
			return nil
		}
		rel = filepath.ToSlash(rel)
		s.paths[i] = rel
		s.pathIndex[rel] = uint32(i)
		if i > 0 && rel < s.paths[i-1] {
			s.pathSorted = false
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		escapes, aliased := confine.EscapesWithAlias(abs)
		if aliased {
			s.pathAliases.Store(true)
		}
		if escapes {
			continue
		}
		// Stat first: an oversized file must not be read at all, which is
		// the whole point of the ceiling.
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() || info.Size() > maxIndexedBytes {
			continue
		}
		content, err := b.read(abs, info.Size())
		if err != nil {
			continue
		}
		if IsBinary(content) {
			continue
		}
		b.add(uint32(i), content)
	}
	s.ix = b.finish()
	return s
}

// HasPathAliases reports whether this build or a later update observed an
// alias on an indexed path. The observation stays conservative until Build.
func (s *Searcher) HasPathAliases() bool { return s.pathAliases.Load() }

// Update re-reads one repo-relative path and refreshes its postings in
// place, so an incremental index pass costs one file instead of a whole
// corpus rebuild. A path the searcher has not seen gets a fresh docID.
//
// Content that has become binary, oversized, or unreadable is dropped
// from the index by the same rules Build applies — including a file that
// was deleted, which is how a removal is expressed.
func (s *Searcher) Update(rel string) {
	if s == nil || rel == "" {
		return
	}
	rel = filepath.ToSlash(rel)

	s.mu.Lock()
	docID, known := s.pathIndex[rel]
	if !known {
		docID = uint32(len(s.paths))
		if n := len(s.paths); n > 0 && rel < s.paths[n-1] {
			s.outOfOrder = true
		}
		s.paths = append(s.paths, rel)
		s.pathIndex[rel] = docID
	}
	s.mu.Unlock()

	abs := filepath.Join(s.root, filepath.FromSlash(rel))
	escapes, aliased := pathguard.NewConfiner(s.root).EscapesWithAlias(abs)
	if aliased {
		s.pathAliases.Store(true)
	}
	if escapes {
		s.dropDoc(docID)
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() || info.Size() > maxIndexedBytes {
		s.dropDoc(docID)
		return
	}
	content, err := os.ReadFile(abs)
	if err != nil || IsBinary(content) {
		s.dropDoc(docID)
		return
	}
	// Add is documented as the re-index path for a changed file: it drops
	// the previous postings before recording the new ones.
	s.ix.Add(docID, content)
}

func (s *Searcher) dropDoc(docID uint32) {
	s.ix.Remove(docID)
}

// Remove drops one repo-relative path from the index whatever is on disk
// for it, for a caller whose corpus no longer holds the path although
// the file itself may still exist. A path the searcher has never seen is
// a no-op; a removed path keeps its docID so a later Update reuses it.
func (s *Searcher) Remove(rel string) {
	if s == nil || rel == "" {
		return
	}
	rel = filepath.ToSlash(rel)
	s.mu.RLock()
	docID, known := s.pathIndex[rel]
	s.mu.RUnlock()
	if known {
		s.dropDoc(docID)
	}
}

// snapshotPaths returns the current docID -> path mapping. The slice is
// append-only and its existing entries are never rewritten, so the
// caller may range it after the lock is dropped.
func (s *Searcher) snapshotPaths() []string {
	paths, _ := s.snapshotOrder()
	return paths
}

// snapshotOrder is snapshotPaths plus whether docID order has stopped
// being path order: the searcher was built from sorted paths and an
// Update has since appended one out of place.
func (s *Searcher) snapshotOrder() ([]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.paths, s.pathSorted && s.outOfOrder
}

// orderedDocIDs returns docIDs in the order a search visits them. For a
// searcher built from sorted paths that is path order, which is docID
// order until an Update appends a new path that sorts before an older
// one; only then are the candidates re-sorted, so a limited search
// returns the same prefix a full Build of the same corpus would.
func orderedDocIDs(docIDs []uint32, paths []string, reorder bool) []uint32 {
	if !reorder || len(docIDs) < 2 {
		return docIDs
	}
	slices.SortFunc(docIDs, func(a, b uint32) int {
		var pa, pb string
		if int(a) < len(paths) {
			pa = paths[a]
		}
		if int(b) < len(paths) {
			pb = paths[b]
		}
		return strings.Compare(pa, pb)
	})
	return docIDs
}

// candidates returns the docIDs to verify for query.
func (s *Searcher) candidates(query string) []uint32 {
	return s.ix.Candidates(query)
}

// ApproxIndexBytes estimates the heap the index retains, for budgeting.
// The dominant terms are the posting map (one entry plus a one-element
// posting slice per distinct (doc, trigram) pair) and the per-document
// trigram slices; a path string rounds out each doc. The coefficients
// were fitted against measured heap for this repo's corpus and track it
// within about 10%.
func (s *Searcher) ApproxIndexBytes() int64 {
	if s == nil {
		return 0
	}
	return s.ix.approxBytes() + int64(len(s.snapshotPaths()))*40
}

// openConfined opens the file at rel under root for scanning, refusing one
// whose real location escapes root.
//
// The walk never descends a linked directory, but the corpus outlives the
// walk: a file or a directory can be replaced by a link pointing outside
// the repository after it was indexed. confine resolves every directory
// along the path (once per directory per scan) as well as a linked leaf, so
// both shapes are refused while a regular file still costs one Lstat.
func openConfined(confine *pathguard.Confiner, root, rel string) (*os.File, error) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if confine.Escapes(abs) {
		return nil, errOutsideRoot
	}
	return os.Open(abs)
}

// errOutsideRoot is openConfined's refusal. A refused file is no longer part
// of the repository's searchable content, so scans skip it without treating
// the search as incomplete.
var errOutsideRoot = errors.New("trigram: path resolves outside the searcher root")

// Grep returns up to limit lines, across the indexed files, that
// contain the literal query. The trigram index narrows the file set;
// each candidate file is then scanned to confirm the match and locate
// its lines. Results are ordered by file, then by line. A non-positive
// limit returns every match.
func (s *Searcher) Grep(query string, limit int) []Match {
	return s.GrepPaths(query, nil, limit)
}

// GrepPaths applies repo-relative prefixes and globs before the limit (#827).
// A literal prefix matches a whole path segment, so "pkg/su" cannot consume
// a result slot on "pkg/sub/x.go" (#845). Empty filters mean unscoped.
func (s *Searcher) GrepPaths(query string, prefixes []string, limit int) []Match {
	return s.GrepPathsExcept(context.Background(), query, graphpath.CompileFilters(prefixes), nil, limit)
}

// GrepPathsExcept uses precompiled filters and skips pending files before
// opening candidates or applying the result limit.
func (s *Searcher) GrepPathsExcept(ctx context.Context, query string, filters graphpath.Filters, excluded map[string]struct{}, limit int) []Match {
	if query == "" || ctx.Err() != nil {
		return nil
	}
	needle := []byte(query)
	return s.grepCandidates(ctx, s.candidates(query), limit, grepPathFilter(filters, excluded), func(text []byte) bool {
		return bytes.Contains(text, needle)
	})
}

func grepPathFilter(filters graphpath.Filters, excluded map[string]struct{}) func(string) bool {
	if len(excluded) == 0 {
		return filters.Match
	}
	return func(rel string) bool {
		_, skip := excluded[rel]
		return !skip && filters.Match(rel)
	}
}

// DocCount returns the number of indexed files.
func (s *Searcher) DocCount() int { return s.ix.DocCount() }

// GrepRegexp returns up to limit lines, across the indexed files, that
// the compiled regexp re matches. requiredLiterals is a set of literal
// substrings (each ideally >= 3 bytes) that every matching line's file
// must contain — they come from the regex's own mandatory literal runs
// and let the trigram index narrow the candidate file set. When
// requiredLiterals is empty no trigram pre-filter is possible and every
// indexed file is scanned. Results are ordered by file, then by line.
// A non-positive limit returns every match.
//
// pathPrefix, when non-empty, restricts the scan to files whose
// forward-slash repo-relative path starts with it (raw string prefix —
// the semantics these filters always had).
func (s *Searcher) GrepRegexp(re *regexp.Regexp, requiredLiterals []string, pathPrefix string, limit int) []Match {
	under := func(rel string) bool { return graphpath.HasPrefix(rel, pathPrefix) }
	return s.grepRegexpUnder(context.Background(), re, requiredLiterals, limit, under)
}

// GrepRegexpPaths applies the same path filters as GrepPaths before the
// regexp result limit.
func (s *Searcher) GrepRegexpPaths(re *regexp.Regexp, requiredLiterals []string, prefixes []string, limit int) []Match {
	return s.GrepRegexpPathsExcept(context.Background(), re, requiredLiterals, graphpath.CompileFilters(prefixes), nil, limit)
}

// GrepRegexpPathsExcept is the regexp counterpart of GrepPathsExcept.
func (s *Searcher) GrepRegexpPathsExcept(ctx context.Context, re *regexp.Regexp, requiredLiterals []string, filters graphpath.Filters, excluded map[string]struct{}, limit int) []Match {
	return s.grepRegexpUnder(ctx, re, requiredLiterals, limit, grepPathFilter(filters, excluded))
}

func (s *Searcher) grepRegexpUnder(ctx context.Context, re *regexp.Regexp, requiredLiterals []string, limit int, under func(rel string) bool) []Match {
	if re == nil || ctx.Err() != nil {
		return nil
	}

	// Build the candidate doc set. Each required literal intersects its
	// trigram posting list into the running set; the first literal
	// seeds it. With no usable literal we fall back to every doc.
	var candidates map[uint32]struct{}
	for _, lit := range requiredLiterals {
		if len(lit) < 3 {
			// Too short to trigram-filter — skip; the regex scan still
			// verifies, so correctness is unaffected.
			continue
		}
		got := make(map[uint32]struct{})
		for _, id := range s.ix.Candidates(lit) {
			got[id] = struct{}{}
		}
		if candidates == nil {
			candidates = got
			continue
		}
		for id := range candidates {
			if _, ok := got[id]; !ok {
				delete(candidates, id)
			}
		}
	}

	var docIDs []uint32
	if candidates == nil {
		// No usable literal to trigram-filter on: scan every searchable
		// document. Binary, oversized and unreadable documents are
		// excluded here exactly as they are from the literal path.
		docIDs = s.ix.docIDs()
	} else {
		docIDs = make([]uint32, 0, len(candidates))
		for id := range candidates {
			docIDs = append(docIDs, id)
		}
		slices.Sort(docIDs)
	}

	return s.grepCandidates(ctx, docIDs, limit, under, re.Match)
}

// grepCandidates preserves file and line order across updates and checks the
// scope before opening files or spending any of the result limit.
func (s *Searcher) grepCandidates(ctx context.Context, docIDs []uint32, limit int, under func(string) bool, match func([]byte) bool) []Match {
	if len(docIDs) == 0 {
		return nil
	}
	paths, reorder := s.snapshotOrder()
	var matches []Match
	var buffer []byte
	confine := pathguard.NewConfiner(s.root)
	for _, docID := range orderedDocIDs(docIDs, paths, reorder) {
		if ctx.Err() != nil {
			break
		}
		if int(docID) >= len(paths) {
			continue
		}
		rel := paths[docID]
		if !under(rel) {
			continue
		}
		f, err := openConfined(confine, s.root, rel)
		if err != nil {
			continue
		}
		if buffer == nil {
			buffer = make([]byte, 64*1024)
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(buffer, 4*1024*1024)
		line := 0
		for scanner.Scan() {
			if ctx.Err() != nil {
				_ = f.Close()
				return matches
			}
			line++
			if match(scanner.Bytes()) {
				matches = append(matches, Match{Path: rel, Line: line, Text: scanner.Text()})
				if limit > 0 && len(matches) >= limit {
					_ = f.Close()
					return matches
				}
			}
		}
		_ = f.Close()
	}
	return matches
}
