package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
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
	ok         bool
	all        bool
	lines      map[int]string
	sourceHash [32]byte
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
				fr.sourceHash = blake3.Sum256(raw)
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
	kept, dropped, _ := s.redactTextMatchesWithProofs(ctx, matches, query, regexpMode, literal, false)
	return kept, dropped
}

func buildTextFileProofFromBytes(
	owner *indexer.Indexer,
	rel, gp string,
	raw []byte,
	linesOK bool,
	needRawHash bool,
) textFileProof {
	hash, size, safe := coordinateSafeIdentity(owner, rel, gp, raw)
	if !safe {
		return textFileProof{}
	}
	proof := textFileProof{
		valid:   true,
		hash:    hash,
		size:    size,
		linesOK: linesOK,
	}
	if bytes.Contains(raw, []byte("\r\n")) {
		proof.lfHash, proof.lfSize = lfIdentityFromBytes(raw, owner != nil)
	} else if indexer.LooksUTF16Source(raw) {
		decoded := indexer.DecodeUTF16Source(raw)
		if !bytes.Equal(decoded, raw) && bytes.Contains(decoded, []byte("\r\n")) {
			proof.lfHash, proof.lfSize = lfIdentityFromBytes(decoded, false)
		}
	}
	if needRawHash {
		proof.rawHash = blake3.Sum256(raw)
		proof.hasRawHash = true
	}
	return proof
}

func (s *Server) verifyTextLinesFromBytes(path string, raw []byte, fr fileRedaction, matches []trigram.Match) bool {
	if len(matches) == 0 {
		return true
	}
	decoded := indexer.DecodeUTF16Source(raw)
	if len(decoded) == 0 {
		return false
	}
	lines := strings.Split(string(decoded), "\n")
	var (
		decodedFR     fileRedaction
		decodedFRDone bool
	)
	sameBytes := len(decoded) == len(raw) && bytes.Equal(decoded, raw)
	for _, m := range matches {
		if m.Line < 1 || m.Line > len(lines) {
			return false
		}
		line := strings.TrimSuffix(lines[m.Line-1], "\r")
		if line == m.Text || s.redactForRead("", path, line) == m.Text {
			continue
		}
		if sameBytes && fr.ok {
			redLine, present := fr.lines[m.Line]
			if fr.all || !present || redLine != m.Text {
				return false
			}
			continue
		}
		if !decodedFRDone {
			decodedFR = s.computeFileRedaction("", path, decoded)
			decodedFRDone = true
		}
		redLine, present := decodedFR.lines[m.Line]
		if !decodedFR.ok || decodedFR.all || !present || redLine != m.Text {
			return false
		}
	}
	return true
}

// maxConfigRedactionFileSize bounds whole-file config-leaf redaction reads in
// search_text, matching trigram's 64 MiB indexed-file ceiling so large JSON /
// YAML / lockfiles (e.g. >4 MiB package-lock.json) stay searchable and redacted
// identically to main without allowing unbounded RAM growth. Overridable in tests.
var maxConfigRedactionFileSize int64 = 64 << 20

type textRedactionOutcome struct {
	keep bool
	text string
}

