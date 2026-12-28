package trigram

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"math/bits"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/pathguard"
)

// BoundedSearchStats reports whether a search examined its whole candidate
// set. Incomplete is deliberately conservative: a file cap, cancellation,
// unreadable file, scanner error, or result cap can all hide another match.
type BoundedSearchStats struct {
	CandidateFiles int
	ScannedFiles   int
	Incomplete     bool
}

// GrepBounded uses the existing trigram candidate index but bounds both the
// number of opened files and the caller's context. It never builds an index.
func (s *Searcher) GrepBounded(
	ctx context.Context,
	query string,
	limit int,
	maxFiles int,
) ([]Match, BoundedSearchStats) {
	if s == nil || query == "" {
		return nil, BoundedSearchStats{}
	}
	known := s.snapshotPaths()
	candidates := s.candidates(query)
	paths := make([]string, 0, len(candidates))
	for _, docID := range candidates {
		if int(docID) < len(known) {
			paths = append(paths, known[docID])
		}
	}
	return grepPathsBounded(ctx, s.root, paths, query, limit, maxFiles)
}

// GrepLiteralBounded is the localization-oriented warm search. Unlike the
// general grep path, it accepts only identifier-boundary occurrences, keeps at
// most one representative per file, and lets callers prioritize candidate
// classes before the file and result caps are applied.
func (s *Searcher) GrepLiteralBounded(
	ctx context.Context,
	query string,
	limit int,
	maxFiles int,
	preferPath func(string) bool,
) ([]Match, BoundedSearchStats) {
	if s == nil || query == "" {
		return nil, BoundedSearchStats{}
	}
	known := s.snapshotPaths()
	candidates := s.candidates(query)
	paths := make([]string, 0, len(candidates))
	for _, docID := range candidates {
		if int(docID) < len(known) {
			paths = append(paths, known[docID])
		}
	}
	return grepLiteralPathsBounded(ctx, s.root, paths, query, limit, maxFiles, preferPath)
}

// GrepPathsBounded is the cold-search counterpart used before a repository's
// lazy trigram searcher has been built. The supplied paths are already-known
// indexed files; scanning them does not create persistent or in-memory index
// state.
func GrepPathsBounded(
	ctx context.Context,
	root string,
	paths []string,
	query string,
	limit int,
	maxFiles int,
) ([]Match, BoundedSearchStats) {
	return grepPathsBounded(ctx, root, paths, query, limit, maxFiles)
}

// GrepLiteralPathsBounded is the cold counterpart to GrepLiteralBounded. It
// scans only the supplied already-known files and never builds search state.
func GrepLiteralPathsBounded(
	ctx context.Context,
	root string,
	paths []string,
	query string,
	limit int,
	maxFiles int,
	preferPath func(string) bool,
) ([]Match, BoundedSearchStats) {
	return grepLiteralPathsBounded(ctx, root, paths, query, limit, maxFiles, preferPath)
}

// GrepRegexpPathsBounded is the cold, never-builds counterpart to
// Searcher.GrepRegexp. It scans the supplied already-known indexed files
// with the compiled pattern and creates no index state, so a broad
// fan-out can serve a regexp search without building one index per repo.
// pathPrefix, when non-empty, restricts the scan to files under it.
func GrepRegexpPathsBounded(
	ctx context.Context,
	root string,
	paths []string,
	re *regexp.Regexp,
	pathPrefix string,
	limit int,
	maxFiles int,
) ([]Match, BoundedSearchStats) {
	if re == nil {
		return nil, BoundedSearchStats{}
	}
	if pathPrefix != "" {
		kept := make([]string, 0, len(paths))
		for _, rel := range paths {
			if strings.HasPrefix(rel, pathPrefix) {
				kept = append(kept, rel)
			}
		}
		paths = kept
	}
	return grepPathsBoundedMatch(ctx, root, paths, re.Match, limit, maxFiles)
}

func grepPathsBounded(
	ctx context.Context,
	root string,
	paths []string,
	query string,
	limit int,
	maxFiles int,
) ([]Match, BoundedSearchStats) {
	if query == "" {
		return nil, BoundedSearchStats{CandidateFiles: len(paths), Incomplete: ctx.Err() != nil}
	}
	needle := []byte(query)
	return grepPathsBoundedMatch(
		ctx, root, paths,
		func(text []byte) bool { return bytes.Contains(text, needle) },
		limit, maxFiles,
	)
}

