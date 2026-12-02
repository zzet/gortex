package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/review"
)

// Package-level ceilings (vars rather than consts so unit tests can exercise
// multi-batch chunk flushing without allocating 32 MiB fixtures).
var (
	reviewBatchCapBytes            = 32 * 1024 * 1024
	reviewSourcesRetentionCapBytes = 32 * 1024 * 1024
)

// errOversized marks a file or reconstructed buffer exceeding
// astquery.DefaultMaxFileSize (4 MiB). When hit on a rulepack-eligible file,
// Step A short-circuits directly into FilesSkipped and never falls through to
// Tier 3 single-hunk reconstruction.
var errOversized = errors.New("file exceeds maximum AST scan size")

// parseDiffArg extracts the optional `diff` tool argument while distinguishing
// absent/null from an explicit empty string (`diff: ""`) and preserving raw
// trailing whitespace/blank lines. Non-string values return a tool error.
func parseDiffArg(req mcp.CallToolRequest) (diffText string, diffProvided bool, err error) {
	args := req.GetArguments()
	if args == nil {
		return "", false, nil
	}
	raw, ok := args["diff"]
	if !ok || raw == nil {
		return "", false, nil
	}
	s, isStr := raw.(string)
	if !isStr {
		return "", false, fmt.Errorf("diff must be a string")
	}
	return s, true, nil
}

// reviewAccessPolicy resolves repository-access and disk-read permissions once
// per review request. Under MultiIndexer every indexed node has a non-empty
// RepoPrefix, so an unresolved empty repoPrefix cannot query the graph or read
// disk; on a standalone single-repo server (s.multiIndexer == nil) an empty
// repoPrefix remains permitted even when callers pass repo: "." or a path.
func (s *Server) reviewAccessPolicy(ctx context.Context, req mcp.CallToolRequest, repoRoot, repoPrefix string) (allowedRepos map[string]bool, repoAllowed, diskReadAllowed bool, err error) {
	allowedRepos, err = s.resolveRepoFilter(ctx, req)
	if err != nil {
		return nil, false, false, err
	}
	repoAllowed = (s.multiIndexer != nil && repoPrefix != "" && (allowedRepos == nil || allowedRepos[repoPrefix])) ||
		(s.multiIndexer == nil && (repoPrefix == "" || allowedRepos == nil || allowedRepos[repoPrefix]))
	diskReadAllowed = repoRoot != "" && !requestReadsCommittedTree(ctx) && repoAllowed
	return allowedRepos, repoAllowed, diskReadAllowed, nil
}

// reviewDiskConfine holds request-scoped confinement guards (symlinkGuard +
// mutex-guarded pathguard.Confiner) shared safely across concurrent RunBundle
// workers and ChangeView.ReadFile callbacks.
type reviewDiskConfine struct {
	repoRoot     string
	symlinkGuard func(absPath string) error
	confinerMu   sync.Mutex
	confiner     *pathguard.Confiner
}

func (s *Server) newReviewDiskConfine(ctx context.Context, repoRoot string) *reviewDiskConfine {
	return newReviewDiskConfineWithGuard(repoRoot, s.symlinkGuardForRequest(ctx))
}

func newReviewDiskConfineWithGuard(repoRoot string, symlinkGuard func(absPath string) error) *reviewDiskConfine {
	c := &reviewDiskConfine{
		repoRoot:     repoRoot,
		symlinkGuard: symlinkGuard,
	}
	if repoRoot != "" {
		c.confiner = pathguard.NewConfiner(repoRoot)
	}
	return c
}

func (c *reviewDiskConfine) checkAbs(abs string) error {
	if c == nil {
		return fmt.Errorf("%w: no repository root", errPathEscape)
	}
	if c.symlinkGuard != nil {
		if err := c.symlinkGuard(abs); err != nil {
			return err
		}
	}
	c.confinerMu.Lock()
	escapes := c.confiner != nil && c.confiner.Escapes(abs)
	c.confinerMu.Unlock()
	if escapes {
		return fmt.Errorf("%w: %q escapes repository root", errPathEscape, abs)
	}
	return nil
}

// targetConfine is a FIFO-safe, concurrency-safe Target.Confine closure for any
// disk-backed astquery.Target.
func (c *reviewDiskConfine) targetConfine(abs string) error {
	if err := c.checkAbs(abs); err != nil {
		return err
	}
	f, err := openRegularFile(abs)
	if err != nil {
		return err
	}
	return f.Close()
}

