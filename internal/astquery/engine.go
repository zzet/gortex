// Package astquery is the structural code-search engine behind the
// `search_ast` MCP tool. It runs tree-sitter pattern queries (raw
// S-expressions or one of the bundled named detectors) against
// already-indexed files and returns each match enriched with the
// enclosing symbol from the graph, the captured nodes, and the
// detector metadata.
//
// The package is deliberately graph-aware: results carry a
// `SymbolID` field so a caller can chain straight into
// `find_usages`, `verify_change`, or `apply_code_action` without a
// second graph walk. The pre-filter side of the same coin is on the
// caller — the MCP wrapper decides which (file, language) targets to
// hand the engine, scoping by repo / project / community / churn /
// fan-in / path-prefix before the engine spends a single tree-sitter
// parse. That two-layer split keeps astquery independently testable
// (no graph dependency) while still letting the wrapper exploit
// graph predicates ast-grep can't express.
package astquery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Target points the engine at one indexed file. Both the on-disk path
// (for parsing) and the repo-prefixed graph path (for result
// enrichment and SymbolLookup) are needed because the graph speaks
// repo-relative IDs and the filesystem speaks absolute paths.
type Target struct {
	AbsPath   string
	GraphPath string
	Language  string

	// RelPath is the file's path inside its repository. It decides whether
	// the file is a test, so a checkout below a folder named `tests` is not
	// skipped. Empty falls back to AbsPath.
	RelPath string

	// Source, when non-nil (including an empty non-nil []byte{}), provides
	// in-memory source bytes to parse directly without touching disk or
	// calling Confine. The paths still govern IsTestPath, Match.File, and
	// SymbolLookup.
	Source []byte

	// Confine, when set, is called with AbsPath immediately before the
	// file is read. A non-nil error skips the target and is reported in
	// Result.Errors. The MCP layer uses it to refuse a file whose real
	// location has left its repository (an indexed file later replaced by
	// a link pointing outside), which the engine cannot judge on its own.
	Confine func(absPath string) error
}

// isTest reports whether the target is a test file of its repository.
func (t Target) isTest() bool {
	if t.RelPath != "" {
		return IsTestPath(t.RelPath)
	}
	return IsTestPath(t.AbsPath)
}

// SymbolLookup resolves the enclosing function/method/closure at a
// 1-based line in a graph-relative file. The MCP layer wires this
// against `*graph.Graph`; tests can pass a stub. Returning empty
// strings is fine — matches simply ship without symbol enrichment.
type SymbolLookup func(graphPath string, line int) (symbolID, symbolName string)

// LanguageResolver maps a language name (as stored on KindFile nodes —
// "go", "python", "typescript", …) to its tree-sitter binding. The
// engine ships a default resolver covering the languages used by the
// bundled detectors; consumers can pass an extended resolver to
// support raw-pattern queries against any language Gortex indexes.
type LanguageResolver func(name string) *sitter.Language

// Options are the engine's run knobs. Pattern XOR Detector must be
// set; the engine does not invent a detector when both are blank.
type Options struct {
	// Pattern is a raw tree-sitter S-expression query. Used when
	// Detector is empty. The pattern's language is inferred from
	// each Target's Language field — one compiled query per
	// distinct (pattern, language) pair, cached for the run.
	Pattern string

	// Detector is the name of a bundled detector. When set, Pattern
	// and Language are ignored; the engine picks the per-language
	// pattern from the detector definition.
	Detector string

	// Language pre-filters Targets when Pattern is set: only
	// targets whose Language matches this string are processed.
	// Empty = no language filter.
	Language string

	// Targets is the file set to scan. The MCP wrapper builds this
	// from the graph after applying scope predicates (repo /
	// project / community / fan-in / churn / path-prefix); the
	// engine itself does no graph walk.
	Targets []Target

	// SymbolLookup is consulted after a match to enrich the row
	// with the enclosing function. Optional; nil leaves SymbolID
	// blank.
	SymbolLookup SymbolLookup

	// Resolver maps language names to tree-sitter bindings.
	// Required for both raw-pattern and detector runs (a detector's
	// per-language patterns still need the binding to compile).
	// Pass DefaultLanguageResolver for the bundled set.
	Resolver LanguageResolver

	// Limit caps the total returned matches. 0 means use Default.
	Limit int

	// Filter, when set, sees every match before the limit cut and the
	// total are applied; returning false drops the match. It may rewrite
	// the match (e.g. redact Text and Captures).
	Filter func(*Match) bool

	// MaxMatchText truncates each row's `MatchText` to this many
	// bytes (utf-8 safe — we cut on rune boundaries). 0 → 200.
	MaxMatchText int

	// ExcludeTests drops matches whose target file path looks like
	// a test (per IsTestPath). Detectors default this to true; raw
	// patterns default to false because the user typed the query.
	ExcludeTests bool

	// Concurrency caps the worker pool. 0 → runtime.GOMAXPROCS(0).
	Concurrency int
}