// streamRedactAndProveTextFile handles >4 MiB non-config source files in one
// streaming pass: checks line-level redaction + multi-line PEM state, verifies
// line coherence for kept matches, and computes compact streaming BLAKE3 proof
// without loading >4 MiB into RAM.
func (s *Server) streamRedactAndProveTextFile(
	ctx context.Context,
	f *os.File,
	st os.FileInfo,
	owner *indexer.Indexer,
	rel, gp, path string,
	idxs []int,
	matches []trigram.Match,
	outcomes []textRedactionOutcome,
	query string,
	regexpMode bool,
	literal func(text, query string) bool,
	wantProof bool,
	needRawHash bool,
) textFileProof {
	wantLines := make(map[int]struct{}, len(idxs))
	for _, idx := range idxs {
		if ln := matches[idx].Line; ln > 0 {
			wantLines[ln] = struct{}{}
		}
	}

	rawSize := st.Size()
	stripBOM := owner != nil
	var rawHasher *blake3.Hasher
	if needRawHash {
		rawHasher = blake3.New()
	}
	contentHasher := blake3.New()
	lfHasher := blake3.New()

	sniff := make([]byte, 0, utf16StreamSniffLen)
	sniffChecked := false
	utf16Oversized := false
	bomStripped := int64(0)
	var totalRead, crlfCount int64
	pendingCR := false

	feedHash := func(b []byte) {
		if len(b) == 0 || !wantProof || utf16Oversized {
			return
		}
		if !sniffChecked {
			need := utf16StreamSniffLen - len(sniff)
			if len(b) < need {
				sniff = append(sniff, b...)
				return
			}
			sniff = append(sniff, b[:need]...)
			sniffChecked = true
			if indexer.LooksUTF16Source(sniff) {
				utf16Oversized = true
				return
			}
			if rawHasher != nil {
				_, _ = rawHasher.Write(sniff)
			}
			content := sniff
			if stripBOM && len(content) >= 3 && content[0] == 0xEF && content[1] == 0xBB && content[2] == 0xBF {
				content = content[3:]
				bomStripped = 3
			}
			_, _ = contentHasher.Write(content)
			crlfCount += writeLFNormalized(lfHasher, content, &pendingCR)
			rem := b[need:]
			if len(rem) > 0 {
				if rawHasher != nil {
					_, _ = rawHasher.Write(rem)
				}
				_, _ = contentHasher.Write(rem)
				crlfCount += writeLFNormalized(lfHasher, rem, &pendingCR)
			}
			return
		}
		if rawHasher != nil {
			_, _ = rawHasher.Write(b)
		}
		_, _ = contentHasher.Write(b)
		crlfCount += writeLFNormalized(lfHasher, b, &pendingCR)
	}

	redactEnabled := s.redactConfigSecretsEnabled(path)
	br := bufio.NewReaderSize(f, 32<<10)
	captured := make(map[int]string, len(wantLines))
	pemCovered := make(map[int]bool)
	lineNum := 0
	inPEM := false
	readOK := true
	matchedOverflow := false

	for {
		nextLine := lineNum + 1
		_, wanted := wantLines[nextLine]
		trimmed, hasBytes, _, pemBegin, pemEnd, overflow, eof, err := readBoundedStreamLine(
			ctx, br, wanted, redactEnabled,
			func(chunk []byte) {
				totalRead += int64(len(chunk))
				feedHash(chunk)
			},
		)
		if err != nil {
			readOK = false
			break
		}
		if hasBytes {
			lineNum = nextLine
			if redactEnabled && pemBegin {
				inPEM = true
			}
			if wanted {
				if overflow {
					matchedOverflow = true
				} else {
					captured[lineNum] = trimmed
				}
				if redactEnabled && inPEM {
					pemCovered[lineNum] = true
				}
			}
			if redactEnabled && inPEM && pemEnd {
				inPEM = false
			}
		}
		if eof {
			break
		}
	}
	if readOK && wantProof && !sniffChecked && !utf16Oversized {
		sniffChecked = true
		if indexer.LooksUTF16Source(sniff) {
			utf16Oversized = true
		} else {
			if rawHasher != nil {
				_, _ = rawHasher.Write(sniff)
			}
			content := sniff
			if stripBOM && len(content) >= 3 && content[0] == 0xEF && content[1] == 0xBB && content[2] == 0xBF {
				content = content[3:]
				bomStripped = 3
			}
			_, _ = contentHasher.Write(content)
			crlfCount += writeLFNormalized(lfHasher, content, &pendingCR)
		}
	}
	if pendingCR {
		_, _ = lfHasher.Write([]byte{'\r'})
	}

	linesOK := readOK && !matchedOverflow && totalRead == rawSize
	keptCount := 0
	for _, idx := range idxs {
		m := matches[idx]
		text := s.redactForRead("", m.Path, m.Text)
		redacted := text != m.Text
		if readOK && redactEnabled && pemCovered[m.Line] {
			redacted = true
			text = secretredact.Placeholder
		}
		if redacted && !redactedLineSupportsQuery(text, query, regexpMode, literal) {
			outcomes[idx] = textRedactionOutcome{keep: false}
			continue
		}
		outcomes[idx] = textRedactionOutcome{keep: true, text: text}
		keptCount++
		if linesOK {
			diskLine, ok := captured[m.Line]
			if !ok {
				linesOK = false
			} else if redactEnabled && pemCovered[m.Line] {
				if text != secretredact.Placeholder {
					linesOK = false
				}
			} else if diskLine != text && s.redactForRead("", path, diskLine) != text {
				linesOK = false
			}
		}
	}
	if !wantProof || keptCount == 0 || !readOK || totalRead != rawSize || utf16Oversized || (owner != nil && owner.HasDisallowedTransform(rel, gp)) {
		return textFileProof{oversized: true}
	}
	proof := textFileProof{
		valid:     true,
		hash:      hex.EncodeToString(contentHasher.Sum(nil)),
		size:      int(totalRead - bomStripped),
		linesOK:   linesOK,
		oversized: true,
	}
	if crlfCount > 0 {
		proof.lfHash = hex.EncodeToString(lfHasher.Sum(nil))
		proof.lfSize = int(totalRead - bomStripped - crlfCount)
	}
	if rawHasher != nil {
		copy(proof.rawHash[:], rawHasher.Sum(nil))
		proof.hasRawHash = true
	}
	return proof
}

