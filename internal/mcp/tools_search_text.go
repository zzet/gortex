package mcp

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/secretredact"
)

// enrichedTextMatch is a trigram literal-search hit decorated with the
// graph symbol that encloses the matching line. symbol_id /
// symbol_name are empty for a match in a file-level region with no
// enclosing function / method / type.
type enrichedTextMatch struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Text       string `json:"text"`
	SymbolID   string `json:"symbol_id,omitempty"`
	SymbolName string `json:"symbol_name,omitempty"`
}

// fileRedaction is how redaction changes one file: the redacted text of each
// line it changes (lines), or all when it changes the line structure. ok is
// false when the file could not be read.
type fileRedaction struct {
	ok    bool
	all   bool
	lines map[int]string
	// raw holds the original text of each line in lines.
	raw map[int]string
}

// computeFileRedaction compares a file's content with its redaction.
func (s *Server) computeFileRedaction(language, path string, raw []byte) fileRedaction {
	source := string(raw)
	return compareFileRedaction(source, s.redactForRead(language, path, source))
}

func compareFileRedaction(source, red string) fileRedaction {
	fr := fileRedaction{ok: true}
	if red == source {
		return fr
	}
	before, after := strings.Split(source, "\n"), strings.Split(red, "\n")
	if len(before) != len(after) {
		fr.all = true
		return fr
	}
	fr.lines, fr.raw = map[int]string{}, map[int]string{}
	for i := range before {
		if before[i] != after[i] {
			fr.lines[i+1] = strings.TrimSuffix(after[i], "\r")
			fr.raw[i+1] = strings.TrimSuffix(before[i], "\r")
		}
	}
	return fr
}

// fileRedactionLookup returns a per-request lookup of how redaction changes
// each file, reading and redacting each file at most once. A multi-line value
// (a YAML block scalar, a value on the line after its key, a list under a
// credential key, a PEM body) is only withheld when the whole file is
// redacted, so a line's own redaction is not enough to tell whether it holds
// a secret. abs maps a match path to the file to read; nil resolves graph
// paths.
func (s *Server) fileRedactionLookup(ctx context.Context, abs func(string) (string, bool)) func(path, language string) fileRedaction {
	if abs == nil {
		abs = func(path string) (string, bool) {
			p, err := s.resolveGraphPath(ctx, path)
			return p, err == nil
		}
	}
	var mu sync.Mutex
	cache := map[string]fileRedaction{}
	return func(path, language string) fileRedaction {
		mu.Lock()
		defer mu.Unlock()
		if fr, ok := cache[path]; ok {
			return fr
		}
		fr := fileRedaction{}
		if file, ok := abs(path); ok {
			if raw, err := s.readFileWithinRepo(ctx, file); err == nil {
				fr = s.computeFileRedaction(language, path, raw)
			}
		}
		cache[path] = fr
		return fr
	}
}

// redactTextMatches redacts each match's line and keeps only the rows the
// redacted text alone supports. The text searchers match raw file bytes, so a
// row whose line had a value withheld would otherwise confirm that value: a
// regex or literal probing the secret one character at a time selects the
// row only when its guess is right, while the served text shows only the
// placeholder. Whether a line is redacted is decided over the whole file
// (fileRedactionLookup), so a value spanning lines counts. In regexp mode
// every row whose line was redacted is withheld (an alternation can always
// match the placeholder); in literal mode a row is kept only when the literal
// occurs in the redacted line outside every placeholder — those bytes are on
// disk whatever the secret is. literal, when set, replaces the plain
// substring test (e.g. a word-boundary match). It returns the kept matches,
// their Text redacted, and how many were withheld.
func (s *Server) redactTextMatches(ctx context.Context, matches []trigram.Match, query string, regexpMode bool, literal func(text, query string) bool) ([]trigram.Match, int) {
	if literal == nil {
		literal = strings.Contains
	}
	lookup := s.fileRedactionLookup(ctx, nil)
	kept := matches[:0:0]
	dropped := 0
	for _, m := range matches {
		text := s.redactForRead("", m.Path, m.Text)
		redacted := text != m.Text
		if fr := lookup(m.Path, ""); fr.ok {
			if fr.all {
				redacted, text = true, ""
			} else if line, ok := fr.lines[m.Line]; ok {
				redacted, text = true, line
			}
		}
		if redacted && !redactedLineSupportsQuery(text, query, regexpMode, literal) {
			dropped++
			continue
		}
		m.Text = text
		kept = append(kept, m)
	}
	return kept, dropped
}