// readRegularBoundedWithinRoot confines rel within repoRoot, refuses non-regular
// files (FIFOs, sockets, devices, directories) without blocking, enforces
// astquery.DefaultMaxFileSize (returning errOversized when exceeded), and always
// returns a non-nil []byte{} on a 0-byte regular file.
func (c *reviewDiskConfine) readRegularBoundedWithinRoot(rel string) ([]byte, error) {
	if c == nil || c.repoRoot == "" {
		return nil, fmt.Errorf("%w: no repository root", errPathEscape)
	}
	rel = cleanRepoRelPath(rel)
	if rel == "" || rel == "." {
		return nil, fmt.Errorf("invalid relative path")
	}
	abs := filepath.Join(c.repoRoot, filepath.FromSlash(rel))
	if err := c.checkAbs(abs); err != nil {
		return nil, err
	}
	f, err := openRegularFile(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, serr := f.Stat(); serr == nil && st.Size() > astquery.DefaultMaxFileSize {
		return nil, errOversized
	}
	data, err := io.ReadAll(io.LimitReader(f, astquery.DefaultMaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > astquery.DefaultMaxFileSize {
		return nil, errOversized
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

type reviewChangesetOpts struct {
	repoRoot        string
	repoPrefix      string
	scope           string
	baseRef         string
	diffText        string
	diffProvided    bool
	needImpact      bool
	needChangeView  bool
	needPackSources bool
}

type preparedChangeset struct {
	diff            *analysis.DiffResult
	changeView      *review.ChangeView
	rulepack        []astquery.Match
	impact          map[string]*analysis.ImpactResult
	checks          *review.ReviewChecks
	coverageKnown   bool
	rawDiff         string
	repoAllowed     bool
	diskReadAllowed bool
}

type reconstructTier int

const (
	tierNone reconstructTier = iota
	tier1NewFile
	tier2aPatchedDisk
	tier2bDiskPostImg
	tier3Start1
	tier3Partial
	tierOnDisk
)

type batchTargetMeta struct {
	fileIdx     int
	tier        reconstructTier
	relPath     string
	graphKey    string
	hunkIdx     int
	headerLines int
	newStart    int
	newCount    int
	lang        string
	rawHunk     string // retained only for Tier 3 Pass-1 hunks that might queue Pass 2
	pass2Kind   tier3Pass2Kind
}

type tier3Pass2Kind int

const (
	pass2None tier3Pass2Kind = iota
	pass2GoDeclWrap
	pass2GoFuncWrap
	pass2PyDedent
)

type reviewFileState struct {
	fd               analysis.UnifiedFileDiff
	lang             string
	absPath          string
	rulepackEligible bool
	tier             reconstructTier
	oversized        bool
	impactMatched    bool
	rulepackErrored  bool
	rulepackParseErr bool
	editedNewSpans   []analysis.MatchSpan
}

type collectedBatchMatch struct {
	meta  batchTargetMeta
	match astquery.Match
}

type reviewBatchRunner struct {
	detectors    []string
	detLangs     map[string]map[string]bool
	keyPrefix    string
	nextIdx      int
	targets      []astquery.Target
	batchBytes   int
	metas        map[string]batchTargetMeta
	matches      []collectedBatchMatch
	erroredKeys  map[string]bool
	parseErrKeys map[string]bool
	fileStates   []reviewFileState
}

func newReviewBatchRunner(detectors []string, detLangs map[string]map[string]bool, keyPrefix string, fileStates []reviewFileState) *reviewBatchRunner {
	return &reviewBatchRunner{
		detectors:    detectors,
		detLangs:     detLangs,
		keyPrefix:    keyPrefix,
		metas:        make(map[string]batchTargetMeta),
		erroredKeys:  make(map[string]bool),
		parseErrKeys: make(map[string]bool),
		fileStates:   fileStates,
	}
}

func (r *reviewBatchRunner) add(ctx context.Context, target astquery.Target, meta batchTargetMeta) error {
	sz := len(target.Source)
	if len(r.targets) > 0 && r.batchBytes+sz > reviewBatchCapBytes {
		if err := r.flush(ctx); err != nil {
			return err
		}
	}
	key := fmt.Sprintf("%s%d", r.keyPrefix, r.nextIdx)
	r.nextIdx++
	target.GraphPath = key
	r.metas[key] = meta
	r.targets = append(r.targets, target)
	r.batchBytes += sz
	return nil
}

func (r *reviewBatchRunner) flush(ctx context.Context) error {
	if len(r.targets) == 0 {
		return nil
	}
	batchTargets := r.targets
	bundleResults, err := astquery.RunBundle(ctx, astquery.BundleOptions{
		Detectors:    r.detectors,
		Targets:      batchTargets,
		Resolver:     astquery.DefaultLanguageResolver,
		Limit:        5000,
		ExcludeTests: true,
	})
	// Immediately release Target.Source references so GC reclaims memory before
	// the next chunked batch.
	batchKeys := make([]string, len(batchTargets))
	for i := range batchTargets {
		batchKeys[i] = batchTargets[i].GraphPath
		batchTargets[i].Source = nil
	}
	r.targets = r.targets[:0]
	r.batchBytes = 0

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return err
	}

	for _, dr := range bundleResults {
		if dr.Err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// Treat any non-context detector error as skipping that detector's
			// eligible targets in this batch.
			langs := r.detLangs[dr.Detector]
			for _, k := range batchKeys {
				meta := r.metas[k]
				if len(langs) == 0 || langs[meta.lang] {
					r.erroredKeys[k] = true
					if meta.fileIdx >= 0 && meta.fileIdx < len(r.fileStates) {
						r.fileStates[meta.fileIdx].rulepackErrored = true
					}
				}
			}
			continue
		}
		for _, ep := range dr.Result.ErrorPaths {
			r.erroredKeys[ep] = true
			if meta, ok := r.metas[ep]; ok && meta.fileIdx >= 0 && meta.fileIdx < len(r.fileStates) {
				r.fileStates[meta.fileIdx].rulepackErrored = true
			}
		}
		for _, pe := range dr.Result.ParseErrors {
			r.parseErrKeys[pe] = true
		}
		for _, m := range dr.Result.Matches {
			if meta, ok := r.metas[m.File]; ok {
				r.matches = append(r.matches, collectedBatchMatch{meta: meta, match: m})
			}
		}
	}
	return nil
}

func reviewDetectorCatalog() (names []string, reviewLangs map[string]bool, detLangs map[string]map[string]bool) {
	bundle := astquery.DetectorsByCategory("review")
	names = make([]string, len(bundle))
	reviewLangs = make(map[string]bool)
	detLangs = make(map[string]map[string]bool, len(bundle))
	for i, d := range bundle {
		names[i] = d.Name
		dl := make(map[string]bool, len(d.Languages))
		for lang := range d.Languages {
			l := strings.ToLower(lang)
			reviewLangs[l] = true
			dl[l] = true
		}
		detLangs[d.Name] = dl
	}
	return names, reviewLangs, detLangs
}

func langForFileExt(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return "go"
	case ".py", ".pyi", ".pyw":
		return "python"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "tsx"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "javascript"
	case ".rs":
		return "rust"
	case ".rb":
		return "ruby"
	case ".java":
		return "java"
	case ".kt", ".kts":
		return "kotlin"
	case ".scala":
		return "scala"
	case ".cs":
		return "csharp"
	case ".cpp", ".cc", ".cxx", ".hpp", ".hh", ".hxx":
		return "cpp"
	case ".c", ".h":
		return "c"
	case ".php":
		return "php"
	case ".ex", ".exs":
		return "elixir"
	case ".sh", ".bash":
		return "bash"
	case ".swift":
		return "swift"
	case ".dart":
		return "dart"
	case ".mq4", ".mq5", ".mqh":
		return "mql"
	default:
		return ""
	}
}

func isCodeExt(rel string) bool {
	ext := strings.ToLower(filepath.Ext(rel))
	if ext == "" {
		return false
	}
	if _, ok := testLangByExt[ext]; ok {
		return true
	}
	if lang := langForFileExt(rel); lang != "" && astquery.DefaultLanguageResolver(lang) != nil {
		return true
	}
	return false
}

func syntheticAbsPath(repoRoot, rel string, unsafePath bool) string {
	if !unsafePath && repoRoot != "" {
		return filepath.Join(repoRoot, filepath.FromSlash(rel))
	}
	return "/" + strings.TrimLeft(filepath.ToSlash(rel), "/")
}

// prepareReviewChangeset is the single unified substrate builder for all four
// review handlers (review, review_pack, post_review, critique_review), serving
// both pasted diffs and on-disk git diffs with uniform eligibility, confinement,
// chunked single-parse RunBundle execution, and explicit CheckStatus accounting.
func (s *Server) prepareReviewChangeset(ctx context.Context, req mcp.CallToolRequest, opts reviewChangesetOpts) (*preparedChangeset, error) {
	_, repoAllowed, diskReadAllowed, err := s.reviewAccessPolicy(ctx, req, opts.repoRoot, opts.repoPrefix)
	if err != nil {
		return nil, err
	}
	if opts.diffProvided {
		return s.preparePastedDiffChangeset(ctx, opts, repoAllowed, diskReadAllowed)
	}
	return s.prepareOnDiskChangeset(ctx, opts, repoAllowed, diskReadAllowed)
}

func (s *Server) prepareOnDiskChangeset(ctx context.Context, opts reviewChangesetOpts, repoAllowed, diskReadAllowed bool) (*preparedChangeset, error) {
	if !repoAllowed {
		return nil, fmt.Errorf("repository %q is not accessible in the active scope", opts.repoPrefix)
	}
	if requestReadsCommittedTree(ctx) {
		return nil, errViewHasNoWorkingCopy
	}
	if opts.repoRoot == "" {
		return nil, fmt.Errorf("could not resolve a repository root for the changeset diff")
	}
	if err := gitcmd.ValidateRef(opts.baseRef); err != nil {
		return nil, err
	}

	gitCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		gitCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	rawOut, err := gitcmd.Run(gitcmd.WithClass(gitCtx, gitcmd.Interactive), opts.repoRoot, analysis.GitDiffArgs(opts.scope, opts.baseRef, 3)...)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}
	rawDiff := string(rawOut)
	parsed := analysis.ParseUnifiedDiff(rawDiff)

	if len(parsed) == 0 {
		var cv *review.ChangeView
		if opts.needChangeView {
			cv = &review.ChangeView{
				RepoRoot:   "",
				RepoPrefix: opts.repoPrefix,
				ByFile:     map[string]*review.FileChange{},
			}
		}
		return &preparedChangeset{
			diff:       &analysis.DiffResult{},
			changeView: cv,
			checks: &review.ReviewChecks{
				Rulepack: review.CheckStatus{Status: review.CheckNotApplicable, Reason: "no changed files"},
				Impact:   review.CheckStatus{Status: review.CheckNotApplicable, Reason: "no changed files"},
			},
			rawDiff:         rawDiff,
			repoAllowed:     repoAllowed,
			diskReadAllowed: diskReadAllowed,
		}, nil
	}

	graphReader := s.readerFor(ctx)
	diskConfine := s.newReviewDiskConfine(ctx, opts.repoRoot)

	reportHunks, fileChanges := analysis.ReportHunksAndChanges(parsed)
	matchSpans := analysis.MatchSpansFromParsed(parsed)
	diffResult, lookedUpIndexed, err := analysis.MapDiffSpansContext(ctx, graphReader, opts.repoPrefix, matchSpans, reportHunks, fileChanges)
	if err != nil {
		return nil, err
	}

	var changeView *review.ChangeView
	if opts.needChangeView {
		changeView = review.ChangeViewFromParsed("", opts.repoPrefix, parsed)
		changeView.ReadFile = func(relPath string) ([]byte, bool) {
			if !diskReadAllowed {
				return nil, false
			}
			data, rerr := diskConfine.readRegularBoundedWithinRoot(relPath)
			if rerr != nil {
				return nil, false
			}
			return data, true
		}
	}

	detectorNames, reviewLangs, detLangs := reviewDetectorCatalog()
	indexedCache := make(map[string]bool)

	probeLangAndIndex := func(rel string, unsafe bool) string {
		if !unsafe && rel != "" && graphReader != nil {
			gk := analysis.GraphKey(opts.repoPrefix, rel, analysis.RepoRelativePath)
			if n := graphReader.GetNode(gk); n != nil {
				indexedCache[rel] = true
				if n.Language != "" {
					return strings.ToLower(n.Language)
				}
			}
		}
		return langForFileExt(rel)
	}

	fileStates := make([]reviewFileState, len(parsed))
	runner := newReviewBatchRunner(detectorNames, detLangs, "\x00t:", fileStates)

	// Deduplicate on-disk rulepack candidates by clean NewPath (first entry wins
	// for identical path, while rename a.go -> b.go + added a.go keep distinct
	// NewPaths "b.go" and "a.go").
	seenRulepackPath := make(map[string]bool)
	for i, f := range parsed {
		fs := &fileStates[i]
		fs.fd = f
		if f.Kind == analysis.FileDeleted {
			fs.impactMatched = !f.UnsafeOldPath
			continue
		}
		if f.Binary {
			continue
		}
		fs.lang = probeLangAndIndex(f.NewPath, f.UnsafeNewPath)
		fs.absPath = syntheticAbsPath(opts.repoRoot, f.NewPath, f.UnsafeNewPath)
		if f.Kind == analysis.FileRenamed {
			fs.impactMatched = !f.UnsafeOldPath && !f.UnsafeNewPath
		} else if len(f.Hunks) > 0 {
			fs.impactMatched = !f.UnsafeNewPath
		}

		eligible := !f.UnsafeNewPath &&
			(len(f.Hunks) > 0 || f.Kind == analysis.FileAdded) &&
			!astquery.IsTestPath(fs.absPath) &&
			reviewLangs[fs.lang] &&
			!seenRulepackPath[f.NewPath]
		if !eligible {
			continue
		}
		seenRulepackPath[f.NewPath] = true
		fs.rulepackEligible = true
		fs.tier = tierOnDisk

		data, rerr := diskConfine.readRegularBoundedWithinRoot(f.NewPath)
		if rerr != nil {
			if errors.Is(rerr, errOversized) {
				fs.oversized = true
			}
			fs.rulepackErrored = true
			continue
		}
		gk := analysis.GraphKey(opts.repoPrefix, f.NewPath, analysis.RepoRelativePath)
		if err := runner.add(ctx, astquery.Target{
			AbsPath:  fs.absPath,
			Language: fs.lang,
			Source:   data,
		}, batchTargetMeta{
			fileIdx:  i,
			tier:     tierOnDisk,
			relPath:  f.NewPath,
			graphKey: gk,
			lang:     fs.lang,
		}); err != nil {
			return nil, err
		}
	}

	if err := runner.flush(ctx); err != nil {
		return nil, err
	}
	for pk := range runner.parseErrKeys {
		if meta, ok := runner.metas[pk]; ok {
			fileStates[meta.fileIdx].rulepackParseErr = true
		}
	}

	// Ground surviving on-disk matches with graph metadata, setting m.File to
	// graphKey strictly around enrichment+grounding and restoring relPath.
	var matches []astquery.Match
	if len(runner.matches) > 0 {
		ground := make([]astquery.Match, len(runner.matches))
		gkToRel := make(map[string]string, len(runner.matches))
		for i, cm := range runner.matches {
			m := cm.match
			m.File = cm.meta.graphKey
			gkToRel[cm.meta.graphKey] = cm.meta.relPath
			ground[i] = m
		}
		s.enrichASTMatchesContext(ctx, ground)
		kept := review.GroundReviewMatches(graphReader, ground)
		for i := range kept {
			if rel, ok := gkToRel[kept[i].File]; ok {
				kept[i].File = rel
			} else {
				kept[i].File = reviewRepoRelPath(kept[i].File, opts.repoPrefix)
			}
		}
		matches = kept
	}

	checks := s.buildReviewChecks(opts, graphReader, repoAllowed, fileStates, lookedUpIndexed, indexedCache)

	var impact map[string]*analysis.ImpactResult
	var coverageKnown bool
	if opts.needImpact {
		impact = s.reviewImpact(ctx, diffResult.ChangedSymbols)
		if repoAllowed && len(diffResult.ChangedSymbols) > 0 {
			coverageKnown = s.coverageKnownForDiff(ctx, opts.repoPrefix, diffResult.ChangedFiles)
		}
	}

	return &preparedChangeset{
		diff:            diffResult,
		changeView:      changeView,
		rulepack:        matches,
		impact:          impact,
		checks:          checks,
		coverageKnown:   coverageKnown,
		rawDiff:         rawDiff,
		repoAllowed:     repoAllowed,
		diskReadAllowed: diskReadAllowed,
	}, nil
}

func (s *Server) preparePastedDiffChangeset(ctx context.Context, opts reviewChangesetOpts, repoAllowed, diskReadAllowed bool) (*preparedChangeset, error) {
	if strings.TrimSpace(opts.diffText) == "" {
		var cv *review.ChangeView
		if opts.needChangeView {
			cv = &review.ChangeView{
				RepoRoot:   "",
				RepoPrefix: opts.repoPrefix,
				ByFile:     map[string]*review.FileChange{},
			}
		}
		return &preparedChangeset{
			diff:       &analysis.DiffResult{},
			changeView: cv,
			checks: &review.ReviewChecks{
				Rulepack: review.CheckStatus{Status: review.CheckNotApplicable, Reason: "empty diff"},
				Impact:   review.CheckStatus{Status: review.CheckNotApplicable, Reason: "empty diff"},
			},
			rawDiff:         "",
			repoAllowed:     repoAllowed,
			diskReadAllowed: diskReadAllowed,
		}, nil
	}

	parsed := analysis.ParseUnifiedDiff(opts.diffText)
	if len(parsed) == 0 {
		return nil, fmt.Errorf("invalid unified diff: no file headers or hunks found")
	}

	var graphReader graph.Reader
	if repoAllowed {
		graphReader = s.readerFor(ctx)
	}
	var diskConfine *reviewDiskConfine
	if diskReadAllowed {
		diskConfine = s.newReviewDiskConfine(ctx, opts.repoRoot)
	}

	touchedPaths := make(map[string]bool, len(parsed)*2)
	for _, f := range parsed {
		if f.OldPath != "" {
			touchedPaths[cleanRepoRelPath(f.OldPath)] = true
		}
		if f.NewPath != "" {
			touchedPaths[cleanRepoRelPath(f.NewPath)] = true
		}
	}
	verifiedPostDisk := make(map[string]bool)

	var changeView *review.ChangeView
	sourcesBytes := 0
	if opts.needChangeView {
		changeView = review.ChangeViewFromParsed("", opts.repoPrefix, parsed)
		changeView.Sources = make(map[string][]byte)
		changeView.LineMaps = make(map[string]*review.LineMap)
	}

	clearSource := func(p string) {
		p = cleanRepoRelPath(p)
		if changeView != nil && changeView.Sources != nil {
			if old, ok := changeView.Sources[p]; ok {
				sourcesBytes -= len(old)
				delete(changeView.Sources, p)
			}
		}
	}
	setSource := func(p string, data []byte) {
		if !opts.needPackSources || changeView == nil || changeView.Sources == nil {
			clearSource(p)
			return
		}
		p = cleanRepoRelPath(p)
		clearSource(p)
		if sourcesBytes+len(data) <= reviewSourcesRetentionCapBytes {
			// Retain a defensive copy or direct slice (data is owned here and
			// will not be mutated by astquery).
			changeView.Sources[p] = data
			sourcesBytes += len(data)
		}
	}
	clearLineMap := func(p string) {
		p = cleanRepoRelPath(p)
		if changeView != nil && changeView.LineMaps != nil {
			delete(changeView.LineMaps, p)
		}
	}
	setLineMap := func(p string, lm *review.LineMap) {
		p = cleanRepoRelPath(p)
		if changeView == nil || changeView.LineMaps == nil {
			return
		}
		if lm == nil {
			delete(changeView.LineMaps, p)
			return
		}
		changeView.LineMaps[p] = lm
	}
	invalidatePath := func(p string, clearVerified bool) {
		p = cleanRepoRelPath(p)
		if p == "" {
			return
		}
		clearSource(p)
		clearLineMap(p)
		if clearVerified {
			delete(verifiedPostDisk, p)
		}
	}

	detectorNames, reviewLangs, detLangs := reviewDetectorCatalog()
	indexedCache := make(map[string]bool)
	fileStates := make([]reviewFileState, len(parsed))
	pass1 := newReviewBatchRunner(detectorNames, detLangs, "\x00t:", fileStates)

	var matchSpans []analysis.MatchSpan
	reportHunks, fileChanges := analysis.ReportHunksAndChanges(parsed)

	// probeSide resolves language via 1-row PK lookup (falling back to ext) and
	// populates indexedCache respecting the authoritative-miss invariant:
	// PK hits record indexedCache[rel]=true; for non-rulepack files when
	// needImpact && isCodeExt, a GetFileNodes fallback records true/false; for
	// rulepack-eligible files on a PK miss, rel is left absent from indexedCache.
	probeSide := func(rel string, unsafe bool) (lang string, pkHit bool) {
		if graphReader != nil && !unsafe && rel != "" {
			gk := analysis.GraphKey(opts.repoPrefix, rel, analysis.RepoRelativePath)
			if n := graphReader.GetNode(gk); n != nil {
				indexedCache[rel] = true
				if n.Language != "" {
					return strings.ToLower(n.Language), true
				}
				return langForFileExt(rel), true
			}
		}
		return langForFileExt(rel), false
	}
	ensureNonRulepackIndexed := func(rel string, unsafe bool) (lang string, indexed bool) {
		if v, ok := indexedCache[rel]; ok {
			return "", v
		}
		if graphReader == nil || unsafe || rel == "" || !isCodeExt(rel) {
			return "", false
		}
		nodes := analysis.JoinFileNodes(graphReader, opts.repoPrefix, rel, analysis.RepoRelativePath)
		has := len(nodes) > 0
		indexedCache[rel] = has
		for _, n := range nodes {
			if n != nil && n.Language != "" {
				return strings.ToLower(n.Language), has
			}
		}
		return "", has
	}

	// Step A: Reconstruct post-change buffers and reconcile against disk.
	for i, f := range parsed {
		fs := &fileStates[i]
		fs.fd = f

		if f.Kind == analysis.FileDeleted {
			invalidatePath(f.OldPath, true)
			if !f.UnsafeOldPath && graphReader != nil {
				for _, h := range f.Hunks {
					matchSpans = append(matchSpans, h.EditedOldSpans...)
				}
				fs.impactMatched = true
			}
			continue
		}

		if f.Kind == analysis.FileRenamed && f.OldPath != "" && f.OldPath != f.NewPath {
			invalidatePath(f.OldPath, true)
		}

		if f.Binary {
			invalidatePath(f.NewPath, true)
			// Resolve graph presence for Step C binary classification.
			if opts.needImpact && graphReader != nil {
				if !f.UnsafeNewPath {
					_, _ = probeSide(f.NewPath, f.UnsafeNewPath)
				}
				if f.Kind == analysis.FileRenamed && !f.UnsafeOldPath {
					_, _ = probeSide(f.OldPath, f.UnsafeOldPath)
				}
			}
			continue
		}

		// Resolve language & indexed membership.
		if f.Kind == analysis.FileAdded {
			fs.lang = langForFileExt(f.NewPath)
		} else {
			langNew, pkNew := probeSide(f.NewPath, f.UnsafeNewPath)
			fs.lang = langNew
			if f.Kind == analysis.FileRenamed {
				langOld, _ := probeSide(f.OldPath, f.UnsafeOldPath)
				if fs.lang == "" {
					fs.lang = langOld
				}
			}
			fs.absPath = syntheticAbsPath(opts.repoRoot, f.NewPath, f.UnsafeNewPath)
			prelimRulepack := (len(f.Hunks) > 0) && !astquery.IsTestPath(fs.absPath) && reviewLangs[fs.lang]
			if !prelimRulepack && opts.needImpact {
				if !pkNew {
					if l, _ := ensureNonRulepackIndexed(f.NewPath, f.UnsafeNewPath); l != "" && fs.lang == "" {
						fs.lang = l
					}
				}
				if f.Kind == analysis.FileRenamed {
					if l, _ := ensureNonRulepackIndexed(f.OldPath, f.UnsafeOldPath); l != "" && fs.lang == "" {
						fs.lang = l
					}
				}
			}
		}

		if fs.absPath == "" {
			fs.absPath = syntheticAbsPath(opts.repoRoot, f.NewPath, f.UnsafeNewPath)
		}
		fs.rulepackEligible = (len(f.Hunks) > 0 || f.Kind == analysis.FileAdded) &&
			!astquery.IsTestPath(fs.absPath) &&
			reviewLangs[fs.lang]

		// Zero-hunk entries handled before anchor checks.
		if len(f.Hunks) == 0 {
			switch f.Kind {
			case analysis.FileRenamed:
				invalidatePath(f.NewPath, true)
				fs.impactMatched = repoAllowed && !f.UnsafeOldPath && !f.UnsafeNewPath
			case analysis.FileModified:
				invalidatePath(f.NewPath, true)
			case analysis.FileAdded:
				delete(verifiedPostDisk, cleanRepoRelPath(f.NewPath))
				clearLineMap(f.NewPath)
				emptyBuf := []byte{}
				setSource(f.NewPath, emptyBuf)
				fs.tier = tier1NewFile
				if fs.rulepackEligible {
					if err := pass1.add(ctx, astquery.Target{
						AbsPath:  fs.absPath,
						Language: fs.lang,
						Source:   emptyBuf,
					}, batchTargetMeta{
						fileIdx: i,
						tier:    tier1NewFile,
						relPath: f.NewPath,
						lang:    fs.lang,
					}); err != nil {
						return nil, err
					}
				}
			}
			continue
		}

		// Tier 1: Brand-new file (FileAdded).
		if f.Kind == analysis.FileAdded {
			delete(verifiedPostDisk, cleanRepoRelPath(f.NewPath))
			clearLineMap(f.NewPath)
			if len(f.Hunks) == 1 && f.Hunks[0].NewStart == 1 {
				buf, aerr := assembleAddedFileBounded(f.Hunks[0], astquery.DefaultMaxFileSize)
				if errors.Is(aerr, errOversized) {
					clearSource(f.NewPath)
					fs.oversized = true
					if fs.rulepackEligible {
						fs.rulepackErrored = true
					}
					continue
				}
				setSource(f.NewPath, buf)
				fs.tier = tier1NewFile
				if fs.rulepackEligible {
					if err := pass1.add(ctx, astquery.Target{
						AbsPath:  fs.absPath,
						Language: fs.lang,
						Source:   buf,
					}, batchTargetMeta{
						fileIdx: i,
						tier:    tier1NewFile,
						relPath: f.NewPath,
						lang:    fs.lang,
					}); err != nil {
						return nil, err
					}
				}
				continue
			}
			// Non-standard FileAdded falls through to Tier 3 (partial).
			clearSource(f.NewPath)
			if err := enqueueTier3File(ctx, opts, i, fs, pass1, true); err != nil {
				return nil, err
			}
			continue
		}

		// Tier 2: Existing or renamed file in tracked repoRoot.
		diskIndexed := indexedCache[f.NewPath] || (f.Kind == analysis.FileRenamed && indexedCache[f.OldPath])
		needDiskRead := fs.rulepackEligible || opts.needPackSources || (opts.needImpact && diskIndexed)
		handledTier2 := false
		shortCircuitOversized := false

		if diskReadAllowed && diskConfine != nil && needDiskRead {
			path2a := f.NewPath
			unsafe2a := f.UnsafeNewPath
			path2b := f.NewPath
			unsafe2b := f.UnsafeNewPath
			if f.Kind == analysis.FileRenamed {
				path2a = f.OldPath
				unsafe2a = f.UnsafeOldPath
			}

			var (
				disk2aBytes      []byte
				disk2aLines      []string
				disk2aTrailingNL bool
				disk2aOK         bool
				disk2bBytes      []byte
				disk2bLines      []string
				disk2bOK         bool
			)
			if !unsafe2a && path2a != "" {
				b, rerr := diskConfine.readRegularBoundedWithinRoot(path2a)
				if errors.Is(rerr, errOversized) && fs.rulepackEligible {
					fs.oversized = true
					fs.rulepackErrored = true
					invalidatePath(f.NewPath, true)
					shortCircuitOversized = true
				} else if rerr == nil {
					disk2aBytes = b
					disk2aLines, disk2aTrailingNL = splitDiskLines(b)
					disk2aOK = true
				}
			}
			if !shortCircuitOversized {
				if path2b == path2a {
					disk2bBytes = disk2aBytes
					disk2bLines = disk2aLines
					disk2bOK = disk2aOK
				} else if !unsafe2b && path2b != "" {
					b, rerr := diskConfine.readRegularBoundedWithinRoot(path2b)
					if errors.Is(rerr, errOversized) && fs.rulepackEligible {
						fs.oversized = true
						fs.rulepackErrored = true
						invalidatePath(f.NewPath, true)
						shortCircuitOversized = true
					} else if rerr == nil {
						disk2bBytes = b
						disk2bLines, _ = splitDiskLines(b)
						disk2bOK = true
					}
				}
			}

			if !shortCircuitOversized {
				anchoredOld := countAnchoredOld(f.Hunks)

				applyTier2a := func() error {
					fs.tier = tier2aPatchedDisk
					fs.impactMatched = f.Kind != analysis.FileRenamed || (!f.UnsafeOldPath && !f.UnsafeNewPath)
					for _, h := range f.Hunks {
						for _, sp := range h.EditedOldSpans {
							sp.FilePath = path2a
							matchSpans = append(matchSpans, sp)
						}
						fs.editedNewSpans = append(fs.editedNewSpans, h.EditedNewSpans...)
					}
					delete(verifiedPostDisk, cleanRepoRelPath(f.NewPath))
					if opts.needChangeView {
						setLineMap(f.NewPath, review.NewLineMap(f.Hunks))
					}
					if !fs.rulepackEligible && !opts.needPackSources {
						clearSource(f.NewPath)
						return nil
					}
					patched, aerr := applyTier2aBounded(disk2aLines, disk2aTrailingNL, f.Hunks, astquery.DefaultMaxFileSize)
					if errors.Is(aerr, errOversized) {
						clearSource(f.NewPath)
						fs.oversized = true
						if fs.rulepackEligible {
							fs.rulepackErrored = true
						}
						return nil
					}
					setSource(f.NewPath, patched)
					if fs.rulepackEligible {
						return pass1.add(ctx, astquery.Target{
							AbsPath:  fs.absPath,
							Language: fs.lang,
							Source:   patched,
						}, batchTargetMeta{
							fileIdx: i,
							tier:    tier2aPatchedDisk,
							relPath: f.NewPath,
							lang:    fs.lang,
						})
					}
					return nil
				}

				applyTier2b := func() error {
					fs.tier = tier2bDiskPostImg
					fs.impactMatched = f.Kind != analysis.FileRenamed || (!f.UnsafeOldPath && !f.UnsafeNewPath)
					for _, h := range f.Hunks {
						matchSpans = append(matchSpans, h.EditedNewSpans...)
					}
					clearSource(f.NewPath)
					clearLineMap(f.NewPath)
					verifiedPostDisk[cleanRepoRelPath(f.NewPath)] = true
					if fs.rulepackEligible {
						gk := analysis.GraphKey(opts.repoPrefix, f.NewPath, analysis.RepoRelativePath)
						return pass1.add(ctx, astquery.Target{
							AbsPath:  fs.absPath,
							Language: fs.lang,
							Source:   disk2bBytes,
						}, batchTargetMeta{
							fileIdx:  i,
							tier:     tier2bDiskPostImg,
							relPath:  f.NewPath,
							graphKey: gk,
							lang:     fs.lang,
						})
					}
					return nil
				}

				switch {
				case anchoredOld > 0 && disk2aOK && matchTier2a(disk2aLines, f.Hunks):
					if err := applyTier2a(); err != nil {
						return nil, err
					}
					handledTier2 = true
				case anchoredOld == 0:
					// Pure -U0 insertions only: check Tier 2b first to prevent double-insertion.
					if disk2bOK && matchTier2b(disk2bLines, f.Hunks) {
						if err := applyTier2b(); err != nil {
							return nil, err
						}
						handledTier2 = true
					} else if disk2aOK && matchTier2a(disk2aLines, f.Hunks) {
						if err := applyTier2a(); err != nil {
							return nil, err
						}
						handledTier2 = true
					}
				default:
					// anchoredOld > 0 and Tier 2a did not match: try Tier 2b.
					if disk2bOK && matchTier2b(disk2bLines, f.Hunks) {
						if err := applyTier2b(); err != nil {
							return nil, err
						}
						handledTier2 = true
					}
				}
			}
		}

		if shortCircuitOversized || handledTier2 {
			continue
		}

		// Tier 3: Off-disk or diverged file.
		invalidatePath(f.NewPath, true)
		if err := enqueueTier3File(ctx, opts, i, fs, pass1, false); err != nil {
			return nil, err
		}
	}

	// Attach confined ChangeView.ReadFile closure after Step A completes.
	if changeView != nil {
		changeView.ReadFile = func(relPath string) ([]byte, bool) {
			relPath = cleanRepoRelPath(relPath)
			if relPath == "" || relPath == "." {
				return nil, false
			}
			if touchedPaths[relPath] {
				if !verifiedPostDisk[relPath] || !diskReadAllowed || diskConfine == nil {
					return nil, false
				}
				data, rerr := diskConfine.readRegularBoundedWithinRoot(relPath)
				if rerr != nil {
					return nil, false
				}
				return data, true
			}
			if !diskReadAllowed || diskConfine == nil {
				return nil, false
			}
			data, rerr := diskConfine.readRegularBoundedWithinRoot(relPath)
			if rerr != nil {
				return nil, false
			}
			return data, true
		}
	}

	// Flush Step B Pass 1.
	if err := pass1.flush(ctx); err != nil {
		return nil, err
	}

	// Process Pass-1 parse errors across ALL tiers and queue Tier 3 Pass 2
	// in deterministic key order.
	pass2 := newReviewBatchRunner(detectorNames, detLangs, "\x00t2:", fileStates)
	parseErrKeys := make([]string, 0, len(pass1.parseErrKeys))
	for pk := range pass1.parseErrKeys {
		parseErrKeys = append(parseErrKeys, pk)
	}
	sort.Strings(parseErrKeys)
	for _, pk := range parseErrKeys {
		meta, ok := pass1.metas[pk]
		if !ok {
			continue
		}
		fs := &fileStates[meta.fileIdx]
		switch meta.tier {
		case tier1NewFile, tier2aPatchedDisk, tier2bDiskPostImg:
			fs.rulepackParseErr = true
		case tier3Start1:
			// Downgrade to partial and optionally queue Pass 2 per language.
			fs.tier = tier3Partial
			fs.rulepackParseErr = true
			if err := queueTier3Pass2(ctx, meta, fs, pass2); err != nil {
				return nil, err
			}
		case tier3Partial:
			fs.rulepackParseErr = true
			if err := queueTier3Pass2(ctx, meta, fs, pass2); err != nil {
				return nil, err
			}
		}
	}
	if err := pass2.flush(ctx); err != nil {
		return nil, err
	}
	for pk := range pass2.parseErrKeys {
		if meta, ok := pass2.metas[pk]; ok {
			fileStates[meta.fileIdx].rulepackParseErr = true
		}
	}

	// Post-process matches per tier.
	var (
		finalMatches  []astquery.Match
		tier2bMatches []collectedBatchMatch
	)
	type tier3Key struct {
		file, detector string
		line, col      int
	}
	seenTier3 := make(map[tier3Key]bool)

	processBatchMatches := func(list []collectedBatchMatch) {
		for _, cm := range list {
			meta := cm.meta
			m := cm.match
			switch meta.tier {
			case tier1NewFile:
				m.File = meta.relPath
				finalMatches = append(finalMatches, m)
			case tier2aPatchedDisk:
				endLine := m.EndLine
				if endLine < m.Line {
					endLine = m.Line
				}
				if overlapsAnySpan(fileStates[meta.fileIdx].editedNewSpans, m.Line, endLine) {
					m.File = meta.relPath
					finalMatches = append(finalMatches, m)
				}
			case tier2bDiskPostImg:
				tier2bMatches = append(tier2bMatches, cm)
			case tier3Start1, tier3Partial:
				offset := meta.newStart - 1 - meta.headerLines
				m.Line += offset
				m.EndLine += offset
				maxLine := meta.newStart + meta.newCount - 1
				if m.Line < meta.newStart || m.Line > maxLine {
					continue
				}
				if m.EndLine > maxLine {
					m.EndLine = maxLine
				}
				if m.EndLine < m.Line {
					m.EndLine = m.Line
				}
				m.File = meta.relPath
				dk := tier3Key{file: m.File, detector: m.Detector, line: m.Line, col: m.Column}
				if seenTier3[dk] {
					continue
				}
				seenTier3[dk] = true
				finalMatches = append(finalMatches, m)
			}
		}
	}
	processBatchMatches(pass1.matches)
	processBatchMatches(pass2.matches)

	if len(tier2bMatches) > 0 {
		ground := make([]astquery.Match, len(tier2bMatches))
		gkToRel := make(map[string]string, len(tier2bMatches))
		for i, cm := range tier2bMatches {
			m := cm.match
			m.File = cm.meta.graphKey
			gkToRel[cm.meta.graphKey] = cm.meta.relPath
			ground[i] = m
		}
		if graphReader != nil {
			s.enrichASTMatchesContext(ctx, ground)
			ground = review.GroundReviewMatches(graphReader, ground)
		}
		for i := range ground {
			if rel, ok := gkToRel[ground[i].File]; ok {
				ground[i].File = rel
			} else {
				ground[i].File = reviewRepoRelPath(ground[i].File, opts.repoPrefix)
			}
			finalMatches = append(finalMatches, ground[i])
		}
	}

	// Step C: Map diff spans to graph symbols and compute Impact + Checks.
	var (
		diffResult      *analysis.DiffResult
		lookedUpIndexed map[string]bool
		err             error
	)
	if opts.needImpact {
		diffResult, lookedUpIndexed, err = analysis.MapDiffSpansContext(ctx, graphReader, opts.repoPrefix, matchSpans, reportHunks, fileChanges)
		if err != nil {
			return nil, err
		}
	} else {
		diffResult, _, err = analysis.MapDiffSpansContext(ctx, nil, opts.repoPrefix, matchSpans, reportHunks, fileChanges)
		if err != nil {
			return nil, err
		}
	}

	checks := s.buildReviewChecks(opts, graphReader, repoAllowed, fileStates, lookedUpIndexed, indexedCache)

	var impact map[string]*analysis.ImpactResult
	var coverageKnown bool
	if opts.needImpact && repoAllowed {
		impact = s.reviewImpact(ctx, diffResult.ChangedSymbols)
		if len(diffResult.ChangedSymbols) > 0 {
			coverageKnown = s.coverageKnownForDiff(ctx, opts.repoPrefix, diffResult.ChangedFiles)
		}
	}

	return &preparedChangeset{
		diff:            diffResult,
		changeView:      changeView,
		rulepack:        finalMatches,
		impact:          impact,
		checks:          checks,
		coverageKnown:   coverageKnown,
		rawDiff:         opts.diffText,
		repoAllowed:     repoAllowed,
		diskReadAllowed: diskReadAllowed,
	}, nil
}

func (s *Server) buildReviewChecks(
	opts reviewChangesetOpts,
	graphReader graph.Reader,
	repoAllowed bool,
	fileStates []reviewFileState,
	lookedUpIndexed map[string]bool,
	indexedCache map[string]bool,
) *review.ReviewChecks {
	// Rulepack accounting.
	var (
		rpChecked      int
		rpSkipped      int
		hasPartialScan bool
		rpReasons      []string
		addRPReason    = func(r string) {
			for _, prev := range rpReasons {
				if prev == r {
					return
				}
			}
			rpReasons = append(rpReasons, r)
		}
	)
	for _, fs := range fileStates {
		if !fs.rulepackEligible {
			continue
		}
		if fs.oversized {
			rpSkipped++
			addRPReason("file exceeds 4 MiB scan limit")
			continue
		}
		if fs.rulepackErrored {
			rpSkipped++
			addRPReason("file could not be read or parsed")
			continue
		}
		if fs.rulepackParseErr {
			rpSkipped++
			hasPartialScan = true
			addRPReason("syntax error during AST parse")
			continue
		}
		if fs.tier == tier3Partial {
			rpSkipped++
			hasPartialScan = true
			addRPReason("scanned from partial diff hunk without full file context")
			continue
		}
		rpChecked++
	}

	var rpStatus review.CheckStatus
	switch {
	case rpChecked == 0 && rpSkipped == 0:
		rpStatus = review.CheckStatus{
			Status: review.CheckNotApplicable,
			Reason: "no review-language files changed",
		}
	case rpChecked > 0 && rpSkipped == 0:
		rpStatus = review.CheckStatus{
			Status:       review.CheckRan,
			FilesChecked: rpChecked,
		}
	case rpChecked > 0 || hasPartialScan:
		rpStatus = review.CheckStatus{
			Status:       review.CheckPartial,
			FilesChecked: rpChecked,
			FilesSkipped: rpSkipped,
			Reason:       strings.Join(rpReasons, "; "),
		}
	default:
		rpStatus = review.CheckStatus{
			Status:       review.CheckSkipped,
			FilesSkipped: rpSkipped,
			Reason:       strings.Join(rpReasons, "; "),
		}
	}

	// Impact accounting.
	if !opts.needImpact {
		return &review.ReviewChecks{
			Rulepack: rpStatus,
			Impact:   review.CheckStatus{Status: review.CheckNotApplicable, Reason: "impact not requested"},
		}
	}

	isIndexed := func(rel string, unsafe bool) bool {
		if !repoAllowed || graphReader == nil || unsafe || rel == "" {
			return false
		}
		if v, ok := lookedUpIndexed[rel]; ok {
			return v
		}
		if v, ok := indexedCache[rel]; ok {
			return v
		}
		gk := analysis.GraphKey(opts.repoPrefix, rel, analysis.RepoRelativePath)
		if n := graphReader.GetNode(gk); n != nil {
			indexedCache[rel] = true
			return true
		}
		nodes := analysis.JoinFileNodes(graphReader, opts.repoPrefix, rel, analysis.RepoRelativePath)
		has := len(nodes) > 0
		indexedCache[rel] = has
		return has
	}

	var (
		impChecked int
		impSkipped int
	)
	for _, fs := range fileStates {
		f := fs.fd
		switch {
		case f.Kind == analysis.FileAdded:
			// New files have no indexed callers in the graph yet.
			continue
		case f.Kind == analysis.FileModified && !f.Binary && len(f.Hunks) == 0:
			// Mode-only change (chmod).
			continue
		case f.Binary:
			if f.Kind == analysis.FileDeleted {
				if isIndexed(f.OldPath, f.UnsafeOldPath) {
					impChecked++
				}
				continue
			}
			indexed := isIndexed(f.NewPath, f.UnsafeNewPath)
			if f.Kind == analysis.FileRenamed {
				indexed = indexed || isIndexed(f.OldPath, f.UnsafeOldPath)
			}
			if indexed {
				impSkipped++
			}
		case f.Kind == analysis.FileDeleted:
			if isIndexed(f.OldPath, f.UnsafeOldPath) {
				impChecked++
			} else if isCodeExt(f.OldPath) {
				impSkipped++
			}
		case f.Kind == analysis.FileRenamed:
			indexed := isIndexed(f.OldPath, f.UnsafeOldPath) || isIndexed(f.NewPath, f.UnsafeNewPath)
			if fs.impactMatched && indexed {
				impChecked++
			} else if indexed || isCodeExt(f.OldPath) || isCodeExt(f.NewPath) {
				impSkipped++
			}
		default: // FileModified with len(f.Hunks) > 0
			indexed := isIndexed(f.NewPath, f.UnsafeNewPath)
			if fs.impactMatched && indexed {
				impChecked++
			} else if indexed || isCodeExt(f.NewPath) {
				impSkipped++
			}
		}
	}

	var impStatus review.CheckStatus
	switch {
	case impChecked == 0 && impSkipped == 0:
		impStatus = review.CheckStatus{
			Status: review.CheckNotApplicable,
			Reason: "no indexed code files modified",
		}
	case impChecked > 0 && impSkipped == 0:
		impStatus = review.CheckStatus{
			Status:       review.CheckRan,
			FilesChecked: impChecked,
		}
	case impChecked > 0 && impSkipped > 0:
		impStatus = review.CheckStatus{
			Status:       review.CheckPartial,
			FilesChecked: impChecked,
			FilesSkipped: impSkipped,
			Reason:       fmt.Sprintf("%d of %d changed code file(s) not matched to indexed graph", impSkipped, impChecked+impSkipped),
		}
	default:
		reason := "changed code files not matched to indexed graph"
		if !repoAllowed {
			reason = "repository outside active workspace scope"
		}
		impStatus = review.CheckStatus{
			Status:       review.CheckSkipped,
			FilesSkipped: impSkipped,
			Reason:       reason,
		}
	}

	return &review.ReviewChecks{
		Rulepack: rpStatus,
		Impact:   impStatus,
	}
}

// --- Tier 1 / Tier 2 / Tier 3 reconstruction helpers ---

func splitDiskLines(data []byte) (lines []string, trailingNL bool) {
	if len(data) == 0 {
		return nil, false
	}
	s := string(data)
	if strings.Contains(s, "\r\n") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	if strings.HasSuffix(s, "\n") {
		trailingNL = true
		s = s[:len(s)-1]
	}
	if s == "" && !trailingNL {
		return nil, false
	}
	return strings.Split(s, "\n"), trailingNL
}

func countAnchoredOld(hunks []analysis.UnifiedHunk) int {
	n := 0
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Kind == ' ' || l.Kind == '-' {
				n++
			}
		}
	}
	return n
}

