package mcp

import (
	"context"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	exploreSyntacticAnchorMaxTerms         = 3
	exploreSyntacticAnchorFetch            = 10
	exploreSyntacticAnchorCompetitionFetch = 32
	// A qualified leaf may inspect only the first four ranked files that
	// contain an exact owner declaration.
	exploreQualifiedLeafMaxFiles = 4
)

// exploreSyntacticAnchor is a bounded, implementation-shaped clue copied
// directly from the task. CLI flags and identifier-shaped tokens survive
// prose query shaping poorly, but often name the missing implementation more
// precisely than the surrounding natural language.
type exploreSyntacticAnchor struct {
	task          string
	intent        exploreQueryIntent
	query         string
	source        string
	terms         []string
	compact       string
	qualifiedName string
	// exactNodes carries the indexed declarations a plain task token named
	// verbatim, so the anchor lane never repeats the name lookup that found it.
	exactNodes []*graph.Node
	// mined marks an anchor read out of a pasted code block rather than spelled
	// by the requester. It retrieves and ranks like any other anchor, but the
	// gates that withhold an answer ignore it: a stack frame can name a
	// third-party symbol this repository will never contain.
	mined bool
}

// exploreSyntacticAnchors extracts only syntactically strong, unquoted clues.
// Flags lead because they are explicit user-facing identifiers; snake/camel/
// qualified identifiers follow in first-seen order. Prefix-equivalent forms
// collapse into one anchor, so --replace, replace_all, and Replacer consume a
// single bounded retrieval lane rather than three. Identifiers mined from code
// blocks come last: query shaping discards those blocks, so a stack frame or
// snippet is the only remaining spelling of the symbol it names, but prose the
// author wrote deliberately still owns the slots it can fill.
func exploreSyntacticAnchors(task string) []exploreSyntacticAnchor {
	return exploreSyntacticAnchorsWithIntent(task, classifyExploreQueryIntent(task))
}

func exploreSyntacticAnchorsWithIntent(task string, intent exploreQueryIntent) []exploreSyntacticAnchor {
	out := make([]exploreSyntacticAnchor, 0, exploreSyntacticAnchorMaxTerms)
	tokens := exploreUnquotedCodeTokens(task)
	add := func(raw string, mined bool) {
		anchor, ok := newExploreSyntacticAnchor(raw)
		if !ok {
			return
		}
		for _, existing := range out {
			if exploreSyntacticAnchorEquivalent(existing, anchor) {
				return
			}
		}
		anchor.task = task
		anchor.intent = intent
		anchor.mined = mined
		out = append(out, anchor)
	}

	for _, token := range tokens {
		if !strings.HasPrefix(token, "--") || len(token) <= 2 {
			continue
		}
		flag := strings.TrimLeft(token, "-")
		if assignment := strings.IndexByte(flag, '='); assignment >= 0 {
			flag = flag[:assignment]
		}
		add(flag, false)
		if len(out) == exploreSyntacticAnchorMaxTerms {
			return out
		}
	}

	for lane, laneTokens := range [2][]string{tokens, exploreFencedCodeTokens(task)} {
		for _, token := range laneTokens {
			if strings.HasPrefix(token, "--") || strings.ContainsAny(token, "/\\") {
				continue
			}
			if exploreSyntacticAnchorRuntimeDataPath(token) || !exploreCodeShapedToken(token) {
				continue
			}
			add(token, lane > 0)
			if len(out) == exploreSyntacticAnchorMaxTerms {
				return out
			}
		}
	}
	return out
}

func newExploreSyntacticAnchor(raw string) (exploreSyntacticAnchor, bool) {
	raw = strings.Trim(raw, " \t\r\n()[]{}<>,.;:'\"")
	// Stack traces commonly suffix an otherwise exact source anchor with a
	// decimal line/column (`tree.go:637` or `tree.go:637:12`). Those coordinates
	// are not identifier terms; retaining them makes both lexical lookup and
	// node matching miss the named file.
	for {
		colon := strings.LastIndexByte(raw, ':')
		if colon < 0 || colon == len(raw)-1 {
			break
		}
		digits := true
		for _, r := range raw[colon+1:] {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if !digits {
			break
		}
		raw = raw[:colon]
	}
	if raw == "" {
		return exploreSyntacticAnchor{}, false
	}
	seen := make(map[string]struct{})
	terms := make([]string, 0, 4)
	for _, token := range rerank.Tokenize(raw) {
		term := strings.ToLower(strings.TrimSpace(token))
		if len(term) < 3 {
			continue
		}
		if _, duplicate := seen[term]; duplicate {
			continue
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	if len(terms) == 0 {
		return exploreSyntacticAnchor{}, false
	}
	compact := strings.Join(terms, "")
	if len(compact) < 4 || exploreSyntacticAnchorNoise(compact) {
		return exploreSyntacticAnchor{}, false
	}
	queryTerms := append([]string(nil), terms...)
	if len(terms) > 1 {
		queryTerms = append(queryTerms, strings.Join(terms, "_"), compact)
	}
	query := strings.Join(queryTerms, " ")
	qualifiedName := ""
	if strings.Contains(raw, "::") {
		query = strings.Join(strings.Fields(strings.ReplaceAll(raw, "::", " ")), " ")
		qualifiedName = strings.ReplaceAll(strings.Join(strings.Fields(raw), ""), "::", ".")
	} else if dotted, ok := exploreDottedQualifiedMention(raw); ok {
		query = strings.Join(strings.Fields(strings.ReplaceAll(raw, ".", " ")), " ")
		qualifiedName = dotted
	}
	return exploreSyntacticAnchor{
		query:         query,
		source:        strings.ToLower(raw),
		terms:         terms,
		compact:       compact,
		qualifiedName: qualifiedName,
	}, true
}

func exploreSyntacticAnchorNoise(compact string) bool {
	switch compact {
	case "csharp", "debug", "default", "dotnet", "example", "file", "files", "github", "gitlab", "golang", "help", "javascript", "kotlin", "linux", "macos", "option", "options", "path", "python", "rust", "test", "tests", "typescript", "verbose", "version", "windows":
		return true
	default:
		return false
	}
}

func exploreSyntacticAnchorEquivalent(left, right exploreSyntacticAnchor) bool {
	if left.compact == right.compact {
		return true
	}
	leftQualified := left.qualifiedName != ""
	rightQualified := right.qualifiedName != ""
	if leftQualified != rightQualified {
		qualified, plain := left, right
		if !leftQualified {
			qualified, plain = right, left
		}
		// An explicitly qualified member is complementary to its owner, not a
		// spelling variant of it. Keep both retrieval lanes so a task naming
		// HipChatHandler and HipChatHandler::buildContent can surface the class
		// context and the requested method independently.
		if strings.HasPrefix(qualified.compact, plain.compact) {
			return false
		}
	}
	shorter, longer := left.compact, right.compact
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	return len(shorter) >= 5 && strings.HasPrefix(longer, shorter)
}

func exploreUnquotedCodeTokens(task string) []string {
	var masked strings.Builder
	masked.Grow(len(task))
	var quote rune
	escaped := false
	for _, r := range task {
		if quote != 0 {
			if escaped {
				escaped = false
				masked.WriteRune(' ')
				continue
			}
			if r == '\\' && quote == '"' {
				escaped = true
				masked.WriteRune(' ')
				continue
			}
			if r == quote {
				quote = 0
			}
			masked.WriteRune(' ')
			continue
		}
		if r == '"' || r == '`' {
			quote = r
			masked.WriteRune(' ')
			continue
		}
		masked.WriteRune(r)
	}
	isLegacySplit := func(r rune) bool {
		return r == '/' || r == '\\' || r == '[' || r == ']' || r == '+' || r == '@'
	}
	rawChunks := strings.FieldsFunc(masked.String(), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) &&
			r != '_' && r != '.' && r != ':' && r != '-' && !isLegacySplit(r)
	})
	out := make([]string, 0, len(rawChunks))
	for _, chunk := range rawChunks {
		if !strings.ContainsAny(chunk, "/\\[]+@") {
			out = append(out, chunk)
		} else if sep := strings.LastIndex(chunk, "::"); sep > 0 && exploreDirectorySourcePathToken(chunk[:sep]) {
			out = append(out, chunk[:sep])
			if tail := chunk[sep+2:]; tail != "" {
				out = append(out, strings.FieldsFunc(tail, isLegacySplit)...)
			}
		} else if exploreDirectorySourcePathToken(chunk) {
			out = append(out, chunk)
		} else {
			out = append(out, strings.FieldsFunc(chunk, isLegacySplit)...)
		}
	}
	return out
}

func stripExplorePathLineSuffix(path string) string {
	s := path
	for pass := 0; pass < 4; pass++ {
		prev := s
		s = strings.Trim(strings.TrimSpace(s), "`'\"(){}<>,;?!:")
		for len(s) > 1 && s != ".." && !strings.HasSuffix(s, "/..") && !strings.HasSuffix(s, "\\..") && s[len(s)-1] == '.' {
			s = s[:len(s)-1]
		}
		if sep := strings.LastIndex(s, "::"); sep > 0 {
			s = s[:sep]
		}
		if strings.HasPrefix(s, "[") {
			depth, closeIdx, leadingOpens := 0, -1, 0
			for leadingOpens < len(s) && s[leadingOpens] == '[' {
				leadingOpens++
			}
			for i := 0; i < len(s) && closeIdx < 0; i++ {
				switch s[i] {
				case '[':
					depth++
				case ']':
					if depth--; depth == 0 {
						closeIdx = i
					}
				}
			}
			switch {
			case closeIdx < 0:
				s = s[min(leadingOpens, depth):]
			case closeIdx == len(s)-1:
				s = s[1 : len(s)-1]
			case strings.ContainsAny(s[1:closeIdx], "/\\"):
				s = s[1:closeIdx] + s[closeIdx+1:]
			}
		}
		if strings.HasSuffix(s, "]") {
			segStart := strings.LastIndexAny(s, "/\\") + 1
			excess := 0
			for i := segStart; i < len(s); i++ {
				switch s[i] {
				case '[':
					excess++
				case ']':
					excess--
				}
			}
			for excess < 0 && len(s) > segStart && s[len(s)-1] == ']' {
				s = s[:len(s)-1]
				excess++
			}
		}
		base := s[strings.LastIndexAny(s, "/\\")+1:]
		if loc := exploreLineCoordSuffixRE.FindStringIndex(base); loc != nil && loc[0] > 0 {
			if dot := strings.LastIndexByte(base[:loc[0]], '.'); dot > 0 && dot < loc[0]-1 {
				s = s[:len(s)-len(base)+loc[0]]
			}
		}
		if s == prev {
			break
		}
	}
	return s
}

func exploreDirectorySourcePathToken(chunk string) bool {
	if !strings.ContainsAny(chunk, "/\\") || strings.Contains(chunk, "://") || strings.Contains(chunk, "(*") {
		return false
	}
	cleaned := strings.ReplaceAll(stripExplorePathLineSuffix(chunk), "\\", "/")
	norm := strings.TrimPrefix(cleaned, "./")
	firstSlash, lastSlash := strings.IndexByte(norm, '/'), strings.LastIndexByte(norm, '/')
	if strings.HasPrefix(cleaned, "//") || firstSlash <= 0 || lastSlash <= 0 || lastSlash == len(norm)-1 ||
		!exploreSourceExtension(filepath.Ext(norm[lastSlash+1:])) {
		return false
	}
	for _, suffix := range []string{".ai", ".com", ".dev", ".io", ".net", ".org"} {
		if strings.HasSuffix(strings.ToLower(norm[:firstSlash]), suffix) {
			return false
		}
	}
	for _, seg := range strings.Split(norm, "/") {
		depth := 0
		for i := 0; i < len(seg) && depth >= 0; i++ {
			switch seg[i] {
			case '[':
				depth++
			case ']':
				if depth--; i > 0 && seg[i-1] == '[' {
					return false
				}
			}
		}
		if seg == "" || depth != 0 {
			return false
		}
	}
	return true
}

const (
	exploreSourceRangeSignal      = "explore_source_range"
	exploreCitedFileSignal        = "explore_cited_file"
	exploreSourceRangeMaxAnchors  = 4
	exploreSourceRangeContextSize = 320
	exploreSourceRangeMaxSpan     = 512
	exploreSourceRangeMaxAliases  = 4
	exploreCitedFileLaneBudget    = 1024
	exploreCitedFileNodeLimit     = 256
	exploreCitedFileDataLimit     = 16
)

var (
	exploreSourcePathRE        = regexp.MustCompile(`(?:[A-Za-z0-9_@+.-]+|\[{1,2}\.{0,3}[A-Za-z0-9_-]+\]{1,2})*(?:[\\/](?:[A-Za-z0-9_@+.-]+|\[{1,2}\.{0,3}[A-Za-z0-9_-]+\]{1,2})+)+|(?:[A-Za-z0-9_@+-]+|\[{1,2}\.{0,3}[A-Za-z0-9_-]+\]{1,2})+(?:\.[A-Za-z0-9_@+-]+)+`)
	exploreLineCoordSuffixRE   = regexp.MustCompile("(?i)[`'\"]?:[0-9]{1,8}(?:[-–—:][0-9]{1,8})?[`'\"]?$")
	exploreSourceRangeLineRE   = regexp.MustCompile(`(?i)\blines?\s+([0-9]{1,8})(?:(?:\s+to\s+|\s*[-–—]\s*)([0-9]{1,8}))?`)
	exploreSourceRangeInlineRE = regexp.MustCompile("^[`'\"]?\\s*:([0-9]{1,8})(?:[-–—]([0-9]{1,8}))?")
)

// exploreSourceRangeSpecs pairs an explicit source path with the line citation
// immediately following it. GitHub issue bodies render these as a path and a
// later "Lines X to Y" fragment; stack traces commonly use path:line instead.
// Both shapes are bounded and ignored unless the path has a source extension.
func exploreSourceRangeSpecs(task string) []rangeSpec {
	matches := exploreSourcePathRE.FindAllStringIndex(task, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, exploreSourceRangeMaxAnchors)
	out := make([]rangeSpec, 0, exploreSourceRangeMaxAnchors)
	for index, match := range matches {
		path := stripExplorePathLineSuffix(task[match[0]:match[1]])
		normalizedPath := strings.ReplaceAll(path, "\\", "/")
		if !exploreSourceExtension(filepath.Ext(normalizedPath)) {
			continue
		}
		tailEnd := len(task)
		if index+1 < len(matches) {
			tailEnd = matches[index+1][0]
		}
		if limit := match[1] + exploreSourceRangeContextSize; tailEnd > limit {
			tailEnd = limit
		}
		start, end, ok := exploreSourceRangeLines(task[match[1]:tailEnd])
		if !ok {
			continue
		}
		key := strings.ToLower(normalizedPath) + ":" + strconv.Itoa(start) + "-" + strconv.Itoa(end)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, rangeSpec{File: path, StartLine: start, EndLine: end})
		if len(out) == exploreSourceRangeMaxAnchors {
			break
		}
	}
	return out
}