func redactedLineSupportsQuery(text, query string, regexpMode bool, literal func(string, string) bool) bool {
	if regexpMode || text == "" {
		return false
	}
	for part := range strings.SplitSeq(text, secretredact.Placeholder) {
		if literal(part, query) {
			return true
		}
	}
	return false
}

// searchRedactedTextMatches runs search with the requested limit, filters the
// rows, and — when the filter withheld redacted rows from a search that
// stopped at its limit — re-runs it with room for them, so a withheld row
// never takes a result slot or changes the truncation signal. It returns the
// kept rows and the searcher's raw row count, less the withheld rows, for the
// limit test.
func searchRedactedTextMatches(limit int, search func(int) ([]trigram.Match, *mcp.CallToolResult), filter func([]trigram.Match) ([]trigram.Match, int)) ([]trigram.Match, int, *mcp.CallToolResult) {
	n := limit
	for attempt := 0; ; attempt++ {
		raw, refusal := search(n)
		if refusal != nil {
			return nil, 0, refusal
		}
		kept, dropped := filter(raw)
		if dropped == 0 || limit <= 0 || len(raw) < n || attempt == 3 {
			return kept, len(raw) - dropped, nil
		}
		n = limit + dropped*(attempt+1)
	}
}

// handleSearchText runs a trigram-accelerated literal code search
// across the indexed repository -- the alt grep backbone. A trigram
// index narrows the file set, then each candidate is scanned to
// confirm the match, so a repo-wide substring search costs roughly
// the size of the matching files rather than the whole tree.
//
// Each hit is enriched with the enclosing graph symbol so an agent
// can see *which function / method* a literal match landed in
// without a follow-up get_symbol call.
func (s *Server) handleSearchText(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query := req.GetString("query", "")
	if query == "" {
		return mcp.NewToolResultError("search_text: query is required"), nil
	}
	if s.indexer == nil && s.multiIndexer == nil {
		return mcp.NewToolResultError("search_text: no indexer available"), nil
	}
	resolved, errResult := s.resolveScope(ctx, req, IntentLocate)
	if errResult != nil {
		return errResult, nil
	}

	limit := req.GetInt("limit", 100)
	if limit < 1 {
		limit = 100
	}
	// The requested value is kept so the response can say the ceiling chose
	// the effective limit rather than the caller: a caller who asked for
	// 100000 and silently got 1000 has no way to tell that from a corpus that
	// held exactly 1000 matches.
	requestedLimit := limit
	if maxLimit := searchTextMaxLimit(); limit > maxLimit {
		limit = maxLimit
	}

	// Multi-repo mode: the daemon owns a MultiIndexer and the per-repo
	// Indexer pointer (s.indexer) is unset or empty-rooted. Fan out
	// across every tracked repo's trigram searcher and stamp repo
	// prefixes on the match paths so downstream tooling sees the same
	// shape graph nodes use. Single-indexer callers (one-shot CLI,
	// tests) fall through to the legacy path.
	//
	// regexp mode runs the same trigram-accelerated backbone through a
	// compiled regular expression instead of a literal substring; a
	// bad pattern surfaces as a tool error rather than zero hits, and
	// the results flow through the identical enclosing-symbol
	// enrichment so callers get the same shape either way.
	useRegexp := req.GetBool("regexp", false)
	pathFilter := s.resolvePathFilter(req, fieldQuery{})
	if view := sourceRequestView(ctx); view != nil {
		return s.handleSourceSearchText(ctx, req, view, query, useRegexp, limit, requestedLimit, resolved, pathFilter)
	}
	pendingFiles, pendingErr := s.pendingTextFiles(ctx, resolved, pathFilter)
	if pendingErr != nil {
		if typed := s.typedProjectionReadRefusal(ctx, req, pendingErr); typed != nil {
			return typed, nil
		}
		return mcp.NewToolResultError("search_text: " + pendingErr.Error()), nil
	}
	var usage sourceTextUsage
	var pendingMatches []enrichedTextMatch
	var excluded map[string]map[string]struct{}
	if len(pendingFiles) > 0 {
		var expression *regexp.Regexp
		if useRegexp {
			expression, pendingErr = regexp.Compile(query)
			if pendingErr != nil {
				return mcp.NewToolResultError("search_text: invalid regexp: " + pendingErr.Error()), nil
			}
		}
		pendingMatches, excluded, pendingErr = s.scanPendingTextFiles(ctx, pendingFiles, query, expression, limit, &usage)
		if pendingErr != nil {
			if typed := s.typedProjectionReadRefusal(ctx, req, pendingErr); typed != nil {
				return typed, nil
			}
			return mcp.NewToolResultError("search_text: " + pendingErr.Error()), nil
		}
	}

	scopedMultiGrep := s.multiIndexer != nil && (resolved.RepoAllow != nil || len(pathFilter) > 0)
	// Normalise and route the raw `path` filters before they ride into
	// the search (#845): the in-search restriction matches repo-relative
	// paths inside each per-repo searcher, so the raw spellings an agent
	// copies back from graph tools ("alpha/pkg/sub") or writes by hand
	// ("./pkg/sub", "pkg\sub", "/pkg/sub") must not silently zero the
	// result. A repo-qualified filter routes to its repo alone;
	// unqualified filters apply to every searched repo.
	var sharedPathPrefixes []string
	var perRepoPathPrefixes map[string][]string
	if s.multiIndexer != nil && len(pathFilter) > 0 {
		sharedPathPrefixes, perRepoPathPrefixes = splitPathFilterForRepos(pathFilter, s.multiIndexer.RepoPrefixes())
	}
	// search runs the trigram search with the searcher limit n. It is a
	// closure so a search whose redaction filter dropped rows can be re-run
	// with room for them (see searchRedactedTextMatches).
	search := func(n int) ([]trigram.Match, *mcp.CallToolResult) {
		var matches []trigram.Match
		var err error
		if len(pendingFiles) > 0 {
			if s.multiIndexer != nil {
				if useRegexp {
					matches, err = s.multiIndexer.GrepRegexpForReposPathsExcept(query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, excluded, n)
				} else {
					matches = s.multiIndexer.GrepTextForReposPathsExcept(query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, excluded, n)
				}
			} else if useRegexp {
				matches, err = s.indexer.GrepRegexpPathsExcept(query, normalizePathPrefixes(pathFilter), excluded[s.indexer.RepoPrefix()], n)
			} else {
				matches = s.indexer.GrepTextPathsExcept(query, normalizePathPrefixes(pathFilter), excluded[s.indexer.RepoPrefix()], n)
			}
			if err != nil {
				return nil, mcp.NewToolResultError("search_text: " + err.Error())
			}
		} else if view := requestViewFromContext(ctx); view.routed() {
			// A request reading through a view answers out of that view's own
			// working copy, or not at all. The canonical searchers below are built
			// over a different tree.
			viewMatches, refusal := s.searchTextInView(ctx, view, query, useRegexp, n)
			if refusal != nil {
				return nil, refusal
			}
			matches = viewMatches
		} else if useRegexp {
			if scopedMultiGrep {
				matches, err = s.multiIndexer.GrepRegexpForReposPaths(query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, n)
			} else if s.multiIndexer != nil {
				matches, err = s.multiIndexer.GrepRegexpPaths(query, normalizePathPrefixes(pathFilter), n)
			} else {
				matches, err = s.indexer.GrepRegexpPaths(query, normalizePathPrefixes(pathFilter), n)
			}
			if err != nil {
				return nil, mcp.NewToolResultError("search_text: invalid regexp: " + err.Error())
			}
		} else if scopedMultiGrep {
			matches = s.multiIndexer.GrepTextForReposPaths(query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, n)
		} else if s.multiIndexer != nil {
			matches = s.multiIndexer.GrepText(query, n)
		} else {
			matches = s.indexer.GrepTextPaths(query, normalizePathPrefixes(pathFilter), n)
		}
		return matches, nil
	}
	var repoPrefixes []string
	if len(pathFilter) > 0 && s.multiIndexer != nil {
		repoPrefixes = s.multiIndexer.RepoPrefixes()
	}
	// filter applies the path and scope filters, then withholds rows whose
	// line had secret values redacted and that the redacted text alone does
	// not support (redactTextMatches), so neither the rows, the counts nor
	// the limit cut depend on a withheld value.
	filter := func(matches []trigram.Match) ([]trigram.Match, int) {
		// Sub-path scoping: a `path` argument or a `scope:`-named saved
		// scope's paths narrow the literal hits to a monorepo service
		// slice. In multi-repo mode MultiIndexer.GrepText stamps a repo
		// prefix onto every match path, so the repo-relative filter is
		// expanded with the tracked repo prefixes before the anchored test.
		if len(pathFilter) > 0 {
			matches = filterTextMatchesByPath(matches, pathFilter, repoPrefixes)
		}
		matches = s.filterTextMatchesByResolvedScope(ctx, matches, resolved)
		return s.redactTextMatches(ctx, matches, query, useRegexp, nil)
	}
	matches, searchedRaw, refusal := searchRedactedTextMatches(limit, search, filter)
	if refusal != nil {
		return refusal, nil
	}

	// Counted BEFORE the path and scope filters, and that ordering is the
	// whole point. The searcher stops at `limit`; the filters then run over
	// what survived, so a response holding 952 matches can be a truncated
	// 1000 rather than a complete 952. Measuring after the filters would miss
	// exactly the case a caller cannot detect on its own. Rows withheld for
	// redaction are not counted: searchRedactedTextMatches re-ran the search
	// with room for them.
	rawMatches := searchedRaw + len(pendingMatches)
	// A re-run with room for withheld rows can return more than limit.
	matches = limitTextMatches(matches, limit)

	enriched, fileIndexes := s.enrichTextMatchesContext(ctx, matches, queryOptionsForResolvedScope(resolved))
	grantMatches, grantErr := s.grantTextMatches(ctx, req, resolved, pathFilter, query, useRegexp, limit, &usage)
	if grantErr != nil {
		return mcp.NewToolResultError("search_text: " + grantErr.Error()), nil
	}
	rawMatches += len(grantMatches)
	if len(grantMatches) > 0 || len(pendingFiles) > 0 {
		enriched = append(enriched, grantMatches...)
		// Current-byte rows carry no stale canonical enclosing-symbol label.
		enriched = append(enriched, pendingMatches...)
		sort.SliceStable(enriched, func(i, j int) bool {
			if enriched[i].Path != enriched[j].Path {
				return enriched[i].Path < enriched[j].Path
			}
			return enriched[i].Line < enriched[j].Line
		})
		if len(enriched) > limit {
			enriched = enriched[:limit]
		}
	}
	s.captureLocalizationSearchText(ctx, enriched, fileIndexes)
	resp := map[string]any{
		"query":   query,
		"matches": enriched,
		"count":   len(enriched),
	}
	// A result bound by `limit` was byte-indistinguishable from a complete
	// one: `count` was set to the same ceiling the array stopped at, so the
	// two corroborated each other at the wrong number. The byte budget has
	// always disclosed its own truncation (`_truncated_by_budget`); this is
	// the limit path's equivalent.
	if searchTextBoundByLimit(rawMatches, limit) {
		stampLimitTruncation(resp, requestedLimit, limit, searchTextTruncationNote)
	}
	// Body-visible disclosure for a repo-narrowed zero (the _meta scope
	// fields are invisible in CLI output and most clients). No recheck
	// here — the note still names the scope and the widen escape hatch.
	if len(enriched) == 0 && len(resolved.RepoAllow) > 0 {
		resp["scope_note"] = scopeZeroNote(resolved, -1)
	}
	stampIndexFileFailureWarning(resp, s.indexFileFailureWarning(ctx, resolved, pathFilter))
	return s.respondScopedJSONOrTOON(ctx, req, resp, resolved)
}