func matchTier2a(diskLines []string, hunks []analysis.UnifiedHunk) bool {
	cursor := 0
	for _, h := range hunks {
		if h.OldCount == 0 {
			startIdx := h.OldStart
			if startIdx < cursor || startIdx > len(diskLines) {
				return false
			}
			for _, l := range h.Lines {
				if l.Kind == ' ' || l.Kind == '-' {
					return false
				}
			}
			cursor = startIdx
			continue
		}
		startIdx := h.OldStart - 1
		if startIdx < cursor || startIdx < 0 || startIdx > len(diskLines) {
			return false
		}
		pos := startIdx
		for _, l := range h.Lines {
			if l.Kind == ' ' || l.Kind == '-' {
				if pos >= len(diskLines) || diskLines[pos] != l.Text {
					return false
				}
				pos++
			}
		}
		if pos > len(diskLines) {
			return false
		}
		cursor = pos
	}
	return true
}

func matchTier2b(diskLines []string, hunks []analysis.UnifiedHunk) bool {
	anchoredNew := 0
	cursor := 0
	for _, h := range hunks {
		if h.NewCount == 0 {
			startIdx := h.NewStart
			if startIdx < cursor || startIdx > len(diskLines) {
				return false
			}
			for _, l := range h.Lines {
				if l.Kind == ' ' || l.Kind == '+' {
					return false
				}
			}
			cursor = startIdx
			continue
		}
		startIdx := h.NewStart - 1
		if startIdx < cursor || startIdx < 0 || startIdx > len(diskLines) {
			return false
		}
		pos := startIdx
		for _, l := range h.Lines {
			if l.Kind == ' ' || l.Kind == '+' {
				anchoredNew++
				if pos >= len(diskLines) || diskLines[pos] != l.Text {
					return false
				}
				pos++
			}
		}
		if pos > len(diskLines) {
			return false
		}
		cursor = pos
	}
	return anchoredNew > 0
}