func exploreSourceRangeLines(tail string) (int, int, bool) {
	match := exploreSourceRangeInlineRE.FindStringSubmatch(tail)
	if match == nil {
		match = exploreSourceRangeLineRE.FindStringSubmatch(tail)
	}
	if len(match) < 2 {
		return 0, 0, false
	}
	start, err := strconv.Atoi(match[1])
	if err != nil || start <= 0 {
		return 0, 0, false
	}
	end := start
	if len(match) > 2 && match[2] != "" {
		if parsed, parseErr := strconv.Atoi(match[2]); parseErr == nil && parsed >= start {
			end = parsed
		}
	}
	if end-start >= exploreSourceRangeMaxSpan {
		end = start + exploreSourceRangeMaxSpan - 1
	}
	return start, end, true
}

// exploreSourceRangeDefinitions chooses the narrowest editable declaration at
// each cited line. Anonymous closures are implementation detail: when a cited
// line falls inside one, the enclosing named method/function remains the useful
// localization symbol (for example FingersCrossedHandler::flushBuffer).
func exploreSourceRangeDefinitions(index *fileSymbolIndex, start, end int) []*graph.Node {
	if index == nil || index.saturated {
		return nil
	}
	if end < start {
		end = start
	}
	if end-start >= exploreSourceRangeMaxSpan {
		end = start + exploreSourceRangeMaxSpan - 1
	}
	seen := make(map[string]struct{})
	out := make([]*graph.Node, 0, 2)
	for line := start; line <= end; line++ {
		var best *graph.Node
		bestSpan := int(^uint(0) >> 1)
		for _, node := range index.syms {
			if node == nil {
				continue
			}
			if node.StartLine > line {
				break
			}
			if node.Kind == graph.KindClosure || node.EndLine < line {
				continue
			}
			span := node.EndLine - node.StartLine
			if best == nil || span < bestSpan {
				best = node
				bestSpan = span
			}
		}
		if best == nil {
			best = index.smallestEnclosing(line)
		}
		if best == nil || best.ID == "" {
			continue
		}
		if _, duplicate := seen[best.ID]; duplicate {
			continue
		}
		seen[best.ID] = struct{}{}
		out = append(out, best)
	}
	return out
}

// exploreSourceRangeGraphPathAliases returns a bounded exact-to-suffix lookup
// order. Benchmark and issue text often prefixes paths with an isolated repo
// label (for example monolog/src/... while a lone repo indexes src/...). The
// exact path always wins; suffixes are only fallback lookup keys.
func exploreSourceRangeGraphPathAliases(graphPath string) []string {
	clean := filepath.ToSlash(filepath.Clean(graphPath))
	if clean == "." || clean == "/" || clean == "" {
		return nil
	}
	clean = strings.TrimPrefix(clean, "./")
	out := make([]string, 0, exploreSourceRangeMaxAliases)
	for len(out) < exploreSourceRangeMaxAliases && clean != "" {
		out = append(out, clean)
		slash := strings.IndexByte(clean, '/')
		if slash < 0 || slash+1 >= len(clean) {
			break
		}
		clean = clean[slash+1:]
	}
	return out
}