// searchTextDefaultMaxLimit is the ceiling `limit` is clamped to. It has been
// 1000 since search_text was added and is kept as the default so no existing
// caller's response changes shape.
const searchTextDefaultMaxLimit = 1000

// searchTextMaxLimit returns the effective ceiling, overridable through
// GORTEX_SEARCH_TEXT_MAX_LIMIT for the sweep this tool exists to serve —
// search_text is the literal-search backbone agents reach for in place of
// grep, where an unbounded pass is the normal request. An unset, unparseable
// or non-positive value keeps the default rather than lifting the bound: a
// typo must not turn into an unbounded scan.
//
// Raising it is not the fix on its own. Without the disclosure below a higher
// ceiling only moves the silent cliff, which is why the flag lands with it.
func searchTextMaxLimit() int {
	v := strings.TrimSpace(os.Getenv("GORTEX_SEARCH_TEXT_MAX_LIMIT"))
	if v == "" {
		return searchTextDefaultMaxLimit
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return searchTextDefaultMaxLimit
	}
	return n
}

const searchTextTruncationNote = "the search stopped at `limit`, so `count` is a floor rather than a total and the matches are a prefix of the real result set. Raise `limit` (or the GORTEX_SEARCH_TEXT_MAX_LIMIT ceiling) to widen. A `path` filter (when supplied) is applied before this cut, so the floor is a floor of the scoped result set, not of the global one."