func assembleAddedFileBounded(h analysis.UnifiedHunk, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	wroteAny := false
	for _, l := range h.Lines {
		if l.Kind != '+' && l.Kind != ' ' {
			continue
		}
		extra := len(l.Text)
		if wroteAny {
			extra++
		}
		if buf.Len()+extra > maxBytes {
			return nil, errOversized
		}
		if wroteAny {
			buf.WriteByte('\n')
		}
		buf.WriteString(l.Text)
		wroteAny = true
	}
	if wroteAny && !h.NewNoNewline {
		if buf.Len()+1 > maxBytes {
			return nil, errOversized
		}
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return []byte{}, nil
	}
	return buf.Bytes(), nil
}

func applyTier2aBounded(diskLines []string, diskTrailingNL bool, hunks []analysis.UnifiedHunk, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	wroteAny := false
	emitLine := func(s string) error {
		extra := len(s)
		if wroteAny {
			extra++
		}
		if buf.Len()+extra > maxBytes {
			return errOversized
		}
		if wroteAny {
			buf.WriteByte('\n')
		}
		buf.WriteString(s)
		wroteAny = true
		return nil
	}

	cursor := 0
	outTrailingNL := diskTrailingNL
	for _, h := range hunks {
		startIdx := h.OldStart
		if h.OldCount > 0 {
			startIdx = h.OldStart - 1
		}
		if startIdx < cursor || startIdx > len(diskLines) {
			return nil, fmt.Errorf("non-monotonic hunk bounds")
		}
		for _, dl := range diskLines[cursor:startIdx] {
			if err := emitLine(dl); err != nil {
				return nil, err
			}
		}
		oldConsumed := 0
		wroteHunkNew := false
		for _, l := range h.Lines {
			switch l.Kind {
			case ' ':
				oldConsumed++
				if err := emitLine(l.Text); err != nil {
					return nil, err
				}
				wroteHunkNew = true
			case '+':
				if err := emitLine(l.Text); err != nil {
					return nil, err
				}
				wroteHunkNew = true
			case '-':
				oldConsumed++
			}
		}
		cursor = startIdx + oldConsumed
		if cursor == len(diskLines) {
			if h.NewNoNewline {
				outTrailingNL = false
			} else if wroteHunkNew {
				outTrailingNL = true
			}
		}
	}
	for _, dl := range diskLines[cursor:] {
		if err := emitLine(dl); err != nil {
			return nil, err
		}
	}
	if wroteAny && outTrailingNL {
		if buf.Len()+1 > maxBytes {
			return nil, errOversized
		}
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return []byte{}, nil
	}
	return buf.Bytes(), nil
}