// grepPathsBoundedMatch is the shared scanner behind the literal and
// regexp cold paths: it opens each candidate, skips binary content, and
// reports every line the matcher accepts.
func grepPathsBoundedMatch(
	ctx context.Context,
	root string,
	paths []string,
	match func([]byte) bool,
	limit int,
	maxFiles int,
) ([]Match, BoundedSearchStats) {
	stats := BoundedSearchStats{CandidateFiles: len(paths)}
	if match == nil || ctx.Err() != nil {
		stats.Incomplete = ctx.Err() != nil
		return nil, stats
	}
	if maxFiles > 0 && len(paths) > maxFiles {
		paths = paths[:maxFiles]
		stats.Incomplete = true
	}

	matchCapacity := 8
	if limit > 0 && limit < matchCapacity {
		matchCapacity = limit
	}
	matches := make([]Match, 0, matchCapacity)
	scanBuffer := make([]byte, 64*1024)
	sniff := bufio.NewReaderSize(nil, binarySniffBytes)
	confine := pathguard.NewConfiner(root)
	for _, rel := range paths {
		if ctx.Err() != nil {
			stats.Incomplete = true
			break
		}
		f, err := openConfined(confine, root, rel)
		if errors.Is(err, errOutsideRoot) {
			continue
		}
		if err != nil {
			stats.Incomplete = true
			continue
		}
		sniff.Reset(f)
		if readerIsBinary(sniff) {
			// Opaque bytes cannot match a literal text query. Skipping
			// costs nothing in recall and keeps a cold scan from paging
			// megabytes of image or archive content through the scanner.
			_ = f.Close()
			continue
		}
		stats.ScannedFiles++
		scanner := bufio.NewScanner(sniff)
		scanner.Buffer(scanBuffer, 4*1024*1024)
		line := 0
		cancelled := false
		for scanner.Scan() {
			line++
			if ctx.Err() != nil {
				stats.Incomplete = true
				cancelled = true
				break
			}
			if !match(scanner.Bytes()) {
				continue
			}
			matches = append(matches, Match{Path: rel, Line: line, Text: scanner.Text()})
			if limit > 0 && len(matches) >= limit {
				stats.Incomplete = true
				_ = f.Close()
				return matches, stats
			}
		}
		if err := scanner.Err(); err != nil {
			stats.Incomplete = true
		}
		_ = f.Close()
		if cancelled {
			break
		}
	}
	return matches, stats
}

func grepLiteralPathsBounded(
	ctx context.Context,
	root string,
	paths []string,
	query string,
	limit int,
	maxFiles int,
	preferPath func(string) bool,
) ([]Match, BoundedSearchStats) {
	stats := BoundedSearchStats{CandidateFiles: len(paths)}
	if query == "" || ctx.Err() != nil {
		stats.Incomplete = ctx.Err() != nil
		return nil, stats
	}
	needle := []byte(query)
	candidateCount := len(paths)
	paths = selectBoundedPaths(paths, maxFiles, preferPath, query)
	if len(paths) < candidateCount {
		stats.Incomplete = true
	}

	matchCapacity := 8
	if limit > 0 && limit < matchCapacity {
		matchCapacity = limit
	}
	matches := make([]Match, 0, matchCapacity)
	scanBuffer := make([]byte, 64*1024)
	sniff := bufio.NewReaderSize(nil, binarySniffBytes)
	confine := pathguard.NewConfiner(root)
	for _, rel := range paths {
		if ctx.Err() != nil {
			stats.Incomplete = true
			break
		}
		f, err := openConfined(confine, root, rel)
		if errors.Is(err, errOutsideRoot) {
			continue
		}
		if err != nil {
			stats.Incomplete = true
			continue
		}
		sniff.Reset(f)
		if readerIsBinary(sniff) {
			// See grepPathsBounded: opaque bytes hold no identifier.
			_ = f.Close()
			continue
		}
		stats.ScannedFiles++
		scanner := bufio.NewScanner(sniff)
		scanner.Buffer(scanBuffer, 4*1024*1024)
		line := 0
		cancelled := false
		accepted := false
		for scanner.Scan() {
			line++
			if ctx.Err() != nil {
				stats.Incomplete = true
				cancelled = true
				break
			}
			if !containsIdentifierBounded(scanner.Bytes(), needle) {
				continue
			}
			matches = append(matches, Match{Path: rel, Line: line, Text: scanner.Text()})
			accepted = true
			break
		}
		if err := scanner.Err(); err != nil {
			stats.Incomplete = true
		}
		_ = f.Close()
		if cancelled {
			break
		}
		if accepted && limit > 0 && len(matches) >= limit {
			stats.Incomplete = true
			return matches, stats
		}
	}
	return matches, stats
}