// searchTextBoundByLimit reports whether the search stopped because of the
// limit rather than because the corpus ran out.
//
// rawMatches is the count the searcher returned, before the path and scope
// filters. Landing on the effective limit is the signal, and it can fire on a
// corpus holding exactly that many matches — a spurious "verify this" is the
// safe direction to be wrong in, against silently losing most of the result.
func searchTextBoundByLimit(rawMatches, limit int) bool {
	return boundByLimit(rawMatches, limit)
}

// splitPathFilterForRepos normalises the raw `path` filters and routes
// them for the multi-repo in-search restriction (#845). A filter
// qualified with a tracked repo prefix — "alpha/pkg/sub", the spelling
// every graph tool returns and an agent copies back — routes to that
// repo alone as a repo-relative remainder ("" when the filter names
// the repo itself), so it no longer fans out to every repo and silently
// zeroes there. Unqualified filters ("pkg/sub", after the raw forms
// "./pkg/sub", "pkg\sub", "/pkg/sub" are normalised) apply to every
// searched repo — the additive semantics of the expanded post-filter.
// Returns the shared set plus the per-repo remainders; both nil when
// nothing survives normalisation.
func splitPathFilterForRepos(paths []string, repoPrefixes []string) (shared []string, perRepo map[string][]string) {
	norm := normalizePathPrefixes(paths)
	if len(norm) == 0 {
		return nil, nil
	}
	for _, p := range norm {
		bestRepo := ""
		bestLen := 0
		for _, rp := range repoPrefixes {
			rp = strings.Trim(rp, "/")
			if rp != "" && (p == rp || strings.HasPrefix(p, rp+"/")) && len(rp) > bestLen {
				bestRepo, bestLen = rp, len(rp)
			}
		}
		if bestRepo == "" {
			shared = append(shared, p)
			continue
		}
		remainder := ""
		if len(p) > bestLen {
			remainder = p[bestLen+1:]
		}
		if perRepo == nil {
			perRepo = map[string][]string{}
		}
		perRepo[bestRepo] = append(perRepo[bestRepo], remainder)
	}
	return shared, perRepo
}