func extractHunkNewSideBounded(h analysis.UnifiedHunk, maxBytes int) (text string, newCount int, err error) {
	var b strings.Builder
	for _, l := range h.Lines {
		if l.Kind != '+' && l.Kind != ' ' {
			continue
		}
		extra := len(l.Text) + 1
		if b.Len()+extra > maxBytes {
			return "", 0, errOversized
		}
		b.WriteString(l.Text)
		b.WriteByte('\n')
		newCount++
	}
	return b.String(), newCount, nil
}

func enqueueTier3File(ctx context.Context, _ reviewChangesetOpts, fileIdx int, fs *reviewFileState, pass1 *reviewBatchRunner, forcePartial bool) error {
	f := fs.fd
	if !fs.rulepackEligible {
		return nil
	}

	// Single contiguous hunk starting at line 1 (unless forced partial, e.g.,
	// non-standard FileAdded).
	if !forcePartial && len(f.Hunks) == 1 && f.Hunks[0].NewStart == 1 {
		rawHunk, newCount, err := extractHunkNewSideBounded(f.Hunks[0], astquery.DefaultMaxFileSize)
		if errors.Is(err, errOversized) {
			fs.oversized = true
			fs.rulepackErrored = true
			return nil
		}
		if newCount == 0 {
			// Guard newCount == 0 (pure deletion): never underflow EndLine or
			// invoke astquery on an empty hunk.
			fs.tier = tier3Partial
			return nil
		}
		fs.tier = tier3Start1
		p2Kind := pass2None
		switch fs.lang {
		case "go":
			switch firstGoToken(rawHunk) {
			case "package":
				p2Kind = pass2None
			case "func", "type", "var", "const", "import":
				p2Kind = pass2GoDeclWrap
			default:
				p2Kind = pass2GoFuncWrap
			}
		case "python":
			if _, stripped := dedentPython(rawHunk); stripped > 0 {
				p2Kind = pass2PyDedent
			}
		}
		return pass1.add(ctx, astquery.Target{
			AbsPath:  fs.absPath,
			Language: fs.lang,
			Source:   []byte(rawHunk),
		}, batchTargetMeta{
			fileIdx:     fileIdx,
			tier:        tier3Start1,
			relPath:     f.NewPath,
			hunkIdx:     0,
			headerLines: 0,
			newStart:    1,
			newCount:    newCount,
			lang:        fs.lang,
			rawHunk:     rawHunk,
			pass2Kind:   p2Kind,
		})
	}

	// Mid-file (NewStart > 1), multi-hunk, or non-standard FileAdded: always
	// mark tier3Partial so 0 findings never return APPROVE.
	fs.tier = tier3Partial
	for hi, h := range f.Hunks {
		rawHunk, newCount, err := extractHunkNewSideBounded(h, astquery.DefaultMaxFileSize)
		if errors.Is(err, errOversized) {
			fs.oversized = true
			fs.rulepackErrored = true
			return nil
		}
		if newCount == 0 {
			continue
		}

		var (
			srcText     string
			headerLines int
			p2Kind      tier3Pass2Kind
		)
		switch fs.lang {
		case "python":
			// Always dedent common leading whitespace up front before Pass 1.
			srcText, _ = dedentPython(rawHunk)
			headerLines = 0
		case "go":
			switch firstGoToken(rawHunk) {
			case "package":
				srcText = rawHunk
				headerLines = 0
			case "func", "type", "var", "const", "import":
				srcText = "package _\n" + rawHunk
				headerLines = 1
				p2Kind = pass2GoFuncWrap
			default:
				srcText = "package _\nfunc _() {\n" + rawHunk + "\n}\n"
				headerLines = 2
				if strings.Contains(rawHunk, "\nfunc ") {
					p2Kind = pass2GoDeclWrap
				}
			}
		default:
			srcText = rawHunk
			headerLines = 0
		}

		if len(srcText) > astquery.DefaultMaxFileSize {
			fs.oversized = true
			fs.rulepackErrored = true
			return nil
		}
		meta := batchTargetMeta{
			fileIdx:     fileIdx,
			tier:        tier3Partial,
			relPath:     f.NewPath,
			hunkIdx:     hi,
			headerLines: headerLines,
			newStart:    h.NewStart,
			newCount:    newCount,
			lang:        fs.lang,
			pass2Kind:   p2Kind,
		}
		if p2Kind != pass2None {
			meta.rawHunk = rawHunk
		}
		if err := pass1.add(ctx, astquery.Target{
			AbsPath:  fs.absPath,
			Language: fs.lang,
			Source:   []byte(srcText),
		}, meta); err != nil {
			return err
		}
	}
	return nil
}