// LineSpan is the inclusive, one-based source span of a capture.
type LineSpan struct {
	Start int
	End   int
}

// Match is a single hit. The fields are deliberately flat so the MCP
// layer can hand them to the standard wire-format encoders without
// translation.
type Match struct {
	File                string            `json:"file"`
	Line                int               `json:"line"`
	EndLine             int               `json:"end_line"`
	Column              int               `json:"column"`
	EndCol              int               `json:"end_col"`
	SymbolID            string            `json:"symbol_id,omitempty"`
	SymbolName          string            `json:"symbol_name,omitempty"`
	Detector            string            `json:"detector,omitempty"`
	Severity            string            `json:"severity,omitempty"`
	Language            string            `json:"language"`
	Text                string            `json:"text"`
	Captures            map[string]string `json:"captures,omitempty"`
	SourceHash          [32]byte          `json:"-"`
	AttributionWithheld bool              `json:"-"`

	// CaptureSpans includes every occurrence, even when Captures collapses repeated names.
	CaptureSpans []LineSpan `json:"-"`
}

// Result wraps the match list with summary counts. `Truncated` is set
// when Limit cut the response short — useful for the MCP layer to
// decide whether to surface a "narrow your filter" hint.
type Result struct {
	Matches     []Match  `json:"matches"`
	Total       int      `json:"total"`
	Truncated   bool     `json:"truncated,omitempty"`
	FilesWalked int      `json:"files_walked"`
	Errors      []string `json:"errors,omitempty"`
	// ErrorPaths lists every target GraphPath that failed confinement, reading,
	// size/binary/UTF-16 checks, or parsing — uncapped, sorted, and deduplicated.
	ErrorPaths []string `json:"error_paths,omitempty"`
	// ParseErrors lists every target GraphPath whose tree-sitter root contained
	// syntax error nodes (root.HasError()) — uncapped, sorted, and deduplicated.
	ParseErrors []string `json:"parse_errors,omitempty"`
}

const (
	defaultLimit        = 50
	defaultMaxMatchText = 200
	defaultMaxFileSize  = 4 * 1024 * 1024
	// DefaultMaxFileSize is the maximum single-file byte size accepted by the
	// AST engine (both disk-backed and in-memory Target.Source scans).
	DefaultMaxFileSize = defaultMaxFileSize
)

var errNoQuery = errors.New("astquery: pattern or detector is required")