// selectBoundedPaths preserves the preferred class (production before tests)
// and orders each class as a deterministic low-discrepancy permutation. The
// query seed changes which evenly distributed prefix is visited first, so a
// bounded scan does not reuse one permanently fixed subset for every literal.
// A non-positive maxFiles means that the shared context and result limit are
// the functional bounds; a positive value remains an emergency I/O ceiling.
func selectBoundedPaths(paths []string, maxFiles int, prefer func(string) bool, query string) []string {
	if len(paths) == 0 {
		return paths
	}
	if prefer != nil {
		paths = prioritizeBoundedPaths(paths, prefer)
	}
	limit := len(paths)
	if maxFiles > 0 && maxFiles < limit {
		limit = maxFiles
	}
	seed := boundedPathSeed(query)
	if prefer == nil {
		return permuteBoundedPaths(paths, limit, seed)
	}

	preferredCount := 0
	for preferredCount < len(paths) && prefer(paths[preferredCount]) {
		preferredCount++
	}
	if preferredCount >= limit {
		return permuteBoundedPaths(paths[:preferredCount], limit, seed)
	}
	selected := make([]string, 0, limit)
	selected = append(selected, permuteBoundedPaths(paths[:preferredCount], preferredCount, seed)...)
	selected = append(selected, permuteBoundedPaths(paths[preferredCount:], limit-preferredCount, mixBoundedPathSeed(seed))...)
	return selected
}

// permuteBoundedPaths uses bit-reversed indexes. Every power-of-two prefix is
// spread across the full input rather than clustered at either lexicographic
// end, and filtering indexes outside a non-power-of-two input still yields a
// complete permutation when limit reaches len(paths).
func permuteBoundedPaths(paths []string, limit int, seed uint64) []string {
	if len(paths) == 0 || limit <= 0 {
		return nil
	}
	if limit > len(paths) {
		limit = len(paths)
	}
	if len(paths) == 1 {
		return []string{paths[0]}
	}

	width := bits.Len(uint(len(paths) - 1))
	space := uint(1) << width
	offset := uint(seed) & (space - 1)
	selected := make([]string, 0, limit)
	for i := uint(0); i < space && len(selected) < limit; i++ {
		idx := bits.Reverse(i^offset) >> (bits.UintSize - width)
		if idx < uint(len(paths)) {
			selected = append(selected, paths[idx])
		}
	}
	return selected
}

func boundedPathSeed(query string) uint64 {
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	hash := offset64
	for i := 0; i < len(query); i++ {
		hash ^= uint64(query[i])
		hash *= prime64
	}
	return mixBoundedPathSeed(hash)
}

func mixBoundedPathSeed(seed uint64) uint64 {
	seed += 0x9e3779b97f4a7c15
	seed = (seed ^ (seed >> 30)) * 0xbf58476d1ce4e5b9
	seed = (seed ^ (seed >> 27)) * 0x94d049bb133111eb
	return seed ^ (seed >> 31)
}

func prioritizeBoundedPaths(paths []string, prefer func(string) bool) []string {
	prioritized := make([]string, 0, len(paths))
	for _, path := range paths {
		if prefer(path) {
			prioritized = append(prioritized, path)
		}
	}
	for _, path := range paths {
		if !prefer(path) {
			prioritized = append(prioritized, path)
		}
	}
	return prioritized
}

func containsIdentifierBounded(text, query []byte) bool {
	for offset := 0; offset <= len(text)-len(query); {
		rel := bytes.Index(text[offset:], query)
		if rel < 0 {
			return false
		}
		start := offset + rel
		end := start + len(query)
		first, _ := utf8.DecodeRune(query)
		last, _ := utf8.DecodeLastRune(query)
		leftOK := !isIdentifierRune(first) || start == 0
		if !leftOK {
			previous, _ := utf8.DecodeLastRune(text[:start])
			leftOK = !isIdentifierRune(previous)
		}
		rightOK := !isIdentifierRune(last) || end == len(text)
		if !rightOK {
			next, _ := utf8.DecodeRune(text[end:])
			rightOK = !isIdentifierRune(next)
		}
		if leftOK && rightOK {
			return true
		}
		// A rejected occurrence can overlap a valid one. Advance only one byte.
		offset = start + 1
	}
	return false
}

func isIdentifierRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