func queueTier3Pass2(ctx context.Context, meta batchTargetMeta, fs *reviewFileState, pass2 *reviewBatchRunner) error {
	if meta.pass2Kind == pass2None || meta.rawHunk == "" {
		return nil
	}
	var (
		srcText     string
		headerLines int
	)
	switch meta.pass2Kind {
	case pass2GoDeclWrap:
		srcText = "package _\n" + meta.rawHunk
		headerLines = 1
	case pass2GoFuncWrap:
		srcText = "package _\nfunc _() {\n" + meta.rawHunk + "\n}\n"
		headerLines = 2
	case pass2PyDedent:
		var stripped int
		srcText, stripped = dedentPython(meta.rawHunk)
		if stripped == 0 {
			return nil
		}
		headerLines = 0
	default:
		return nil
	}
	if len(srcText) > astquery.DefaultMaxFileSize {
		fs.oversized = true
		fs.rulepackErrored = true
		return nil
	}
	return pass2.add(ctx, astquery.Target{
		AbsPath:  fs.absPath,
		Language: fs.lang,
		Source:   []byte(srcText),
	}, batchTargetMeta{
		fileIdx:     meta.fileIdx,
		tier:        tier3Partial,
		relPath:     meta.relPath,
		hunkIdx:     meta.hunkIdx,
		headerLines: headerLines,
		newStart:    meta.newStart,
		newCount:    meta.newCount,
		lang:        meta.lang,
	})
}