// Run executes the configured query across all Targets and returns
// the assembled Result. The function is safe to call concurrently.
//
// Compilation strategy: each (pattern, language) pair is compiled
// once for the run via per-language `*parser.PreparedQuery` instances
// kept in a local cache. After Run returns the cache is closed so we
// don't leak C resources across runs.
func Run(ctx context.Context, opts Options) (Result, error) {
	if opts.Pattern == "" && opts.Detector == "" {
		return Result{}, errNoQuery
	}
	if opts.Resolver == nil {
		opts.Resolver = DefaultLanguageResolver
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultLimit
	}
	if opts.MaxMatchText <= 0 {
		opts.MaxMatchText = defaultMaxMatchText
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = runtime.GOMAXPROCS(0)
	}

	plan, err := buildPlan(opts)
	if err != nil {
		return Result{}, err
	}
	defer plan.close()

	if len(plan.targets) == 0 {
		return Result{}, nil
	}

	if len(plan.targets) == 1 {
		if err := ctx.Err(); err != nil {
			return Result{FilesWalked: 1}, err
		}
		t := plan.targets[0]
		m, hadErr, e := plan.runTarget(ctx, t, opts)
		out := Result{FilesWalked: 1}
		if e != nil && ctx.Err() == nil {
			out.Errors = []string{fmt.Sprintf("%s: %v", t.GraphPath, e)}
			out.ErrorPaths = []string{t.GraphPath}
		}
		if hadErr {
			out.ParseErrors = []string{t.GraphPath}
		}
		out.Matches = applyMatchFilter(m, opts.Filter)
		sort.Slice(out.Matches, func(i, j int) bool {
			if out.Matches[i].File != out.Matches[j].File {
				return out.Matches[i].File < out.Matches[j].File
			}
			return out.Matches[i].Line < out.Matches[j].Line
		})
		out.Total = len(out.Matches)
		if out.Total > opts.Limit {
			out.Matches = out.Matches[:opts.Limit]
			out.Truncated = true
		}
		return out, ctx.Err()
	}

	workers := min(opts.Concurrency, len(plan.targets))
	jobs := make(chan Target, len(plan.targets))
	results := make(chan []Match, workers)

	var (
		errMu       sync.Mutex
		cappedErrs  []string
		errorPaths  []string
		parseErrors []string
	)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				if ctx.Err() != nil {
					return
				}
				m, hadErr, e := plan.runTarget(ctx, t, opts)
				if e != nil && ctx.Err() == nil {
					msg := fmt.Sprintf("%s: %v", t.GraphPath, e)
					errMu.Lock()
					if len(cappedErrs) < opts.Concurrency {
						cappedErrs = append(cappedErrs, msg)
					}
					errorPaths = append(errorPaths, t.GraphPath)
					errMu.Unlock()
				}
				if hadErr {
					errMu.Lock()
					parseErrors = append(parseErrors, t.GraphPath)
					errMu.Unlock()
				}
				if len(m) > 0 {
					results <- m
				}
			}
		}()
	}

	go func() {
		for _, t := range plan.targets {
			jobs <- t
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	out := Result{FilesWalked: len(plan.targets)}
	for batch := range results {
		out.Matches = append(out.Matches, batch...)
	}
	out.Matches = applyMatchFilter(out.Matches, opts.Filter)
	out.Errors = cappedErrs
	out.ErrorPaths = sortDedupStrings(errorPaths)
	out.ParseErrors = sortDedupStrings(parseErrors)

	// Stable order: by file then line. Important for golden tests
	// and for agent UX (consistent listings across reruns).
	sort.Slice(out.Matches, func(i, j int) bool {
		if out.Matches[i].File != out.Matches[j].File {
			return out.Matches[i].File < out.Matches[j].File
		}
		return out.Matches[i].Line < out.Matches[j].Line
	})

	out.Total = len(out.Matches)
	if out.Total > opts.Limit {
		out.Matches = out.Matches[:opts.Limit]
		out.Truncated = true
	}
	return out, ctx.Err()
}

// plan is the per-run state: one compiled query per language, the
// target list filtered by Language and ExcludeTests, and the detector
// definition (if any).
type plan struct {
	queries  map[string]*parser.PreparedQuery
	detector *Detector
	targets  []Target
	pattern  string
}

func buildPlan(opts Options) (*plan, error) {
	p := &plan{queries: make(map[string]*parser.PreparedQuery)}

	// Detector mode: ignore Pattern + Language; the detector's
	// per-language map drives both query compilation and target
	// filtering.
	if opts.Detector != "" {
		d, ok := lookupDetector(opts.Detector)
		if !ok {
			return nil, fmt.Errorf("astquery: unknown detector %q (call ListDetectors to enumerate)", opts.Detector)
		}
		p.detector = d
		for _, t := range opts.Targets {
			if _, has := d.Languages[t.Language]; !has {
				continue
			}
			if (opts.ExcludeTests || d.ExcludeTests) && t.isTest() {
				continue
			}
			p.targets = append(p.targets, t)
		}
		// Compile one query per language used by the detector,
		// but only languages that actually have targets — saves
		// CGO compile cost when the index is monolingual.
		used := make(map[string]bool)
		for _, t := range p.targets {
			used[t.Language] = true
		}
		for lang := range used {
			pat, ok := d.Languages[lang]
			if !ok {
				continue
			}
			tsLang := opts.Resolver(lang)
			if tsLang == nil {
				continue
			}
			q, err := parser.NewPreparedQuery(pat, tsLang)
			if err != nil {
				p.close()
				return nil, fmt.Errorf("astquery: detector %q has invalid pattern for language %q: %w", d.Name, lang, err)
			}
			p.queries[lang] = q
		}
		return p, nil
	}

	// Raw-pattern mode: one query, one language.
	p.pattern = opts.Pattern
	for _, t := range opts.Targets {
		if opts.Language != "" && t.Language != opts.Language {
			continue
		}
		if opts.ExcludeTests && t.isTest() {
			continue
		}
		p.targets = append(p.targets, t)
	}
	used := make(map[string]bool)
	for _, t := range p.targets {
		used[t.Language] = true
	}
	for lang := range used {
		tsLang := opts.Resolver(lang)
		if tsLang == nil {
			continue
		}
		q, err := parser.NewPreparedQuery(opts.Pattern, tsLang)
		if err != nil {
			p.close()
			return nil, fmt.Errorf("astquery: pattern compile (lang=%s): %w", lang, err)
		}
		p.queries[lang] = q
	}
	if len(p.queries) == 0 {
		return p, nil
	}
	return p, nil
}

func (p *plan) close() {
	for _, q := range p.queries {
		q.Close()
	}
	p.queries = nil
}

type matchCutoff struct {
	file string
	line int
}

func matchKeyLess(fileA string, lineA int, fileB string, lineB int) bool {
	if fileA != fileB {
		return fileA < fileB
	}
	return lineA < lineB
}

// readTargetSource returns the source bytes for t from either in-memory
// Target.Source (enforcing DefaultMaxFileSize without disk access) or a
// confined, bounded regular-file read from disk. Shared by both Run and
// RunBundle so cancellation and size checks behave identically.
func readTargetSource(ctx context.Context, t Target) ([]byte, error) {
	if t.Source != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if int64(len(t.Source)) > DefaultMaxFileSize {
			return nil, fmt.Errorf("file too large (%d bytes; cap %d)", len(t.Source), DefaultMaxFileSize)
		}
		return t.Source, nil
	}
	if t.Confine != nil {
		if err := t.Confine(t.AbsPath); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readBoundedFile(t.AbsPath, defaultMaxFileSize)
}

func (p *plan) runTarget(ctx context.Context, t Target, opts Options) ([]Match, bool, error) {
	if p.queries[t.Language] == nil {
		return nil, false, nil
	}
	src, err := readTargetSource(ctx, t)
	if err != nil {
		return nil, false, err
	}
	return p.runBytes(ctx, t, opts, src)
}

func (p *plan) runBytes(_ context.Context, t Target, opts Options, src []byte) ([]Match, bool, error) {
	q := p.queries[t.Language]
	if q == nil {
		return nil, false, nil
	}

	tsLang := opts.Resolver(t.Language)
	if tsLang == nil {
		return nil, false, fmt.Errorf("no tree-sitter binding for language %q", t.Language)
	}
	tree, err := parser.ParseFile(src, tsLang)
	if err != nil {
		return nil, false, err
	}
	defer tree.Close()

	var out []Match
	root := tree.RootNode()
	hadErr := root.HasError()
	root.WithScratch(func() {
		matchPrepared(
			q,
			p.detector,
			root,
			src,
			t,
			opts.MaxMatchText,
			opts.SymbolLookup,
			nil,
			func(m Match) {
				out = append(out, m)
			},
		)
	})
	return out, hadErr, nil
}

// matchPrepared streams matches from a precompiled query against an already
// parsed root node, applying anchor selection, optional detector PostFilter,
// lock-free monotonic cutoff fast-drop, rune-safe truncation, capture
// extraction, and optional symbol lookup. Returns the count of matches dropped
// by cutoff (still counted toward Result.Total).
func matchPrepared(
	q *parser.PreparedQuery,
	detector *Detector,
	root *sitter.Node,
	src []byte,
	t Target,
	maxMatchText int,
	symbolLookup SymbolLookup,
	cutoff *atomic.Pointer[matchCutoff],
	emit func(Match),
) (dropped int) {
	var (
		srcHash     [32]byte
		srcHashDone bool
	)
	parser.EachMatch(q, root, src, func(h parser.QueryResult) {
		// Prefer a "@match" capture as the row's anchor; fall back
		// to the largest captured node when the user didn't tag
		// one. This matches ast-grep's convention without making
		// every detector spell @match explicitly.
		anchor := pickAnchor(h.Captures)
		if anchor == nil {
			return
		}
		if detector != nil && detector.PostFilter != nil && !detector.PostFilter(h, src) {
			return
		}
		line := anchor.StartLine + 1
		if cutoff != nil {
			if c := cutoff.Load(); c != nil && !matchKeyLess(t.GraphPath, line, c.file, c.line) {
				dropped++
				return
			}
		}
		if !srcHashDone {
			srcHash = blake3.Sum256(src)
			srcHashDone = true
		}
		capCount := len(h.Captures)
		if _, ok := h.Captures["match"]; ok {
			capCount--
		}
		var caps map[string]string
		if capCount > 0 {
			caps = make(map[string]string, capCount)
			for name, cn := range h.Captures {
				if name == "match" {
					continue
				}
				caps[name] = truncateRune(cn.Text, maxMatchText)
			}
		}
		spans := make([]LineSpan, len(h.CaptureNodes))
		for i, cn := range h.CaptureNodes {
			spans[i] = LineSpan{Start: cn.StartLine + 1, End: cn.EndLine + 1}
		}
		m := Match{
			File:       t.GraphPath,
			Line:       line,
			EndLine:    anchor.EndLine + 1,
			Column:     anchor.StartCol,
			EndCol:     anchor.EndCol,
			Language:   t.Language,
			Text:       truncateRune(anchor.Text, maxMatchText),
			Captures:   caps,
			SourceHash: srcHash,

			CaptureSpans: spans,
		}
		if detector != nil {
			m.Detector = detector.Name
			m.Severity = detector.Severity
		}
		if symbolLookup != nil {
			m.SymbolID, m.SymbolName = symbolLookup(t.GraphPath, m.Line)
		}
		emit(m)
	})
	return dropped
}

// pickAnchor selects the most useful capture as the result's anchor.
// Priority: explicit `@match` capture > longest captured span (breaking
// equal-length ties deterministically by capture name). The fallback is
// important for detectors that only define semantic captures and never an
// explicit `@match`.
func pickAnchor(caps map[string]*parser.CapturedNode) *parser.CapturedNode {
	if m, ok := caps["match"]; ok {
		return m
	}
	var best *parser.CapturedNode
	bestLen := -1
	bestName := ""
	for name, c := range caps {
		l := len(c.Text)
		if l > bestLen || (l == bestLen && name < bestName) {
			best = c
			bestLen = l
			bestName = name
		}
	}
	return best
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		if st.IsDir() {
			return nil, fmt.Errorf("path is a directory")
		}
		return nil, fmt.Errorf("path is not a regular file (%s)", st.Mode().Type())
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("file too large (%d bytes; cap %d)", st.Size(), maxBytes)
	}
	size := max(st.Size(), 0)
	limit := int(maxBytes) + 1
	buf := make([]byte, 0, min(int(size)+1, limit))
	for {
		n, rerr := f.Read(buf[len(buf):cap(buf)])
		if n > 0 {
			buf = buf[:len(buf)+n]
			if int64(len(buf)) > maxBytes {
				return nil, fmt.Errorf("file too large (%d bytes; cap %d)", len(buf), maxBytes)
			}
		}
		if rerr == io.EOF {
			return buf, nil
		}
		if rerr != nil {
			return nil, rerr
		}
		if len(buf) == cap(buf) {
			newCap := min(max(cap(buf)*2, 512), limit)
			grown := make([]byte, len(buf), newCap)
			copy(grown, buf)
			buf = grown
		}
	}
}