func (s *Server) redactTextMatchesWithProofs(
	ctx context.Context,
	matches []trigram.Match,
	query string,
	regexpMode bool,
	literal func(text, query string) bool,
	wantProofs bool,
) ([]trigram.Match, int, map[string]textFileProof) {
	if len(matches) == 0 {
		return matches, 0, nil
	}
	if literal == nil {
		literal = strings.Contains
	}
	wantProofs = wantProofs && s.hasIndexedFilesystem(ctx) && !requestReadsCommittedTree(ctx)
	var pendingSnap *projectionSnapshot
	if wantProofs {
		if snap := pendingFileProjections.snap.Load(); snap != nil && len(snap.entries) > 0 {
			pendingSnap = snap
		}
	}

	indicesByPath := make(map[string][]int, len(matches))
	for i, m := range matches {
		indicesByPath[m.Path] = append(indicesByPath[m.Path], i)
	}
	outcomes := make([]textRedactionOutcome, len(matches))
	processed := make(map[string]bool, len(indicesByPath))
	var proofs map[string]textFileProof
	if wantProofs {
		proofs = make(map[string]textFileProof, len(indicesByPath))
	}

	processPath := func(path string) {
		idxs := indicesByPath[path]
		gp := graphPathKey(path)
		applySingleLineFallback := func(fr fileRedaction) {
			for _, idx := range idxs {
				m := matches[idx]
				text := s.redactForRead("", m.Path, m.Text)
				redacted := text != m.Text
				if fr.ok {
					if fr.all {
						redacted, text = true, ""
					} else if line, ok := fr.lines[m.Line]; ok {
						redacted, text = true, line
					}
				}
				if redacted && !redactedLineSupportsQuery(text, query, regexpMode, literal) {
					outcomes[idx] = textRedactionOutcome{keep: false}
					continue
				}
				outcomes[idx] = textRedactionOutcome{keep: true, text: text}
			}
		}

		file, err := s.resolveGraphPath(ctx, path)
		if err != nil {
			applySingleLineFallback(fileRedaction{})
			if wantProofs {
				proofs[gp] = textFileProof{}
			}
			return
		}
		if err := s.guardSymlinkWithinRepo(ctx, file); err != nil {
			applySingleLineFallback(fileRedaction{})
			if wantProofs {
				proofs[gp] = textFileProof{}
			}
			return
		}
		f, err := openRegularFile(file)
		if err != nil {
			applySingleLineFallback(fileRedaction{})
			if wantProofs {
				proofs[gp] = textFileProof{}
			}
			return
		}
		st, statErr := f.Stat()
		if statErr != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			applySingleLineFallback(fileRedaction{})
			if wantProofs {
				proofs[gp] = textFileProof{}
			}
			return
		}

		needsWholeFileConfigRedaction := s.redactConfigSecretsEnabled(path) && isConfigLeafContent("", path, "")
		needRawHash := pendingSnap != nil && pendingSnap.entries[pathkey.MutationKey(file)] != nil
		maxReadSize := int64(astquery.DefaultMaxFileSize)
		if needsWholeFileConfigRedaction {
			maxReadSize = maxConfigRedactionFileSize
			if st.Size() > maxReadSize {
				_ = f.Close()
				applySingleLineFallback(fileRedaction{ok: true, all: true})
				if wantProofs {
					proofs[gp] = textFileProof{oversized: true}
				}
				return
			}
		} else if st.Size() > astquery.DefaultMaxFileSize {
			owner, _, rel, _ := s.fileMetaTarget(ctx, path)
			proof := s.streamRedactAndProveTextFile(
				ctx, f, st, owner, rel, gp, path, idxs, matches, outcomes,
				query, regexpMode, literal, wantProofs, needRawHash,
			)
			_ = f.Close()
			if wantProofs {
				proofs[gp] = proof
			}
			return
		}

		raw, readErr := readAllSizedBounded(f, st.Size(), maxReadSize)
		_ = f.Close()
		if readErr != nil {
			if needsWholeFileConfigRedaction && errors.Is(readErr, indexer.ErrSourceSearchBudget) {
				applySingleLineFallback(fileRedaction{ok: true, all: true})
				if wantProofs {
					proofs[gp] = textFileProof{oversized: true}
				}
				return
			}
			applySingleLineFallback(fileRedaction{})
			if wantProofs {
				proofs[gp] = textFileProof{}
			}
			return
		}
		fr := s.computeFileRedaction("", path, raw)
		applySingleLineFallback(fr)
		if !wantProofs {
			return
		}
		keptForFile := make([]trigram.Match, 0, len(idxs))
		for _, idx := range idxs {
			if outcomes[idx].keep {
				m := matches[idx]
				m.Text = outcomes[idx].text
				keptForFile = append(keptForFile, m)
			}
		}
		if len(keptForFile) == 0 {
			return
		}
		owner, _, rel, _ := s.fileMetaTarget(ctx, path)
		if owner != nil && owner.HasDisallowedTransform(rel, gp) {
			proofs[gp] = textFileProof{}
			return
		}
		linesOK := s.verifyTextLinesFromBytes(path, raw, fr, keptForFile)
		proofs[gp] = buildTextFileProofFromBytes(owner, rel, gp, raw, linesOK, needRawHash)
	}

	kept := matches[:0:0]
	dropped := 0
	for i, m := range matches {
		if !processed[m.Path] {
			processed[m.Path] = true
			processPath(m.Path)
		}
		if !outcomes[i].keep {
			dropped++
			continue
		}
		m.Text = outcomes[i].text
		kept = append(kept, m)
	}
	return kept, dropped, proofs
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
	pf := s.resolvePathFilter(ctx, req, fieldQuery{})
	if pf.err != nil {
		return mcp.NewToolResultError(pf.err.Error()), nil
	}
	resolved, errResult := s.resolveScope(ctx, req, IntentLocate, pf.hasForeign)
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
	pathFilter := pf.paths
	if applyPinnedRepo(&resolved, pf.pinnedRepo) {
		resp := map[string]any{"query": query, "matches": []enrichedTextMatch{}, "count": 0}
		if len(resolved.RepoAllow) > 0 {
			resp["scope_note"] = s.scopeZeroNoteWithRoot(ctx, resolved)
		}
		return s.respondScopedJSONOrTOON(ctx, req, resp, resolved)
	}
	if view := sourceRequestView(ctx); view != nil {
		return s.handleSourceSearchText(ctx, req, view, query, useRegexp, limit, requestedLimit, resolved, pathFilter)
	}
	if view := requestViewFromContext(ctx); !useRegexp && view != nil && view.files != nil &&
		view.rider != nil && view.rider.Exact && view.rider.ResolvedRef != "" {
		return s.searchRefLiteral(ctx, req, view, query, limit, requestedLimit, resolved, pathFilter, sourceTextUsage{})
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
	var pendingProofs map[string]textFileProof
	var excluded map[string]map[string]struct{}
	if len(pendingFiles) > 0 {
		var expression *regexp.Regexp
		if useRegexp {
			expression, pendingErr = regexp.Compile(query)
			if pendingErr != nil {
				return mcp.NewToolResultError("search_text: invalid regexp: " + pendingErr.Error()), nil
			}
		}
		pendingMatches, excluded, pendingProofs, pendingErr = s.scanPendingTextFilesWithProofs(ctx, pendingFiles, query, expression, limit, &usage)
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
	var repoPrefixes []string
	if s.multiIndexer != nil && len(pathFilter) > 0 {
		repoPrefixes = pf.tracked
		if repoPrefixes == nil {
			repoPrefixes = s.multiIndexer.RepoPrefixes()
		} else {
			repoPrefixes = scopedRepoPrefixes(repoPrefixes, resolved.RepoAllow)
		}
		sharedPathPrefixes, perRepoPathPrefixes = splitPathFilterForRepos(normalizePathPrefixes(pathFilter), repoPrefixes)
	}
	// The checkout searcher owns its repository. Only explicitly named
	// siblings may also be searched through the canonical searchers.
	view := requestViewFromContext(ctx)
	searchView := view.routed()
	var siblings map[string]bool
	if searchView && view.kind == requestViewKindWorktree && !viewReadsCommittedTree(view) && s.multiIndexer != nil {
		own := viewRepoPrefix(view)
		if own != "" && len(resolved.RepoAllow) != 0 && !resolved.RepoAllow[own] {
			searchView = false
		} else if pf.hasForeign && len(perRepoPathPrefixes) > 0 {
			searchView = len(sharedPathPrefixes) > 0 || len(perRepoPathPrefixes[own]) > 0
			if searchView {
				for prefix := range perRepoPathPrefixes {
					if prefix != own {
						if siblings == nil {
							siblings = make(map[string]bool)
						}
						siblings[prefix] = true
					}
				}
			}
		}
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
					matches, err = s.multiIndexer.GrepRegexpForReposPathsExcept(ctx, query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, excluded, n)
				} else {
					matches = s.multiIndexer.GrepTextForReposPathsExcept(ctx, query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, excluded, n)
				}
			} else if useRegexp {
				matches, err = s.indexer.GrepRegexpPathsExcept(ctx, query, normalizePathPrefixes(pathFilter), excluded[s.indexer.RepoPrefix()], n)
			} else {
				matches = s.indexer.GrepTextPathsExcept(ctx, query, normalizePathPrefixes(pathFilter), excluded[s.indexer.RepoPrefix()], n)
			}
			if err != nil {
				return nil, mcp.NewToolResultError("search_text: " + err.Error())
			}
		} else if searchView {
			viewMatches, refusal := s.searchTextInView(ctx, view, query, useRegexp, viewTextPaths{filter: pathFilter, repoPrefixes: repoPrefixes}, n)
			if refusal != nil {
				return nil, refusal
			}
			if len(siblings) == 0 {
				return viewMatches, nil
			}
			if useRegexp {
				matches, err = s.multiIndexer.GrepRegexpForReposPaths(ctx, query, siblings, sharedPathPrefixes, perRepoPathPrefixes, n)
				if err != nil {
					return nil, mcp.NewToolResultError("search_text: " + err.Error())
				}
			} else {
				matches = s.multiIndexer.GrepTextForReposPaths(ctx, query, siblings, sharedPathPrefixes, perRepoPathPrefixes, n)
			}
			matches = append(viewMatches, matches...)
		} else if useRegexp {
			if scopedMultiGrep {
				matches, err = s.multiIndexer.GrepRegexpForReposPaths(ctx, query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, n)
			} else if s.multiIndexer != nil {
				matches, err = s.multiIndexer.GrepRegexpPaths(ctx, query, normalizePathPrefixes(pathFilter), n)
			} else {
				matches, err = s.indexer.GrepRegexpPaths(ctx, query, normalizePathPrefixes(pathFilter), n)
			}
			if err != nil {
				return nil, mcp.NewToolResultError("search_text: invalid regexp: " + err.Error())
			}
		} else if scopedMultiGrep {
			matches = s.multiIndexer.GrepTextForReposPaths(ctx, query, resolved.RepoAllow, sharedPathPrefixes, perRepoPathPrefixes, n)
		} else if s.multiIndexer != nil {
			matches = s.multiIndexer.GrepText(ctx, query, n)
		} else {
			matches = s.indexer.GrepTextPaths(ctx, query, normalizePathPrefixes(pathFilter), n)
		}
		return matches, nil
	}
	// filter applies the path and scope filters, then withholds rows whose
	// line had secret values redacted and that the redacted text alone does
	// not support (redactTextMatches), so neither the rows, the counts nor
	// the limit cut depend on a withheld value.
	var redactionProofs map[string]textFileProof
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
		kept, dropped, proofs := s.redactTextMatchesWithProofs(ctx, matches, query, useRegexp, nil, true)
		redactionProofs = proofs
		return kept, dropped
	}
	matches, searchedRaw, refusal := searchRedactedTextMatches(limit, search, filter)
	if err := ctx.Err(); err != nil {
		return nil, err // the scan stopped early, so its matches are not the whole answer
	}
	if refusal != nil {
		return refusal, nil
	}
	if result, again, err := s.searchAgainAfterFirstLook(ctx, req, s.handleSearchText); again {
		return result, err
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

	allProofs := redactionProofs
	if len(pendingProofs) > 0 {
		if allProofs == nil {
			allProofs = pendingProofs
		} else {
			for gp, proof := range pendingProofs {
				allProofs[gp] = proof
			}
		}
	}
	literal := query
	if useRegexp {
		literal = ""
	}
	enriched, enrichedPending, fileIndexes := s.enrichTextMatchesWithPendingProofs(
		ctx, matches, pendingMatches, queryOptionsForResolvedScope(resolved), allProofs, literal,
	)
	grantMatches, grantErr := s.grantTextMatches(ctx, req, resolved, pathFilter, query, useRegexp, limit, &usage)
	if grantErr != nil {
		return mcp.NewToolResultError("search_text: " + grantErr.Error()), nil
	}
	rawMatches += len(grantMatches)
	if len(grantMatches) > 0 || len(pendingFiles) > 0 {
		enriched = append(enriched, grantMatches...)
		enriched = append(enriched, enrichedPending...)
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
		resp["scope_note"] = s.scopeZeroNoteWithRoot(ctx, resolved)
	}
	stampIndexFileFailureWarning(resp, s.indexFileFailureWarning(ctx, resolved, pathFilter))
	return s.respondSearchText(ctx, req, resp, enriched, resolved)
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

// splitPathFilterForRepos takes normalised `path` filters and routes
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
func splitPathFilterForRepos(norm []string, repoPrefixes []string) (shared []string, perRepo map[string][]string) {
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
	out, _, indexes := s.enrichTextMatchesWithPendingProofs(ctx, matches, nil, opts, nil, "")
	return out, indexes
}

func (s *Server) enrichTextMatchesWithPendingProofs(
	ctx context.Context,
	matches []trigram.Match,
	pendingMatches []enrichedTextMatch,
	opts query.QueryOptions,
	preProofs map[string]textFileProof,
	literal string,
) ([]enrichedTextMatch, []enrichedTextMatch, map[string]*fileSymbolIndex) {
	out := make([]enrichedTextMatch, 0, len(matches))
	if len(matches) == 0 && len(pendingMatches) == 0 {
		return out, pendingMatches, nil
	}
	exactPaths := make([]string, 0, len(matches)+len(pendingMatches))
	aliasPaths := make([]string, 0, len(matches)+len(pendingMatches))
	exactSeen := make(map[string]struct{}, len(matches)+len(pendingMatches))
	aliasSeen := make(map[string]struct{}, len(matches)+len(pendingMatches))
	byPath := make(map[string][]int, len(matches))
	addPath := func(path string) {
		gp := graphPathKey(path)
		if _, duplicate := exactSeen[path]; !duplicate {
			exactSeen[path] = struct{}{}
			exactPaths = append(exactPaths, path)
		}
		if gp != path {
			if _, duplicate := aliasSeen[gp]; !duplicate {
				aliasSeen[gp] = struct{}{}
				aliasPaths = append(aliasPaths, gp)
			}
		}
	}
	for i, match := range matches {
		gp := graphPathKey(match.Path)
		byPath[gp] = append(byPath[gp], i)
		addPath(match.Path)
	}
	for _, pm := range pendingMatches {
		addPath(pm.Path)
	}
	orderedPaths := make([]string, 0, len(exactPaths)+len(aliasPaths))
	orderedPaths = append(orderedPaths, exactPaths...)
	for _, alias := range aliasPaths {
		if _, isExact := exactSeen[alias]; !isExact {
			orderedPaths = append(orderedPaths, alias)
		}
	}
	var checkTextFile func(path string, raw []byte) bool
	if preProofs == nil && len(matches) > 0 {
		checkTextFile = func(path string, raw []byte) bool {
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
	}
	baseReader := s.readerFor(ctx)
	projectedReader, boundPending := s.bindPendingFiles(ctx, baseReader, "", "", orderedPaths, false)
	indexes := s.verifyFileIndexesWithProofs(ctx, projectedReader, baseReader, boundPending, orderedPaths, opts, preProofs, checkTextFile)
	for _, match := range matches {
		enriched := enrichedTextMatch{Path: match.Path, Line: match.Line, Text: s.redactForRead("", match.Path, match.Text)}
		index := fileSymbolIndexForPath(indexes, match.Path)
		if index != nil {
			enriched.SymbolID, enriched.SymbolName = index.findText(match.Line, enriched.Text, literal)
		}
		out = append(out, enriched)
	}
	enrichedPending := pendingMatches
	if len(pendingMatches) > 0 {
		enrichedPending = make([]enrichedTextMatch, len(pendingMatches))
		copy(enrichedPending, pendingMatches)
		for i := range enrichedPending {
			index := fileSymbolIndexForPath(indexes, enrichedPending[i].Path)
			if index != nil {
				enrichedPending[i].SymbolID, enrichedPending[i].SymbolName = index.findText(enrichedPending[i].Line, enrichedPending[i].Text, literal)
			}
		}
	}
	return out, enrichedPending, indexes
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