func overlapsAnySpan(spans []analysis.MatchSpan, start, end int) bool {
	for _, sp := range spans {
		if sp.Overlaps(start, end) {
			return true
		}
	}
	return false
}

// firstGoToken returns the first identifier/keyword token in s after skipping
// whitespace, // line comments, and /* ... */ block comments.
func firstGoToken(s string) string {
	i := 0
	n := len(s)
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '/' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			end := strings.Index(s[i:], "*/")
			if end < 0 {
				return ""
			}
			i += end + 2
			continue
		}
		break
	}
	start := i
	for i < n {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			i++
			continue
		}
		break
	}
	return s[start:i]
}

// dedentPython strips the exact common leading whitespace prefix across all
// non-blank lines of s, returning the dedented text and bytes stripped per line.
func dedentPython(s string) (string, int) {
	lines := strings.Split(s, "\n")
	prefix := ""
	havePrefix := false
	for _, l := range lines {
		trimmed := strings.TrimLeft(l, " \t")
		if trimmed == "" {
			continue
		}
		ws := l[:len(l)-len(trimmed)]
		if !havePrefix {
			prefix = ws
			havePrefix = true
			continue
		}
		n := min(len(prefix), len(ws))
		k := 0
		for k < n && prefix[k] == ws[k] {
			k++
		}
		prefix = prefix[:k]
		if prefix == "" {
			return s, 0
		}
	}
	if !havePrefix || len(prefix) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		if strings.HasPrefix(l, prefix) {
			b.WriteString(l[len(prefix):])
		} else {
			b.WriteString(strings.TrimLeft(l, " \t"))
		}
	}
	return b.String(), len(prefix)
}