// truncateRune cuts s to the first n bytes that fall on a UTF-8
// boundary. Appends "…" when truncation actually fired so consumers
// don't mistake a snipped result for a complete one.
func truncateRune(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Walk back to a rune start.
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// RunOnSource executes one query against in-memory source bytes
// without touching the filesystem. Useful for unit tests, for the
// "lint this buffer before commit" UX, and for any caller that
// already has the bytes in hand. The function builds a Plan with a
// single synthetic Target whose GraphPath equals filePath; pass an
// empty filePath when the caller doesn't care.
//
// Limit / MaxMatchText / ExcludeTests are honored. SymbolLookup is
// honored too so a caller threading a graph in can still get
// enclosing-symbol enrichment for buffer-side lints.
func RunOnSource(ctx context.Context, opts Options, filePath, language string, src []byte) (Result, error) {
	if opts.Pattern == "" && opts.Detector == "" {
		return Result{}, errNoQuery
	}
	if opts.Resolver == nil {
		opts.Resolver = DefaultLanguageResolver
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultLimit
	}
	if opts.MaxMatchText <= 0 {
		opts.MaxMatchText = defaultMaxMatchText
	}
	target := Target{
		AbsPath:   filePath,
		GraphPath: filePath,
		Language:  language,
	}
	opts.Targets = []Target{target}
	plan, err := buildPlan(opts)
	if err != nil {
		return Result{}, err
	}
	defer plan.close()

	matches, hadErr, runErr := plan.runBytes(ctx, target, opts, src)
	out := Result{FilesWalked: 1}
	if runErr != nil {
		out.Errors = []string{fmt.Sprintf("%s: %v", filePath, runErr)}
		out.ErrorPaths = []string{filePath}
	}
	if hadErr {
		out.ParseErrors = []string{filePath}
	}
	out.Matches = applyMatchFilter(matches, opts.Filter)
	out.Total = len(out.Matches)
	if out.Total > opts.Limit {
		out.Matches = out.Matches[:opts.Limit]
		out.Truncated = true
	}
	return out, nil
}

func sortDedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	sort.Strings(in)
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// IsTestPath returns true when the file path looks like a test under
// any of Gortex's recognised conventions. The list is deliberately
// conservative; false negatives (a test we don't recognise) ship
// matches that the agent can drop, which is much better than false
// positives (skipping production code that happens to have "test" in
// the name). Pass the path inside the repository: folders above the
// checkout say nothing about the file.
func IsTestPath(path string) bool {
	base := filepath.Base(path)
	// The leading slash lets a top-level `tests/` match like a nested one.
	dir := "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Dir(path)), "/")
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return true
	case strings.HasSuffix(base, ".test.ts"), strings.HasSuffix(base, ".test.tsx"),
		strings.HasSuffix(base, ".test.js"), strings.HasSuffix(base, ".test.jsx"),
		strings.HasSuffix(base, ".spec.ts"), strings.HasSuffix(base, ".spec.tsx"),
		strings.HasSuffix(base, ".spec.js"), strings.HasSuffix(base, ".spec.jsx"):
		return true
	case strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return true
	case strings.HasSuffix(base, "_test.py"):
		return true
	case strings.HasSuffix(base, "_test.rb"), strings.HasSuffix(base, "_spec.rb"):
		return true
	case strings.HasSuffix(base, "Test.java"), strings.HasSuffix(base, "Tests.java"),
		strings.HasSuffix(base, "IT.java"):
		return true
	case strings.Contains(dir, "/__tests__/") || strings.HasSuffix(dir, "/__tests__"):
		return true
	case strings.Contains(dir, "/test/") || strings.Contains(dir, "/tests/") || strings.Contains(dir, "/spec/"):
		return true
	}
	return false
}

// Compile-time checks: the matchPrepared hot path takes a *parser.PreparedQuery
// pointer; ensure we never lose the reference and force-close it under
// us. The plan owns every query and closes them in plan.close().
var _ = parser.EachMatch

// applyMatchFilter keeps the matches filter accepts (all when filter is nil).
func applyMatchFilter(matches []Match, filter func(*Match) bool) []Match {
	if filter == nil {
		return matches
	}
	kept := matches[:0]
	for i := range matches {
		if filter(&matches[i]) {
			kept = append(kept, matches[i])
		}
	}
	return kept
}