// filterTextMatchesByPath keeps only the trigram matches whose file
// path sits under one of the anchored sub-path prefixes. repoPrefixes
// carries the tracked repo prefixes (empty in single-repo mode) so a
// repo-relative filter still matches the repo-prefixed paths that
// MultiIndexer.GrepText stamps onto matches in multi-repo mode.
func filterTextMatchesByPath(matches []trigram.Match, paths, repoPrefixes []string) []trigram.Match {
	norm := normalizePathPrefixes(paths)
	if len(norm) == 0 {
		return matches
	}
	prefixes := expandPathPrefixesWithRepos(norm, repoPrefixes)
	out := make([]trigram.Match, 0, len(matches))
	for _, m := range matches {
		if pathMatchesAnyPrefix(m.Path, prefixes) {
			out = append(out, m)
		}
	}
	return out
}

func limitTextMatches(matches []trigram.Match, limit int) []trigram.Match {
	if limit > 0 && len(matches) > limit {
		return matches[:limit]
	}
	return matches
}

func (s *Server) filterTextMatchesByResolvedScope(ctx context.Context, matches []trigram.Match, resolved ResolvedScope) []trigram.Match {
	if resolved.WorkspaceID == "" && resolved.ProjectID == "" && len(resolved.RepoAllow) == 0 {
		return matches
	}
	opts := query.QueryOptions{
		WorkspaceID: resolved.WorkspaceID,
		ProjectID:   resolved.ProjectID,
		RepoAllow:   resolved.RepoAllow,
	}
	// Every match in the batch is attributed through the same reader,
	// so the request-reader lookup is hoisted out of the loop.
	reader := s.readerFor(ctx)
	out := make([]trigram.Match, 0, len(matches))
	for _, m := range matches {
		repo, _, ok := strings.Cut(m.Path, "/")
		// Repo allow-set fast path: a match whose stamped repo prefix
		// is outside the allow-set is dropped outright. Only applies
		// when the first path segment actually names a tracked repo —
		// on an unstamped (standalone-indexer) path the first segment
		// is an ordinary directory and must not be mistaken for a repo
		// prefix. The node-attribution check below stays authoritative
		// either way.
		knownRepo := ok && repo != "" && s.multiIndexer != nil && s.multiIndexer.GetMetadata(repo) != nil
		if len(resolved.RepoAllow) > 0 && knownRepo && !resolved.RepoAllow[repo] {
			continue
		}
		// Fail CLOSED under active narrowing: keep a match only when it
		// can be positively attributed to an in-scope graph node. A match
		// whose path resolves to no node (graph unavailable, or a file the
		// graph never turned into a node) cannot be proven in-scope, so
		// dropping it is the safe choice — keeping it was a latent
		// cross-scope leak.
		if reader == nil {
			continue
		}
		n := reader.GetNode(m.Path)
		if n == nil {
			// Both spellings are forward-slash — a trigram match path by
			// construction, a graph node ID because the indexer folds every
			// key through filepath.ToSlash — so this retry only catches a
			// natively-spelled path that reached the batch from elsewhere.
			if key := graphPathKey(m.Path); key != m.Path {
				n = reader.GetNode(key)
			}
		}
		// GrepTextForRepos stamps the registry prefix onto every match path,
		// and graph file keys carry that same prefix, so the two agree by
		// construction. They used to diverge for a lone repo — which minted
		// unprefixed node IDs — and attribution needed a provenance-gated
		// retry with the prefix stripped, or it fail-closed-dropped every
		// match in a solo daemon.
		if n == nil || !opts.ScopeAllows(n) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// graphPathKey spells a repo-relative path the way graph node IDs spell it:
// forward slashes on every platform, because the indexer folds every key it
// mints through filepath.ToSlash (Indexer.relKey). The repo prefix and the
// remainder therefore share one separator, so no prefix-aware split is
// needed. Identity on POSIX, where a backslash is an ordinary filename byte
// and must survive; on Windows it converts a natively-spelled path
// (filepath.Rel / filepath.Join output) into the graph's spelling, which is
// where the two vocabularies actually meet.
func graphPathKey(path string) string {
	return filepath.ToSlash(path)
}

// enrichTextMatchesContext decorates every trigram match with its enclosing
// graph symbol through the bounded file projection, and returns the same file
// indexes used for enrichment so localization evidence capture never repeats
// the file scan. Storage receives the effective request/session scope; exact
// and Windows path spellings share the request-wide 4096-node budget.
func (s *Server) enrichTextMatchesContext(
	ctx context.Context,
	matches []trigram.Match,
	opts query.QueryOptions,
) ([]enrichedTextMatch, map[string]*fileSymbolIndex) {
	out := make([]enrichedTextMatch, 0, len(matches))
	if len(matches) == 0 {
		return out, nil
	}
	exactPaths := make([]string, 0, len(matches))
	aliasPaths := make([]string, 0, len(matches))
	exactSeen := make(map[string]struct{}, len(matches))
	aliasSeen := make(map[string]struct{}, len(matches))
	byPath := make(map[string][]int, len(matches))
	for i, match := range matches {
		gp := graphPathKey(match.Path)
		byPath[gp] = append(byPath[gp], i)
		if _, duplicate := exactSeen[match.Path]; !duplicate {
			exactSeen[match.Path] = struct{}{}
			exactPaths = append(exactPaths, match.Path)
		}
		if gp != match.Path {
			if _, duplicate := aliasSeen[gp]; !duplicate {
				aliasSeen[gp] = struct{}{}
				aliasPaths = append(aliasPaths, gp)
			}
		}
	}
	orderedPaths := make([]string, 0, len(exactPaths)+len(aliasPaths))
	orderedPaths = append(orderedPaths, exactPaths...)
	for _, alias := range aliasPaths {
		if _, isExact := exactSeen[alias]; !isExact {
			orderedPaths = append(orderedPaths, alias)
		}
	}
	checkTextFile := func(path string, raw []byte) bool {
		idxs := byPath[graphPathKey(path)]
		if len(idxs) == 0 {
			return true
		}
		decoded := indexer.DecodeUTF16Source(raw)
		if len(decoded) == 0 {
			return false
		}
		lines := strings.Split(string(decoded), "\n")
		var (
			fr     fileRedaction
			frDone bool
		)
		for _, idx := range idxs {
			m := matches[idx]
			if m.Line < 1 || m.Line > len(lines) {
				return false
			}
			line := strings.TrimSuffix(lines[m.Line-1], "\r")
			if line == m.Text || s.redactForRead("", m.Path, line) == m.Text {
				continue
			}
			if !frDone {
				fr = s.computeFileRedaction("", m.Path, decoded)
				frDone = true
			}
			redLine, present := fr.lines[m.Line]
			if !fr.ok || fr.all || !present || redLine != m.Text {
				return false
			}
		}
		return true
	}
	indexes := s.verifyFileIndexesWithCheck(ctx, s.readerFor(ctx), orderedPaths, opts, checkTextFile)
	for _, match := range matches {
		enriched := enrichedTextMatch{Path: match.Path, Line: match.Line, Text: s.redactForRead("", match.Path, match.Text)}
		index := fileSymbolIndexForPath(indexes, match.Path)
		if index != nil {
			enriched.SymbolID, enriched.SymbolName = index.find(match.Line)
		}
		out = append(out, enriched)
	}
	return out, indexes
}

func fileSymbolIndexForPath(indexes map[string]*fileSymbolIndex, path string) *fileSymbolIndex {
	if index := indexes[path]; index != nil {
		return index
	}
	if key := graphPathKey(path); key != path {
		return indexes[key]
	}
	return nil
}