// reviewTargetsForChangedFiles resolves O(len(changedFiles)) astquery.Targets
// via 1-row PK GetNode lookup (falling back to GetFileNodes on PK miss),
// preserving .tsx dual-grammar targets, allowedRepos, prefix-shadow safety, and
// FIFO-safe confinement.
func (s *Server) reviewTargetsForChangedFiles(
	ctx context.Context,
	changedFiles []string,
	domain analysis.PathDomain,
	repoPrefix string,
	allowedRepos map[string]bool,
) []astquery.Target {
	if s.graph == nil {
		return nil
	}
	changed := reviewChangedGraphPaths(changedFiles, domain, repoPrefix)
	if len(changed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(changed))
	for k := range changed {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	symlinkGuard := s.symlinkGuardForRequest(ctx)
	confines := make(map[string]*reviewDiskConfine)
	confineForRoot := func(root string) func(string) error {
		conf := confines[root]
		if conf == nil {
			conf = newReviewDiskConfineWithGuard(root, symlinkGuard)
			confines[root] = conf
		}
		return conf.targetConfine
	}

	out := make([]astquery.Target, 0, len(keys))
	for _, gk := range keys {
		var fileNode *graph.Node
		if n := s.graph.GetNode(gk); n != nil && n.Kind == graph.KindFile {
			fileNode = n
		} else {
			for _, cn := range s.graph.GetFileNodes(gk) {
				if cn != nil && cn.Kind == graph.KindFile {
					fileNode = cn
					break
				}
			}
		}
		if fileNode == nil {
			continue
		}
		if allowedRepos != nil && fileNode.RepoPrefix != "" && !allowedRepos[fileNode.RepoPrefix] {
			continue
		}
		abs, err := s.resolveNodePath(ctx, fileNode)
		if err != nil {
			continue
		}
		root := ""
		if fileNode.RepoPrefix != "" && s.multiIndexer != nil {
			if r, ok := s.multiIndexer.RepoRoot(fileNode.RepoPrefix); ok {
				root = r
			}
		} else if s.indexer != nil {
			root = s.indexer.RootPath()
		}
		if vr := requestViewPathRoot(ctx); vr.serves(fileNode.RepoPrefix) && !requestReadsCommittedTree(ctx) {
			root = vr.root
		}
		confine := confineForRoot(root)
		lang := strings.ToLower(fileNode.Language)
		out = append(out, astquery.Target{
			AbsPath:   abs,
			GraphPath: fileNode.FilePath,
			Language:  lang,
			Confine:   confine,
		})
		if lang == "typescript" && strings.HasSuffix(strings.ToLower(fileNode.FilePath), ".tsx") {
			out = append(out, astquery.Target{
				AbsPath:   abs,
				GraphPath: fileNode.FilePath,
				Language:  "tsx",
				Confine:   confine,
			})
		}
	}
	return out
}