// exploreSourceRangeScopedGraphPathAliases maps a task's logical repo label to
// the sole request-scoped graph prefix without consulting the filesystem. Replay
// workspaces commonly index monolog/src/... as monolog-1800/src/.... A resolved
// exact spelling remains authoritative; the scoped spelling is only a bounded
// fallback. Multiple-repo scopes and paths resolved to a foreign repo never use
// that fallback.
func exploreSourceRangeScopedGraphPathAliases(
	rawPath, resolvedGraphPath, resolvedRepoPrefix string,
	scope query.QueryOptions,
) []string {
	resolved := exploreSourceRangeGraphPathAliases(resolvedGraphPath)
	if resolvedRepoPrefix != "" && len(scope.RepoAllow) > 0 &&
		!repoNarrowAdmits(scope.RepoAllow, resolvedRepoPrefix) {
		return nil
	}
	repoPrefix := exploreSourceLiteralSingleRepoPrefix(scope)
	normalizedRaw := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	if exploreSourceRangeTraversalPath(normalizedRaw) {
		return nil
	}
	if repoPrefix == "" {
		return resolved
	}
	if exploreSourceRangeAbsolutePath(normalizedRaw) {
		if len(resolved) == 0 {
			return nil
		}
		return resolved[:1]
	}
	raw := filepath.ToSlash(filepath.Clean(normalizedRaw))
	raw = strings.TrimPrefix(raw, "./")
	if raw == "" || raw == "." || raw == ".." || strings.HasPrefix(raw, "../") {
		return resolved
	}

	relative := raw
	if strings.HasPrefix(relative, repoPrefix+"/") {
		relative = strings.TrimPrefix(relative, repoPrefix+"/")
	} else if slash := strings.IndexByte(relative, '/'); slash > 0 &&
		exploreSourceRangeLogicalRepoLabel(repoPrefix, relative[:slash]) {
		relative = relative[slash+1:]
	}
	scopedPath := repoPrefix + "/" + relative
	out := make([]string, 0, exploreSourceRangeMaxAliases)
	seen := make(map[string]struct{}, exploreSourceRangeMaxAliases)
	add := func(path string) {
		if path == "" || len(out) == exploreSourceRangeMaxAliases {
			return
		}
		if _, duplicate := seen[path]; duplicate {
			return
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	if len(resolved) > 0 {
		add(resolved[0])
	}
	add(scopedPath)
	return out
}

func exploreSourceRangeAbsolutePath(path string) bool {
	if path == "" {
		return false
	}
	if filepath.IsAbs(filepath.FromSlash(path)) || strings.HasPrefix(path, "//") {
		return true
	}
	return len(path) >= 2 && path[1] == ':' &&
		((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z'))
}

func exploreSourceRangeTraversalPath(path string) bool {
	for _, component := range strings.Split(path, "/") {
		if component == ".." {
			return true
		}
	}
	return false
}

func exploreSourceRangeLogicalRepoLabel(repoPrefix, label string) bool {
	if strings.EqualFold(repoPrefix, label) {
		return true
	}
	if len(repoPrefix) <= len(label)+1 || repoPrefix[len(label)] != '-' ||
		!strings.EqualFold(repoPrefix[:len(label)], label) {
		return false
	}
	for _, r := range repoPrefix[len(label)+1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// exploreSourceRangeIndex chooses the exact indexed path when present. If it is
// absent, exactly one suffix alias may resolve; multiple suffix hits are
// deliberately rejected so an explicit citation never promotes an ambiguous
// same-named file.
func exploreSourceRangeIndex(indexes map[string]*fileSymbolIndex, aliases []string) *fileSymbolIndex {
	if len(aliases) == 0 {
		return nil
	}
	if exact := indexes[aliases[0]]; exact != nil {
		return exact
	}
	var resolved *fileSymbolIndex
	for _, alias := range aliases[1:] {
		index := indexes[alias]
		if index == nil {
			continue
		}
		if resolved != nil && resolved != index {
			return nil
		}
		resolved = index
	}
	return resolved
}

// promoteExploreSourceRangeCandidates puts task-cited declarations ahead of
// semantic neighbours without reranking the completed search. Existing
// candidates retain their scores; missing exact declarations are admitted with
// neutral ranks. The syntactic marker protects and labels this task-spelled
// evidence through the existing bounded selection and rendering policy.
func (s *Server) promoteExploreSourceRangeCandidates(
	ctx context.Context,
	task string,
	ordinary []*rerank.Candidate,
	reader graph.Reader,
	scope query.QueryOptions,
) []*rerank.Candidate {
	if s == nil || reader == nil || ctx.Err() != nil {
		return ordinary
	}
	specs := exploreSourceRangeSpecs(task)
	proseFiles := exploreProseDirectorySourceFiles(task, exploreSourceRangeMaxAnchors)
	if len(specs) == 0 && len(proseFiles) == 0 {
		return ordinary
	}
	ctx = withLocalizationFileRequestBudget(ctx)
	budget := localizationFileBudgetFor(ctx)
	type resolvedRange struct {
		spec       rangeSpec
		graphPaths []string
	}
	resolved := make([]resolvedRange, 0, len(specs))
	orderedPaths := make([]string, 0, len(specs)*exploreSourceRangeMaxAliases)
	seenPaths := make(map[string]struct{}, len(specs)*exploreSourceRangeMaxAliases)
	for _, spec := range specs {
		absPath, relPath, err := s.resolveFilePath(ctx, spec.File)
		resolvedGraphPath := ""
		resolvedRepoPrefix := ""
		if err == nil {
			resolvedGraphPath = s.resolveOverlayGraphPath(relPath, absPath)
			if s.multiIndexer != nil {
				resolvedRepoPrefix = matchedRepoPrefix(s.multiIndexer, relPath)
			}
		}
		graphPaths := exploreSourceRangeScopedGraphPathAliases(
			spec.File, resolvedGraphPath, resolvedRepoPrefix, scope,
		)
		if len(graphPaths) == 0 {
			continue
		}
		resolved = append(resolved, resolvedRange{spec: spec, graphPaths: graphPaths})
		for _, graphPath := range graphPaths {
			if _, duplicate := seenPaths[graphPath]; !duplicate {
				seenPaths[graphPath] = struct{}{}
				orderedPaths = append(orderedPaths, graphPath)
			}
		}
	}
	if len(resolved) == 0 && len(proseFiles) == 0 {
		return ordinary
	}
	var indexes map[string]*fileSymbolIndex
	if len(resolved) > 0 {
		indexes = s.buildFileSymbolIndexForOrderedPathsScopedReaderContext(ctx, reader, orderedPaths, scope)
	}
	if ctx.Err() != nil {
		return ordinary
	}
	exactNodes := make([]*graph.Node, 0, len(resolved))
	seenNodes := make(map[string]struct{}, exploreSourceRangeMaxAnchors)
	coveredFiles := make(map[string]struct{}, exploreSourceRangeMaxAnchors)
	for _, item := range resolved {
		if ctx.Err() != nil {
			return ordinary
		}
		index := exploreSourceRangeIndex(indexes, item.graphPaths)
		for _, node := range exploreSourceRangeDefinitions(index, item.spec.StartLine, item.spec.EndLine) {
			if node == nil || !exploreLocalizableKind(node.Kind) || !scope.ScopeAllows(node) ||
				!s.nodeInSessionScope(ctx, node) {
				continue
			}
			if _, duplicate := seenNodes[node.ID]; duplicate {
				continue
			}
			seenNodes[node.ID] = struct{}{}
			if fp := filepath.ToSlash(node.FilePath); fp != "" {
				coveredFiles[fp] = struct{}{}
			}
			exactNodes = append(exactNodes, node)
			if len(exactNodes) == exploreSourceRangeMaxAnchors {
				break
			}
		}
		if len(exactNodes) == exploreSourceRangeMaxAnchors {
			break
		}
	}
	if ctx.Err() != nil {
		return ordinary
	}
	ordinaryByID := make(map[string]*rerank.Candidate, len(ordinary))
	ordinaryPos := make(map[string]int, len(ordinary))
	var ordinaryByFile map[string][]*rerank.Candidate
	needCited := len(proseFiles) > 0 && len(exactNodes) < exploreSourceRangeMaxAnchors
	if needCited {
		ordinaryByFile = make(map[string][]*rerank.Candidate, 8)
	}
	for idx, candidate := range ordinary {
		if candidate == nil || candidate.Node == nil {
			continue
		}
		if _, dup := ordinaryByID[candidate.Node.ID]; !dup {
			ordinaryByID[candidate.Node.ID] = candidate
			ordinaryPos[candidate.Node.ID] = idx
		}
		if needCited && scope.ScopeAllows(candidate.Node) && s.nodeInSessionScope(ctx, candidate.Node) {
			if fp := filepath.ToSlash(candidate.Node.FilePath); fp != "" {
				ordinaryByFile[fp] = append(ordinaryByFile[fp], candidate)
			}
		}
	}
	var citedCandidates []*rerank.Candidate
	if needCited {
		citedCap := budget.reserve(exploreCitedFileLaneBudget)
		citedBudget := &localizationFileRequestBudget{remaining: citedCap}
		defer func() {
			budget.finish(citedCap, citedCap-citedBudget.remaining)
		}()
		intent := classifyExploreQueryIntent(task)
		anchors := exploreSyntacticAnchorsWithIntent(task, intent)
		shapedClass := exploreQueryClass(shapeExploreQuery(task))
		hasProdOrdinary := false
		for _, c := range ordinary {
			if c != nil && c.Node != nil && !exploreDraftIsTestNode(c.Node) {
				hasProdOrdinary = true
				break
			}
		}
		taskWithoutCitedPaths := task
		for _, sp := range specs {
			taskWithoutCitedPaths = strings.ReplaceAll(taskWithoutCitedPaths, sp.File, " ")
			if slash := strings.ReplaceAll(sp.File, "\\", "/"); slash != sp.File {
				taskWithoutCitedPaths = strings.ReplaceAll(taskWithoutCitedPaths, slash, " ")
			}
		}
		for _, rf := range proseFiles {
			taskWithoutCitedPaths = strings.ReplaceAll(taskWithoutCitedPaths, rf.path, " ")
			if slash := strings.ReplaceAll(rf.path, "\\", "/"); slash != rf.path {
				taskWithoutCitedPaths = strings.ReplaceAll(taskWithoutCitedPaths, slash, " ")
			}
		}
		nonPathTerms := exploreTerminalTerms(stripLeadingExploreDirective(taskWithoutCitedPaths))
		pathSymbols := exploreTaskPathSymbolPairs(task)
		primaryScope := s.localizationNodeScopeWithTests(ctx, scope, !intent.test, localizationFileIndexKinds...)
		dataScope := s.localizationNodeScopeWithTests(ctx, scope, !intent.test, graph.KindConstant, graph.KindVariable)
		for _, cited := range proseFiles {
			if len(exactNodes)+len(citedCandidates) >= exploreSourceRangeMaxAnchors || ctx.Err() != nil {
				break
			}
			rawFile := cited.path
			graphPaths := s.exploreCitedFileGraphPaths(ctx, rawFile, scope)
			covered := false
			for _, gp := range graphPaths {
				_, c := coveredFiles[gp]
				covered = covered || c
			}
			localSentence := cited.localSentence
			for _, rf := range proseFiles {
				localSentence = strings.ReplaceAll(localSentence, rf.path, " ")
				if slash := strings.ReplaceAll(rf.path, "\\", "/"); slash != rf.path {
					localSentence = strings.ReplaceAll(localSentence, slash, " ")
				}
			}
			localTerms := exploreTerminalTerms(stripLeadingExploreDirective(localSentence))
			for pathIdx, gp := range graphPaths {
				if covered {
					break
				}
				if exploreDraftIsTestPath(gp) && shapedClass != rerank.QueryClassPath && hasProdOrdinary {
					continue
				}
				ordForFile := ordinaryByFile[gp]
				page, ok := boundedLocalizationFileNodes(ctx, reader, citedBudget, gp, primaryScope, exploreCitedFileNodeLimit)
				if !ok && (ctx.Err() != nil || len(ordForFile) == 0) {
					continue
				}
				hasFileNode := false
				projected := make([]*graph.Node, 0, len(page.Nodes))
				for _, n := range page.Nodes {
					if n != nil && n.Kind == graph.KindFile {
						hasFileNode = true
					} else if n != nil && exploreLocalizableKind(n.Kind) && scope.ScopeAllows(n) && s.nodeInSessionScope(ctx, n) {
						projected = append(projected, n)
					}
				}
				if ok && len(projected) == 0 && len(ordForFile) == 0 && (hasFileNode || pathIdx == len(graphPaths)-1) {
					dataPage, dataOK := boundedLocalizationFileNodes(ctx, reader, citedBudget, gp, dataScope, exploreCitedFileDataLimit)
					if !dataOK {
						continue
					}
					for _, n := range dataPage.Nodes {
						if n != nil && exploreLocalizableKind(n.Kind) && scope.ScopeAllows(n) && s.nodeInSessionScope(ctx, n) {
							projected = append(projected, n)
						}
					}
				}
				selected, explicit, hasLiteralProof := selectExploreCitedFileCandidate(
					task, rawFile, gp, intent, anchors, pathSymbols, ordForFile, ordinaryPos, projected,
				)
				if selected == nil || selected.Node == nil {
					continue
				}
				pathTerms, symbolOnlyTerms := exploreCitedFileTerms(rawFile, selected.Node)
				localOverlap := min(exploreTermSetIntersectionCount(pathTerms, localTerms), 1) +
					exploreTermSetIntersectionCount(symbolOnlyTerms, localTerms)
				taskOverlap := min(exploreTermSetIntersectionCount(pathTerms, nonPathTerms), 1) +
					exploreTermSetIntersectionCount(symbolOnlyTerms, nonPathTerms)
				relevant := shapedClass == rerank.QueryClassPath ||
					len(nonPathTerms) <= 2 ||
					(len(proseFiles) == 1 && len(nonPathTerms) <= 3) ||
					hasLiteralProof ||
					explicit ||
					exploreCandidateMatchesTypedAnchorField(anchors, selected.Node) ||
					localOverlap >= 1 ||
					taskOverlap >= 2
				if !relevant {
					continue
				}
				coveredFiles[gp] = struct{}{}
				if _, dup := seenNodes[selected.Node.ID]; !dup {
					seenNodes[selected.Node.ID] = struct{}{}
					citedCandidates = append(citedCandidates, selected)
				}
				break
			}
		}
	}
	if ctx.Err() != nil || (len(exactNodes) == 0 && len(citedCandidates) == 0) {
		return ordinary
	}
	out := make([]*rerank.Candidate, 0, len(ordinary)+len(exactNodes)+len(citedCandidates))
	promoted := make(map[string]struct{}, len(exactNodes)+len(citedCandidates))
	for _, node := range exactNodes {
		candidate := &rerank.Candidate{Node: node, TextRank: -1, VectorRank: -1}
		if existing := ordinaryByID[node.ID]; existing != nil {
			clone := *existing
			candidate = &clone
		}
		markExploreSyntacticAnchorCandidate(candidate)
		candidate.Signals[exploreSourceRangeSignal] = 1
		out = append(out, candidate)
		promoted[node.ID] = struct{}{}
	}
	for _, selected := range citedCandidates {
		clone := *selected
		if existing := ordinaryByID[selected.Node.ID]; existing != nil {
			clone = *existing
		}
		candidate := &clone
		markExploreSyntacticAnchorCandidate(candidate)
		candidate.Signals[exploreCitedFileSignal] = 1
		out = append(out, candidate)
		promoted[candidate.Node.ID] = struct{}{}
	}
	for _, candidate := range ordinary {
		if candidate == nil || candidate.Node == nil {
			continue
		}
		if _, exact := promoted[candidate.Node.ID]; exact {
			continue
		}
		out = append(out, candidate)
	}
	if ctx.Err() != nil {
		return ordinary
	}
	return out
}

var exploreCitedPathGenericSegments = map[string]struct{}{
	"app": {}, "cmd": {}, "component": {}, "components": {}, "index": {},
	"init": {}, "internal": {}, "lib": {}, "main": {}, "mod": {},
	"page": {}, "pages": {}, "pkg": {}, "src": {},
}

// exploreCitedPathHasIncidentalFraming reports whether the clause immediately
// preceding a prose path match frames it as a passing historical reference,
// comparative contrast, or test reproducer rather than an investigation target.
func exploreCitedPathHasIncidentalFraming(prose string, start int) bool {
	clauseStart := start
	for clauseStart > 0 && start-clauseStart < 64 {
		switch prose[clauseStart-1] {
		case '\n', '\r', '.', ';', '!', '?', ',', '(', ')':
			goto done
		}
		clauseStart--
	}
done:
	if clauseStart >= start {
		return false
	}
	var b strings.Builder
	b.Grow(start - clauseStart + 2)
	b.WriteByte(' ')
	lastSpace := true
	for _, r := range prose[clauseStart:start] {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	if !lastSpace {
		b.WriteByte(' ')
	}
	clause := b.String()
	for _, phrase := range []string{
		" reproducer ", " repro ", " reproduced in ", " reproduced by ",
		" reproduction in ", " reproduction is ", " regression test in ", " test case in ",
		" instead of ", " rather than ", " unlike ",
		" compared to ", " compared with ", " similar to ",
		" differs from ", " different from ",
		" originally from ", " originally in ", " previously from ", " previously in ",
		" inspired by ",
	} {
		if strings.Contains(clause, phrase) {
			return true
		}
	}
	if strings.Contains(clause, " from ") {
		for _, verb := range []string{
			" ported ", " copied ", " migrated ", " moved ", " adapted ", " borrowed ",
			" took ", " taken ", " derived ", " pulled ", " lifted ", " came ",
		} {
			if strings.Contains(clause, verb) {
				return true
			}
		}
	}
	return false
}

type exploreCitedFileSpec struct {
	path          string
	localSentence string
}

func exploreSentenceBoundaryDot(prose string, dotIdx int) bool {
	if dotIdx+1 >= len(prose) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(prose[dotIdx+1:])
	return unicode.IsSpace(next) || strings.ContainsRune("`'\"()[]{}", next)
}

func exploreIsCallParenOpen(s string, openIdx int) bool {
	return openIdx > 0 && (localizationIdentifierByte(s[openIdx-1]) || s[openIdx-1] == ']' || s[openIdx-1] == ')')
}

func exploreMatchingParenOpen(s string, closeIdx, minIdx int) int {
	depth := 1
	for i := closeIdx - 1; i >= minIdx; i-- {
		switch s[i] {
		case '\n', '\r', ';', '!', '?':
			return -1
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func exploreCitedFileLocalSentence(prose string, start, end int) string {
	minStart := max(0, start-120)
	sentStart := start
	for sentStart > minStart {
		ch := prose[sentStart-1]
		if ch == '\n' || ch == '\r' || ch == ';' || ch == '!' || ch == '?' || ch == '(' ||
			(ch == '.' && exploreSentenceBoundaryDot(prose, sentStart-1)) {
			break
		}
		if ch == ')' {
			openIdx := exploreMatchingParenOpen(prose, sentStart-1, minStart)
			if openIdx < 0 {
				break
			}
			sentStart = openIdx
			continue
		}
		sentStart--
	}
	maxEnd := min(len(prose), end+120)
	sentEnd := end
	callParenDepth := 0
	for sentEnd < maxEnd {
		ch := prose[sentEnd]
		if ch == '\n' || ch == '\r' || ch == ';' || ch == '!' || ch == '?' ||
			(ch == '.' && exploreSentenceBoundaryDot(prose, sentEnd)) {
			break
		}
		if ch == '(' {
			if !exploreIsCallParenOpen(prose, sentEnd) {
				break
			}
			callParenDepth++
			sentEnd++
			continue
		}
		if ch == ')' {
			if callParenDepth == 0 {
				break
			}
			callParenDepth--
			sentEnd++
			continue
		}
		sentEnd++
	}
	return prose[sentStart:sentEnd]
}

func exploreProseDirectorySourceFiles(task string, limit int) []exploreCitedFileSpec {
	if limit <= 0 || !strings.ContainsAny(task, "/\\") {
		return nil
	}
	prose := exploreProseTextWithoutCodeBlocks(task)
	matches := exploreSourcePathRE.FindAllStringIndex(prose, -1)
	seen := make(map[string]struct{}, min(limit, len(matches)))
	var out []exploreCitedFileSpec
	for index, match := range matches {
		start, end := match[0], match[1]
		tokStart, tokEnd := start, end
		for tokStart > 0 {
			r, width := utf8.DecodeLastRuneInString(prose[:tokStart])
			if unicode.IsSpace(r) || strings.ContainsRune("`'\"()[]{}<>,;", r) {
				break
			}
			tokStart -= width
		}
		for tokEnd < len(prose) {
			r, width := utf8.DecodeRuneInString(prose[tokEnd:])
			if unicode.IsSpace(r) || strings.ContainsRune("`'\"()[]{}<>,;", r) {
				break
			}
			tokEnd += width
		}
		if strings.Contains(prose[tokStart:tokEnd], "://") || strings.HasPrefix(prose[start:end], "//") ||
			strings.HasPrefix(prose[end:], "(*") {
			continue
		}
		if exploreCitedPathHasIncidentalFraming(prose, start) {
			continue
		}
		tailEnd := min(len(prose), end+exploreSourceRangeContextSize)
		if index+1 < len(matches) && matches[index+1][0] < tailEnd {
			tailEnd = matches[index+1][0]
		}
		if _, _, hasRange := exploreSourceRangeLines(prose[end:tailEnd]); hasRange {
			continue
		}
		cleanPath := stripExplorePathLineSuffix(prose[start:end])
		if !exploreDirectorySourcePathToken(cleanPath) {
			continue
		}
		key := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(cleanPath, "\\", "/"), "./"))
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			out = append(out, exploreCitedFileSpec{
				path:          cleanPath,
				localSentence: exploreCitedFileLocalSentence(prose, start, end),
			})
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

func (s *Server) exploreCitedFileGraphPaths(ctx context.Context, rawPath string, scope query.QueryOptions) []string {
	normalizedRaw := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	if normalizedRaw == "" || exploreSourceRangeTraversalPath(normalizedRaw) {
		return nil
	}
	singleRepo, unambiguous := s.resolveExploreSourceLiteralRepoPrefix("", scope)
	if view := requestViewPathRoot(ctx); view.repoPrefix != "" && singleRepo == "" {
		viewRepo := strings.TrimSuffix(strings.TrimSpace(view.repoPrefix), "/")
		if len(scope.RepoAllow) == 0 || repoNarrowAdmits(scope.RepoAllow, viewRepo) {
			singleRepo = viewRepo
			unambiguous = true
		}
	}
	var out []string
	add := func(p string) {
		p = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "./")
		if p == "" || p == "." || p == "/" || p == ".." || strings.HasPrefix(p, "../") {
			return
		}
		for _, existing := range out {
			if existing == p {
				return
			}
		}
		out = append(out, p)
	}
	// When scope pins one unambiguous repo and rawPath is relative, construct the
	// graph path directly without filesystem stat fanout across sibling repos.
	if unambiguous && !exploreSourceRangeAbsolutePath(normalizedRaw) {
		raw := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(normalizedRaw)), "./")
		if raw == "" || raw == "." || raw == "/" || raw == ".." || strings.HasPrefix(raw, "../") {
			return nil
		}
		if singleRepo != "" {
			relative := raw
			if strings.HasPrefix(relative, singleRepo+"/") {
				relative = strings.TrimPrefix(relative, singleRepo+"/")
			} else if slash := strings.IndexByte(relative, '/'); slash > 0 && exploreSourceRangeLogicalRepoLabel(singleRepo, relative[:slash]) {
				relative = relative[slash+1:]
			}
			add(singleRepo + "/" + relative)
		} else if s.multiIndexer == nil {
			add(raw)
		}
		return out
	}
	// Multi-repo unscoped or absolute path: resolve only when rawPath is absolute
	// or carries an explicit tracked repo prefix to avoid O(repos) stat probing.
	if !exploreSourceRangeAbsolutePath(normalizedRaw) && s.multiIndexer != nil && matchedRepoPrefix(s.multiIndexer, normalizedRaw) == "" {
		return nil
	}
	absPath, relPath, err := s.resolveFilePath(ctx, rawPath)
	if err != nil {
		return nil
	}
	resolvedRepo := ""
	if s.multiIndexer != nil {
		if resolvedRepo = matchedRepoPrefix(s.multiIndexer, relPath); resolvedRepo == "" && absPath != "" {
			resolvedRepo = s.multiIndexer.RepoForFile(absPath)
		}
	} else if s.indexer != nil {
		resolvedRepo = strings.TrimSuffix(strings.TrimSpace(s.indexer.RepoPrefix()), "/")
	}
	if resolvedRepo != "" && len(scope.RepoAllow) > 0 && !repoNarrowAdmits(scope.RepoAllow, resolvedRepo) {
		return nil
	}
	graphPath := s.resolveOverlayGraphPathForRequest(ctx, relPath, absPath)
	add(graphPath)
	if resolvedRepo != "" && !strings.HasPrefix(graphPath, resolvedRepo+"/") {
		add(resolvedRepo + "/" + graphPath)
	}
	return out
}

type explorePathSymbolPair struct {
	anchor string
	symbol string
}

func exploreTaskPathSymbolPairs(task string) []explorePathSymbolPair {
	if !strings.Contains(task, "::") {
		return nil
	}
	var pairs []explorePathSymbolPair
	for _, field := range strings.Fields(task) {
		field = strings.Trim(field, "`'\"()[]{}<>,;?!:.")
		sep := strings.LastIndex(field, "::")
		if sep <= 0 || !strings.ContainsAny(field[:sep], "/\\") {
			continue
		}
		anchor := exploreNormalizedPath(stripExplorePathLineSuffix(field[:sep]))
		symbol := exploreNormalizedAnchor(field[sep+2:])
		if anchor != "" && symbol != "" {
			pairs = append(pairs, explorePathSymbolPair{anchor: anchor, symbol: symbol})
		}
	}
	return pairs
}

func exploreScanCitedFileTextSignals(noPath, base string) (idents, standaloneIdents, bareCalls, baseSymbols map[string]struct{}) {
	idents = make(map[string]struct{}, 16)
	standaloneIdents = make(map[string]struct{}, 16)
	bareCalls = make(map[string]struct{}, 8)
	for i := 0; i < len(noPath); {
		if !localizationIdentifierByte(noPath[i]) {
			i++
			continue
		}
		start := i
		for i < len(noPath) && localizationIdentifierByte(noPath[i]) {
			i++
		}
		tok := noPath[start:i]
		isFileQualifiedMember := false
		if start >= 2 && noPath[start-2] == ':' && noPath[start-1] == ':' {
			qStart := start - 2
			for qStart > 0 {
				r, w := utf8.DecodeLastRuneInString(noPath[:qStart])
				if unicode.IsSpace(r) || strings.ContainsRune("`'\"()[]{}<>,;", r) {
					break
				}
				qStart -= w
			}
			isFileQualifiedMember = strings.ContainsAny(noPath[qStart:start-2], "./\\")
		}
		if len(tok) >= 3 && !isFileQualifiedMember {
			idents[tok] = struct{}{}
			// A dotted/member receiver such as `accountStore.fetchPaymentList()`
			// names the member call, not a 1-line local variable declaration.
			isMemberReceiver := i < len(noPath) &&
				((noPath[i] == '.' && i+1 < len(noPath) && localizationIdentifierByte(noPath[i+1])) ||
					(noPath[i] == '?' && i+2 < len(noPath) && noPath[i+1] == '.' && localizationIdentifierByte(noPath[i+2])) ||
					(noPath[i] == ':' && i+1 < len(noPath) && noPath[i+1] == ':') ||
					(noPath[i] == '-' && i+1 < len(noPath) && noPath[i+1] == '>'))
			if !isMemberReceiver {
				standaloneIdents[tok] = struct{}{}
			}
		}
		after := i
		for after < len(noPath) && (noPath[after] == ' ' || noPath[after] == '\t') {
			after++
		}
		if after < len(noPath) && noPath[after] == '(' {
			// Match exploreQueryHasBareCallAnchor: exclude calls qualified by a
			// PascalCase/type receiver (`Owner.fn(` or `Pkg::fn(`).
			segEnd := -1
			if start >= 2 && noPath[start-2] == ':' && noPath[start-1] == ':' {
				segEnd = start - 2
			} else if start >= 1 && noPath[start-1] == '.' {
				segEnd = start - 1
			}
			qualified := false
			if segEnd > 0 {
				segStart := segEnd
				for segStart > 0 && localizationIdentifierByte(noPath[segStart-1]) {
					segStart--
				}
				prevSeg := noPath[segStart:segEnd]
				qualified = len(prevSeg) >= 2 && exploreASCIIUpper(prevSeg[0]) && exploreIdentifierSegment(prevSeg)
			}
			if !qualified {
				bareCalls[tok] = struct{}{}
			}
		}
	}
	if base != "" && strings.Contains(noPath, "::") {
		lower := strings.ToLower(noPath)
		prefix := strings.ToLower(base) + "::"
		for offset := 0; offset+len(prefix) < len(lower); {
			idx := strings.Index(lower[offset:], prefix)
			if idx < 0 {
				break
			}
			start := offset + idx
			beforeOK := start == 0
			if !beforeOK {
				prevR, _ := utf8.DecodeLastRuneInString(lower[:start])
				beforeOK = !unicode.IsLetter(prevR) && !unicode.IsDigit(prevR) &&
					!strings.ContainsRune("_$/\\.-+@", prevR)
			}
			if beforeOK {
				symStart := start + len(prefix)
				symEnd := symStart
				for symEnd < len(lower) {
					r, w := utf8.DecodeRuneInString(lower[symEnd:])
					if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
						break
					}
					symEnd += w
				}
				if symEnd > symStart {
					if baseSymbols == nil {
						baseSymbols = make(map[string]struct{}, 4)
					}
					baseSymbols[lower[symStart:symEnd]] = struct{}{}
				}
			}
			offset = start + 1
		}
	}
	return idents, standaloneIdents, bareCalls, baseSymbols
}

func exploreCitedFileTerms(rawFile string, node *graph.Node) (pathTerms, symbolOnlyTerms map[string]struct{}) {
	pathTerms = make(map[string]struct{}, 6)
	slash := strings.ReplaceAll(rawFile, "\\", "/")
	if ext := filepath.Ext(slash); ext != "" {
		slash = strings.TrimSuffix(slash, ext)
	}
	for term := range exploreTerminalTerms(slash) {
		if _, generic := exploreCitedPathGenericSegments[term]; !generic {
			pathTerms[term] = struct{}{}
		}
	}
	if node != nil {
		symbolOnlyTerms = make(map[string]struct{}, 6)
		for term := range exploreTerminalTerms(node.Name + " " + node.QualName) {
			if _, inPath := pathTerms[term]; !inPath {
				symbolOnlyTerms[term] = struct{}{}
			}
		}
	}
	return pathTerms, symbolOnlyTerms
}

func exploreTermSetIntersectionCount(a, b map[string]struct{}) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	count := 0
	for term := range a {
		if _, hit := b[term]; hit {
			count++
		}
	}
	return count
}

func selectExploreCitedFileCandidate(
	task, rawFile, resolvedPath string, intent exploreQueryIntent,
	anchors []exploreSyntacticAnchor, pathSymbols []explorePathSymbolPair,
	ord []*rerank.Candidate, ordPos map[string]int, projected []*graph.Node,
) (*rerank.Candidate, bool, bool) {
	noPath := strings.ReplaceAll(strings.ReplaceAll(task, rawFile, " "), strings.ReplaceAll(rawFile, "\\", "/"), " ")
	base := filepath.Base(strings.ReplaceAll(resolvedPath, "\\", "/"))
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	idents, standaloneIdents, bareCalls, baseSymbols := exploreScanCitedFileTextSignals(noPath, base)
	var filePathSymbols map[string]struct{}
	if len(pathSymbols) > 0 {
		probeNode := &graph.Node{FilePath: resolvedPath}
		if len(ord) > 0 && ord[0] != nil && ord[0].Node != nil {
			probeNode = ord[0].Node
		} else if len(projected) > 0 && projected[0] != nil {
			probeNode = projected[0]
		}
		normResolved := exploreNormalizedPath(nodeDisplayPath(probeNode))
		for _, pair := range pathSymbols {
			if exploreNodeMatchesDirectoryPathAnchor(probeNode, normResolved, pair.anchor, true) {
				if filePathSymbols == nil {
					filePathSymbols = make(map[string]struct{}, 4)
				}
				filePathSymbols[pair.symbol] = struct{}{}
			}
		}
	}
	var best *rerank.Candidate
	var bestKey [4]int
	bestExplicit, bestLiteralProof := false, false
	seen := make(map[string]struct{}, len(ord)+len(projected))
	consider := func(c *rerank.Candidate, inOrd bool, pos int) {
		n := c.Node
		if n == nil || n.ID == "" || !exploreLocalizableKind(n.Kind) || !exploreCodeDefinitionKind(n.Kind) {
			return
		}
		if _, dup := seen[n.ID]; dup {
			return
		}
		seen[n.ID] = struct{}{}
		sameStem := strings.EqualFold(strings.TrimSpace(n.Name), stem)
		namedIdent := false
		if !sameStem && exploreCodeShapedToken(n.Name) {
			if exploreDataDefinitionKind(n.Kind) {
				_, namedIdent = standaloneIdents[n.Name]
			} else {
				_, namedIdent = idents[n.Name]
			}
		}
		pathSymMatch := false
		if len(baseSymbols) > 0 {
			_, pathSymMatch = baseSymbols[strings.ToLower(strings.TrimSpace(n.Name))]
		}
		if !pathSymMatch && len(filePathSymbols) > 0 {
			normName := exploreNormalizedAnchor(n.Name)
			normQual := exploreNormalizedAnchor(n.QualName)
			if normQual == "" {
				normQual = normName
			}
			if _, hit := filePathSymbols[normName]; hit {
				pathSymMatch = true
			} else if _, hit := filePathSymbols[normQual]; hit {
				pathSymMatch = true
			} else {
				for sym := range filePathSymbols {
					if strings.HasSuffix(normQual, " "+sym) {
						pathSymMatch = true
						break
					}
				}
			}
		}
		bareCallMatch := false
		if strings.Contains(n.Name, "::") || strings.Contains(n.Name, ".") {
			bareCallMatch = exploreQueryHasBareCallAnchor(noPath, n.Name)
		} else {
			_, bareCallMatch = bareCalls[strings.TrimSpace(n.Name)]
		}
		explicit := pathSymMatch || bareCallMatch || namedIdent
		if inOrd && exploreIsUnrequestedInlineTestNode(n, intent) && !explicit && !exploreQueryHasBacktickedTestIdent(task, n) {
			return
		}
		literalProof := c.Signals[exploreContentRecallExactSignal] > 0 || c.Signals[exploreSourceLiteralSignal] > 0 || c.Signals[exploreSourceLiteralCalleeSignal] > 0
		bits := 0
		for i, ok := range [5]bool{
			inOrd,
			!exploreDataDefinitionKind(n.Kind) || exploreCandidateMatchesTypedAnchorField(anchors, n),
			(ext == ".vue" || ext == ".svelte" || ext == ".astro") && n.Kind == graph.KindType && sameStem && n.StartLine == 1,
			explicit,
			literalProof,
		} {
			if ok {
				bits |= 1 << i
			}
		}
		key := [4]int{bits, -pos, max(0, n.EndLine-n.StartLine), -n.StartLine}
		for k := 0; best != nil && k < 4; k++ {
			if key[k] != bestKey[k] {
				if key[k] > bestKey[k] {
					best, bestKey, bestExplicit, bestLiteralProof = c, key, explicit, literalProof
				}
				return
			}
		}
		if best == nil || n.ID < best.Node.ID {
			best, bestKey, bestExplicit, bestLiteralProof = c, key, explicit, literalProof
		}
	}
	for _, c := range ord {
		if c != nil && c.Node != nil {
			consider(c, true, ordPos[c.Node.ID])
		}
	}
	for _, n := range projected {
		consider(&rerank.Candidate{Node: n, TextRank: -1, VectorRank: -1}, false, len(ordPos))
	}
	return best, bestExplicit, bestLiteralProof
}

func exploreSyntacticAnchorRuntimeDataPath(token string) bool {
	lower := strings.ToLower(strings.Trim(token, "-_.:()[]{}<>,;'\""))
	for _, suffix := range []string{".txt", ".log", ".csv", ".tsv"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func exploreCodeShapedToken(token string) bool {
	token = strings.Trim(token, "-_.:")
	first, _ := utf8.DecodeRuneInString(token)
	if token == "" || len(token) > 128 || (!unicode.IsLetter(first) && first != '_') {
		return false
	}
	lower := strings.ToLower(token)
	for _, suffix := range []string{".ai", ".com", ".dev", ".io", ".net", ".org"} {
		if strings.HasSuffix(lower, suffix) {
			return false
		}
	}
	// Route-registration examples such as r.GET("/users/:id") describe
	// runtime input, not implementation anchors. They otherwise consume the
	// three-slot syntactic budget ahead of a later stack-trace file/symbol.
	if dot := strings.LastIndex(token, "."); dot >= 0 && dot < len(token)-1 {
		member := token[dot+1:]
		if member == strings.ToUpper(member) {
			switch member {
			case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "CONNECT", "TRACE":
				return false
			}
		}
	}
	if strings.Contains(token, "_") || strings.Contains(token, "::") || strings.Contains(token, ".") {
		return true
	}
	var previous rune
	for _, r := range token {
		if previous != 0 && (unicode.IsLower(previous) || unicode.IsDigit(previous)) && unicode.IsUpper(r) {
			return true
		}
		previous = r
	}
	return false
}

func exploreSyntacticAnchorMatchesNode(anchor exploreSyntacticAnchor, node *graph.Node) bool {
	if node == nil {
		return false
	}
	return exploreSyntacticAnchorMatchesIdentifier(anchor, node.Name) ||
		exploreSyntacticAnchorMatchesIdentifier(anchor, node.QualName) ||
		(anchor.qualifiedName != "" && exploreSyntacticAnchorMatchesIdentifier(anchor, node.ID)) ||
		exploreSyntacticAnchorMatchesPath(anchor, node)
}

// exploreTaskQualifiedSyntacticAnchors extracts explicit qualified member
// anchors once from the untouched task so a late Owner::member anchor survives
// long-report query shaping and truncation without rescanning per node.
// Only multiline report-sized tasks use this route; ordinary prose and bare
// identifiers continue to rely on the shaped query.
func exploreTaskQualifiedSyntacticAnchors(task string, intent exploreQueryIntent) []exploreSyntacticAnchor {
	if utf8.RuneCountInString(task) < shapeMinReportChars || !strings.ContainsAny(task, "\r\n") {
		return nil
	}
	var qualified []exploreSyntacticAnchor
	for _, anchor := range exploreSyntacticAnchorsWithIntent(task, intent) {
		if anchor.qualifiedName != "" {
			qualified = append(qualified, anchor)
		}
	}
	return qualified
}

func exploreQualifiedSyntacticAnchorsMatchNode(anchors []exploreSyntacticAnchor, node *graph.Node) bool {
	if len(anchors) == 0 || node == nil || node.Kind == graph.KindType || node.Kind == graph.KindInterface {
		return false
	}
	for _, anchor := range anchors {
		if anchor.qualifiedName != "" &&
			(exploreSyntacticAnchorMatchesIdentifier(anchor, node.ID) ||
				exploreSyntacticAnchorMatchesIdentifier(anchor, node.QualName)) {
			return true
		}
	}
	return false
}

func exploreSyntacticAnchorMatchesPath(anchor exploreSyntacticAnchor, node *graph.Node) bool {
	if node == nil || !strings.ContainsAny(anchor.source, ".\\/") {
		return false
	}
	want := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(anchor.source), "\\", "/"))
	got := strings.ToLower(strings.ReplaceAll(nodeDisplayPath(node), "\\", "/"))
	return want != "" && got != "" && (got == want || strings.HasSuffix(got, "/"+want))
}

func exploreSyntacticAnchorMatchesIdentifier(anchor exploreSyntacticAnchor, identifier string) bool {
	identifierTerms := rerank.Tokenize(identifier)
	if len(identifierTerms) == 0 {
		return false
	}
	compact := strings.ToLower(strings.Join(identifierTerms, ""))
	if strings.HasPrefix(compact, anchor.compact) ||
		(len(compact) >= 5 && strings.HasPrefix(anchor.compact, compact)) {
		return true
	}
	for _, anchorTerm := range anchor.terms {
		matched := false
		for _, identifierTerm := range identifierTerms {
			identifierTerm = strings.ToLower(identifierTerm)
			if strings.HasPrefix(identifierTerm, anchorTerm) ||
				(len(identifierTerm) >= 4 && strings.HasPrefix(anchorTerm, identifierTerm)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func exploreSyntacticAnchorEligibleKind(node *graph.Node) bool {
	if node == nil {
		return false
	}
	switch node.Kind {
	case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindMacro:
		return true
	default:
		return false
	}
}

func exploreSyntacticAnchorEligibleNode(node *graph.Node) bool {
	if node == nil {
		return false
	}
	if isTest, _ := node.Meta["is_test"].(bool); isTest {
		return false
	}
	return exploreSyntacticAnchorEligibleKind(node)
}

func exploreSyntacticAnchorEligibleNodeWithIntent(task string, intent exploreQueryIntent, node *graph.Node) bool {
	return node != nil && exploreSyntacticAnchorEligibleKind(node) && !exploreLocalizationTestLaneNodeWithIntent(task, node, intent)
}

func exploreSyntacticAnchorNodeStrength(anchor exploreSyntacticAnchor, node *graph.Node) int {
	if !exploreSyntacticAnchorEligibleKind(node) || !exploreSyntacticAnchorMatchesNode(anchor, node) ||
		!exploreSyntacticAnchorEligibleNodeWithIntent(anchor.task, anchor.intent, node) {
		return 0
	}
	return exploreSyntacticAnchorNodeStrengthUnchecked(anchor, node)
}

func exploreSyntacticAnchorNodeStrengthUnchecked(anchor exploreSyntacticAnchor, node *graph.Node) int {
	identifierTerms := rerank.Tokenize(node.Name)
	strength := 0
	if exploreSyntacticAnchorMatchesPath(anchor, node) {
		strength = 4
	}
	for _, anchorTerm := range anchor.terms {
		best := 0
		for _, rawIdentifierTerm := range identifierTerms {
			identifierTerm := strings.ToLower(rawIdentifierTerm)
			switch {
			case identifierTerm == anchorTerm:
				best = max(best, 3)
			case strings.HasPrefix(identifierTerm, anchorTerm):
				suffix := strings.TrimPrefix(identifierTerm, anchorTerm)
				if suffix == "r" || suffix == "er" || suffix == "or" || suffix == "impl" {
					best = max(best, 2)
				} else {
					best = max(best, 1)
				}
			case len(identifierTerm) >= 4 && strings.HasPrefix(anchorTerm, identifierTerm):
				best = max(best, 1)
			}
		}
		strength += best
	}
	switch node.Kind {
	case graph.KindFunction, graph.KindMethod:
		strength += 3
	case graph.KindMacro:
		strength += 2
	case graph.KindType:
		strength++
	}
	if len(identifierTerms) > 1 {
		strength++
	}
	return strength
}

func exploreSyntacticAnchorCandidate(
	anchor exploreSyntacticAnchor,
	candidates []*rerank.Candidate,
	scope query.QueryOptions,
	usedIDs, usedFiles map[string]struct{},
) *rerank.Candidate {
	return exploreSyntacticAnchorCandidateWithTie(
		anchor, candidates, scope, usedIDs, usedFiles, false,
	)
}

func exploreSyntacticAnchorCompetingCandidate(
	anchor exploreSyntacticAnchor,
	candidates []*rerank.Candidate,
	scope query.QueryOptions,
	usedIDs, usedFiles map[string]struct{},
) *rerank.Candidate {
	return exploreSyntacticAnchorCandidateWithTie(
		anchor, candidates, scope, usedIDs, usedFiles, true,
	)
}

func exploreSyntacticAnchorCandidateWithTie(
	anchor exploreSyntacticAnchor,
	candidates []*rerank.Candidate,
	scope query.QueryOptions,
	usedIDs, usedFiles map[string]struct{},
	preferImplementation bool,
) *rerank.Candidate {
	var best *rerank.Candidate
	bestStrength := 0
	bestDiverse := false
	bestSpan := 0
	bestNameWidth := 0
	for _, candidate := range candidates {
		if candidate == nil || !exploreSyntacticAnchorEligibleKind(candidate.Node) ||
			!scope.ScopeAllows(candidate.Node) || !exploreSyntacticAnchorMatchesNode(anchor, candidate.Node) ||
			!exploreSyntacticAnchorEligibleNodeWithIntent(anchor.task, anchor.intent, candidate.Node) {
			continue
		}
		if _, used := usedIDs[candidate.Node.ID]; used {
			continue
		}
		strength := exploreSyntacticAnchorNodeStrengthUnchecked(anchor, candidate.Node)
		_, repeatedFile := usedFiles[candidate.Node.FilePath]
		diverse := !repeatedFile
		span := max(0, candidate.Node.EndLine-candidate.Node.StartLine)
		nameWidth := len(strings.TrimSpace(candidate.Node.Name))
		if best == nil || strength > bestStrength ||
			(strength == bestStrength && diverse && !bestDiverse) ||
			(preferImplementation && strength == bestStrength && diverse == bestDiverse && nameWidth < bestNameWidth) ||
			(preferImplementation && strength == bestStrength && diverse == bestDiverse && nameWidth == bestNameWidth && span > bestSpan) {
			best = candidate
			bestStrength = strength
			bestDiverse = diverse
			bestSpan = span
			bestNameWidth = nameWidth
		}
	}
	return best
}

// A bare one-term flag can match several equally strong compound callables.
// Fetch the existing bounded lexical lane only for that ambiguity class; the
// ordinary selector remains unchanged for every other anchor.
func exploreSyntacticAnchorNeedsLexicalCompetition(anchor exploreSyntacticAnchor, candidate *rerank.Candidate) bool {
	if candidate == nil || candidate.Node == nil || len(anchor.terms) != 1 ||
		exploreSyntacticAnchorMatchesPath(anchor, candidate.Node) {
		return false
	}
	switch candidate.Node.Kind {
	case graph.KindFunction, graph.KindMethod:
	default:
		return false
	}
	identifierTerms := rerank.Tokenize(candidate.Node.Name)
	if len(identifierTerms) < 2 {
		return false
	}
	for _, term := range identifierTerms {
		if strings.EqualFold(term, anchor.terms[0]) {
			return true
		}
	}
	return false
}

// Ambiguous one-term flags such as --replace often have many prefix-sharing
// helpers. Widen only that bounded lexical lane so the concrete implementation
// (for example replace_all) can compete with generic helpers such as
// replace_separator; ordinary identifiers retain the smaller fetch.
func exploreSyntacticAnchorFetchLimit(anchor exploreSyntacticAnchor, candidate *rerank.Candidate) int {
	if exploreSyntacticAnchorNeedsLexicalCompetition(anchor, candidate) {
		return exploreSyntacticAnchorCompetitionFetch
	}
	return exploreSyntacticAnchorFetch
}

func exploreSyntacticAnchorReusesProtected(
	anchor exploreSyntacticAnchor,
	candidates []*rerank.Candidate,
	usedIDs map[string]struct{},
) string {
	qualifiedMember := anchor.qualifiedName != ""
	for _, candidate := range candidates {
		if candidate == nil || candidate.Node == nil {
			continue
		}
		if qualifiedMember && (candidate.Node.Kind == graph.KindType || candidate.Node.Kind == graph.KindInterface) {
			continue
		}
		if _, used := usedIDs[candidate.Node.ID]; used && exploreSyntacticAnchorMatchesNode(anchor, candidate.Node) {
			return candidate.Node.ID
		}
	}
	return ""
}

// exploreExactQualifiedAnchorCandidate resolves the parser's exact member name
// before the bounded lexical lane. Graph nodes commonly store only the terminal
// method Name while the ID tail carries Owner.member, so query both exact forms.
// If those exact point lookups cannot select a qualified node, one final lane
// may inspect up to four already-ranked files that contain an exact owner
// declaration. It never performs a substring or corpus-wide scan.
func (s *Server) exploreExactQualifiedAnchorCandidate(
	ctx context.Context,
	anchor exploreSyntacticAnchor,
	ordinary []*rerank.Candidate,
	scope query.QueryOptions,
	usedIDs, usedFiles map[string]struct{},
) *rerank.Candidate {
	if s == nil || anchor.qualifiedName == "" || ctx.Err() != nil {
		return nil
	}
	reader := s.readerFor(ctx)
	if reader == nil {
		return nil
	}
	names := []string{anchor.qualifiedName}
	if dot := strings.LastIndexByte(anchor.qualifiedName, '.'); dot >= 0 && dot < len(anchor.qualifiedName)-1 {
		names = []string{anchor.qualifiedName[dot+1:], anchor.qualifiedName}
	}
	candidates := make([]*rerank.Candidate, 0, exploreSyntacticAnchorFetch)
	seen := make(map[string]struct{}, exploreSyntacticAnchorFetch)
	for _, name := range names {
		remaining := exploreSyntacticAnchorFetch - len(candidates)
		if remaining <= 0 {
			break
		}
		page, ok := boundedLocalizationExactName(
			ctx,
			reader,
			name,
			s.localizationNodeScopeWithTests(ctx, scope, !anchor.intent.test, graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface, graph.KindMacro),
			remaining,
		)
		if !ok {
			return nil
		}
		for _, node := range page.Nodes {
			if node == nil || !s.nodeInSessionScope(ctx, node) {
				continue
			}
			if _, duplicate := seen[node.ID]; duplicate {
				continue
			}
			seen[node.ID] = struct{}{}
			candidates = append(candidates, &rerank.Candidate{Node: node, VectorRank: -1})
			if len(candidates) == exploreSyntacticAnchorFetch {
				break
			}
		}
		if len(candidates) == exploreSyntacticAnchorFetch {
			break
		}
	}
	if candidate := exploreSyntacticAnchorCandidate(anchor, candidates, scope, usedIDs, usedFiles); candidate != nil {
		return candidate
	}
	cand := s.exploreQualifiedLeafCandidate(ctx, reader, anchor, ordinary, scope, usedIDs, usedFiles)
	if cand != nil && !exploreSyntacticAnchorEligibleNodeWithIntent(anchor.task, anchor.intent, cand.Node) {
		return nil
	}
	return cand
}

// gatherExploreSyntacticAnchorCandidates performs a tiny lexical retrieval for
// each anchor not represented by the ordinary over-fetch pool. Only after that
// identifier lane misses do we invoke the existing request-local source scan.
// One diverse node per anchor is retained; no source body is persisted.
func markExploreSyntacticAnchorCandidate(candidate *rerank.Candidate) {
	if candidate == nil {
		return
	}
	// Candidate clones elsewhere in the reranking pipeline may share the same
	// signal map. Copy before tagging so provenance cannot leak to an unselected
	// sibling through that shallow clone.
	signals := make(map[string]float64, len(candidate.Signals)+2)
	for name, value := range candidate.Signals {
		signals[name] = value
	}
	// The concept marker preserves the row in existing bounded selectors; the
	// dedicated marker survives into rendered provenance so PRIMARY confidence
	// can distinguish an explicit task-spelled anchor from a semantic neighbour.
	signals[exploreConceptComplementSignal] = 1
	signals[exploreSyntacticAnchorSignal] = 1
	candidate.Signals = signals
}

// exploreAnchorPoolCandidate prefers the already-ranked object for a node the
// ordinary pool holds, so protecting an anchor never discards its channel
// ranks, and reports whether the pool owned it.
func exploreAnchorPoolCandidate(
	ordinary []*rerank.Candidate,
	candidate *rerank.Candidate,
) (*rerank.Candidate, bool) {
	if candidate == nil || candidate.Node == nil {
		return candidate, false
	}
	for _, existing := range ordinary {
		if existing != nil && existing.Node != nil && existing.Node.ID == candidate.Node.ID {
			return existing, true
		}
	}
	return candidate, false
}

func (s *Server) gatherExploreSyntacticAnchorCandidatesCollecting(
	ctx context.Context,
	task string,
	ordinary []*rerank.Candidate,
	eng *query.Engine,
	scope query.QueryOptions,
	rctx *rerank.Context,
	collector *localizationSourceWindowHitCollector,
) ([]*rerank.Candidate, map[int]string) {
	return s.gatherExploreSyntacticAnchorCandidatesCollectingWithIntent(
		ctx, task, ordinary, eng, scope, rctx, collector, classifyExploreQueryIntent(task),
	)
}

func (s *Server) gatherExploreSyntacticAnchorCandidatesCollectingWithIntent(
	ctx context.Context,
	task string,
	ordinary []*rerank.Candidate,
	eng *query.Engine,
	scope query.QueryOptions,
	rctx *rerank.Context,
	collector *localizationSourceWindowHitCollector,
	intent exploreQueryIntent,
) ([]*rerank.Candidate, map[int]string) {
	if s == nil || s.graph == nil || eng == nil || ctx.Err() != nil {
		return nil, nil
	}
	anchors := s.exploreTaskAnchorsWithIntent(ctx, task, ordinary, scope, intent)
	if len(anchors) == 0 {
		return nil, nil
	}

	protected := make(map[int]string, len(anchors))
	usedIDs := make(map[string]struct{}, len(anchors))
	usedFiles := make(map[string]struct{}, len(anchors))
	addProtected := func(index int, candidate *rerank.Candidate) {
		protected[index] = candidate.Node.ID
		usedIDs[candidate.Node.ID] = struct{}{}
		if candidate.Node.FilePath != "" {
			usedFiles[candidate.Node.FilePath] = struct{}{}
		}
		markExploreSyntacticAnchorCandidate(candidate)
	}

	additions := make([]*rerank.Candidate, 0, len(anchors))
	missed := make([]int, 0, len(anchors))
	// Owners admitted alongside a resolved qualified member are recorded past
	// the anchor list: they belong to no task token of their own.
	ownerIndex := len(anchors)
	anchorOpts := scope
	anchorOpts.SkipInnerRerank = true
	anchorOpts.SkipVectorChannel = true
	for index, anchor := range anchors {
		if ctx.Err() != nil {
			break
		}
		reused := exploreSyntacticAnchorReusesProtected(anchor, ordinary, usedIDs)
		if reused == "" {
			reused = exploreSyntacticAnchorReusesProtected(anchor, additions, usedIDs)
		}
		if reused != "" {
			protected[index] = reused
			continue
		}
		if exactCandidate := s.exploreExactAnchorCandidate(ctx, anchor, ordinary, scope, usedIDs, usedFiles); exactCandidate != nil {
			protectedCandidate, pooled := exploreAnchorPoolCandidate(ordinary, exactCandidate)
			if !pooled {
				additions = append(additions, protectedCandidate)
			}
			addProtected(index, protectedCandidate)
			// A resolved member without its declaring type reads as a free
			// function. Admit the owner only into a slot no task token claims,
			// so the anchor budget stays capped regardless of resolution order.
			if ownerIndex < exploreSyntacticAnchorMaxTerms {
				owner := s.exploreQualifiedAnchorOwnerCandidate(
					ctx, anchor, protectedCandidate.Node, scope, usedIDs,
				)
				if owner != nil {
					ownerCandidate, ownerPooled := exploreAnchorPoolCandidate(ordinary, owner)
					if !ownerPooled {
						additions = append(additions, ownerCandidate)
					}
					addProtected(ownerIndex, ownerCandidate)
					ownerIndex++
				}
			}
			continue
		}
		ordinaryCandidate := exploreSyntacticAnchorCandidate(anchor, ordinary, scope, usedIDs, usedFiles)
		compete := exploreSyntacticAnchorNeedsLexicalCompetition(anchor, ordinaryCandidate)
		if ordinaryCandidate != nil && exploreSyntacticAnchorNodeStrength(anchor, ordinaryCandidate.Node) >= 4 && !compete {
			addProtected(index, ordinaryCandidate)
			continue
		}
		rows := eng.GatherSymbolCandidatesContext(ctx, anchor.query, exploreSyntacticAnchorFetchLimit(anchor, ordinaryCandidate), anchorOpts, rctx)
		combined := rows
		if ordinaryCandidate != nil {
			combined = append([]*rerank.Candidate{ordinaryCandidate}, rows...)
		}
		candidate := exploreSyntacticAnchorCandidate(anchor, combined, scope, usedIDs, usedFiles)
		if compete {
			candidate = exploreSyntacticAnchorCompetingCandidate(anchor, combined, scope, usedIDs, usedFiles)
		}
		if candidate == nil {
			missed = append(missed, index)
			continue
		}
		if _, pooled := exploreAnchorPoolCandidate(ordinary, candidate); !pooled {
			additions = append(additions, candidate)
		}
		addProtected(index, candidate)
	}
	if len(missed) == 0 || ctx.Err() != nil {
		return additions, protected
	}

	repoPrefix := ""
	if len(scope.RepoAllow) == 1 {
		for prefix, allowed := range scope.RepoAllow {
			if allowed {
				repoPrefix = prefix
			}
		}
	}
	if repoPrefix == "" {
		repoPrefix, _ = s.sessionLocality(ctx)
	}
	sourceTerms := make([]string, 0, len(missed))
	for _, index := range missed {
		anchor := anchors[index]
		sourceTerms = append(sourceTerms, anchor.source)
	}
	recall := s.gatherExploreSourceLiteralRecall(ctx, sourceTerms, repoPrefix, scope)
	if len(recall.hits) == 0 {
		return additions, protected
	}
	ids := make([]string, 0, len(recall.hits))
	for _, hit := range recall.hits {
		ids = append(ids, hit.nodeID)
	}
	nodes := s.readerFor(ctx).GetNodesByIDs(ids)
	for localIndex, anchorIndex := range missed {
		var fallback *graph.Node
		var selected *graph.Node
		selectedRank := 0
		for _, hit := range recall.hits {
			if hit.anchor != localIndex {
				continue
			}
			node := nodes[hit.nodeID]
			if !exploreSyntacticAnchorEligibleNodeWithIntent(task, intent, node) || !scope.ScopeAllows(node) {
				continue
			}
			if _, used := usedIDs[node.ID]; used {
				continue
			}
			if fallback == nil {
				fallback = node
				selectedRank = hit.rank
			}
			if _, repeatedFile := usedFiles[node.FilePath]; !repeatedFile {
				selected = node
				selectedRank = hit.rank
				break
			}
		}
		if selected == nil {
			selected = fallback
		}
		if selected == nil {
			continue
		}
		for _, hit := range recall.hits {
			if hit.anchor == localIndex && hit.nodeID == selected.ID && hit.rank == selectedRank {
				collector.add(hit)
				break
			}
		}
		sourceRank := 1.0
		if selectedRank > 0 {
			sourceRank = 1 / float64(selectedRank+1)
		}
		candidate := &rerank.Candidate{
			Node: selected, TextRank: selectedRank, VectorRank: -1,
			Signals: map[string]float64{
				exploreSourceLiteralSignal:         sourceRank,
				exploreSourceLiteralCoverageSignal: 1,
			},
		}
		additions = append(additions, candidate)
		addProtected(anchorIndex, candidate)
	}
	return additions, protected
}

// exploreReservedAnchorIndexes orders task-shaped anchors first and
// graph-resolved reservations after them. Anchors admitted by exact graph name,
// and owners admitted alongside a resolved qualified member, are recorded past
// the task-shaped list, so they can only be reserved by identifier — this pure
// step has no graph with which to re-derive them.
func exploreReservedAnchorIndexes(anchors []exploreSyntacticAnchor, protected map[int]string) []int {
	indexes := make([]int, 0, len(anchors)+len(protected))
	for index := range anchors {
		indexes = append(indexes, index)
	}
	resolved := make([]int, 0, len(protected))
	for index, id := range protected {
		if id != "" && index >= len(anchors) {
			resolved = append(resolved, index)
		}
	}
	sort.Ints(resolved)
	return append(indexes, resolved...)
}

// reserveExploreSyntacticAnchorCandidates keeps every discovered anchor owner
// inside the final window while preserving the semantic head and the relative
// order of all candidates that do not need promotion.
func reserveExploreSyntacticAnchorCandidates(
	task string,
	candidates []*rerank.Candidate,
	protected map[int]string,
	maxSymbols int,
) []*rerank.Candidate {
	anchors := exploreSyntacticAnchors(task)
	if (len(anchors) == 0 && len(protected) == 0) || len(candidates) == 0 || maxSymbols <= 0 {
		return candidates
	}
	if maxSymbols > len(candidates) {
		maxSymbols = len(candidates)
	}

	usedIDs := make(map[string]struct{}, len(anchors))
	usedFiles := make(map[string]struct{}, len(anchors))
	reservationIDs := make([]string, 0, len(anchors)+len(protected))
	for _, index := range exploreReservedAnchorIndexes(anchors, protected) {
		id := protected[index]
		if id == "" && index < len(anchors) {
			if candidate := exploreSyntacticAnchorCandidate(anchors[index], candidates, query.QueryOptions{}, usedIDs, usedFiles); candidate != nil {
				id = candidate.Node.ID
			}
		}
		if id == "" {
			continue
		}
		for _, candidate := range candidates {
			if candidate == nil || candidate.Node == nil || candidate.Node.ID != id {
				continue
			}
			usedIDs[id] = struct{}{}
			usedFiles[candidate.Node.FilePath] = struct{}{}
			reservationIDs = append(reservationIDs, id)
			break
		}
	}
	if len(reservationIDs) == 0 {
		return candidates
	}

	// Rebuild only the order, never the candidate objects: semantic head first,
	// then one owner per anchor, then every unreserved row in original order.
	// This is simpler and safer than repeated in-place moves, where promoting a
	// later anchor can shift an earlier reservation back outside the window.
	result := make([]*rerank.Candidate, 0, len(candidates))
	admitted := make(map[string]struct{}, len(reservationIDs)+1)
	appendCandidate := func(candidate *rerank.Candidate) {
		if candidate == nil || candidate.Node == nil {
			return
		}
		if _, duplicate := admitted[candidate.Node.ID]; duplicate {
			return
		}
		admitted[candidate.Node.ID] = struct{}{}
		result = append(result, candidate)
	}
	appendCandidate(candidates[0])
	for _, id := range reservationIDs {
		if len(result) >= maxSymbols {
			break
		}
		for _, candidate := range candidates {
			if candidate != nil && candidate.Node != nil && candidate.Node.ID == id {
				appendCandidate(candidate)
				break
			}
		}
	}
	for _, candidate := range candidates {
		appendCandidate(candidate)
	}
	return result
}

func exploreSyntacticAnchorMatchesTargetSource(anchor exploreSyntacticAnchor, target exploreTarget, lowerSource string) bool {
	if exploreSyntacticAnchorMatchesNode(anchor, target.node) {
		return true
	}
	for _, term := range anchor.terms {
		if !strings.Contains(lowerSource, term) {
			return false
		}
	}
	return true
}

// exploreSyntacticAnchorEvidenceReady prevents a broad semantic neighbor from
// terminating localization while a distinctive implementation clue is absent.
// Every retained anchor the requester spelled needs one production declaration
// with hydrated source; fields, tests, abstract declarations, and metadata-only
// hits cannot prove it.
func exploreSyntacticAnchorEvidenceReady(task string, targets []exploreTarget) bool {
	anchors := exploreSyntacticAnchors(task)
	covered := make([]bool, len(anchors))
	remaining := 0
	for index, anchor := range anchors {
		if anchor.mined {
			covered[index] = true
			continue
		}
		remaining++
	}
	if remaining == 0 {
		return true
	}
	for _, target := range targets {
		if !exploreSyntacticAnchorEligibleNodeWithIntent(task, anchors[0].intent, target.node) || strings.TrimSpace(target.source) == "" {
			continue
		}
		declaration := strings.ToLower(target.source)
		for index, anchor := range anchors {
			if covered[index] || !exploreSyntacticAnchorMatchesTargetSource(anchor, target, declaration) {
				continue
			}
			if target.node.Kind == graph.KindType &&
				(strings.Contains(declaration, "interface ") || strings.Contains(declaration, "trait ") || strings.Contains(declaration, "protocol ")) {
				continue
			}
			covered[index] = true
			remaining--
		}
		if remaining == 0 {
			return true
		}
	}
	return remaining == 0
}

// exploreAuthoredSyntacticAnchorCount counts the anchors the requester spelled.
// Gates that withhold an answer read this count, never the mined total.
func exploreAuthoredSyntacticAnchorCount(anchors []exploreSyntacticAnchor) int {
	authored := 0
	for _, anchor := range anchors {
		if !anchor.mined {
			authored++
		}
	}
	return authored
}

func exploreSyntacticAnchorTargetMatchesAnchors(anchors []exploreSyntacticAnchor, target exploreTarget) int {
	if len(anchors) == 0 || strings.TrimSpace(target.source) == "" {
		return 0
	}
	if !exploreSyntacticAnchorEligibleNodeWithIntent(anchors[0].task, anchors[0].intent, target.node) {
		return 0
	}
	lowerSource := strings.ToLower(target.source)
	matched := 0
	for _, anchor := range anchors {
		if exploreSyntacticAnchorMatchesTargetSource(anchor, target, lowerSource) {
			matched++
		}
	}
	return matched
}
