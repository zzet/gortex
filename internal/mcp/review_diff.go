package mcp

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/secretredact"
)

// Package-level ceilings (vars rather than consts so unit tests can exercise
// multi-batch chunk flushing without allocating 32 MiB fixtures).
var (
	reviewBatchCapBytes            = 32 * 1024 * 1024
	reviewSourcesRetentionCapBytes = 32 * 1024 * 1024
	// reviewDetectorMatchLimit is the per-detector retained-match cap for one
	// RunBundle batch. A detector that exceeds it reports Truncated.
	reviewDetectorMatchLimit = 5000
)

// Test observers, nil in production. reviewDiskReadHook sees each file a
// review reads from disk; reviewBatchFlushedHook runs after a rulepack batch
// has dropped its references to the sources it scanned.
var (
	reviewDiskReadHook     func(rel string, data []byte)
	reviewBatchFlushedHook func()
)

// errOversized marks a file or reconstructed buffer exceeding
// astquery.DefaultMaxFileSize (4 MiB). When hit on a rulepack-eligible file,
// Step A short-circuits directly into FilesSkipped and never falls through to
// Tier 3 single-hunk reconstruction.
var errOversized = errors.New("file exceeds maximum AST scan size")

// parseDiffArg extracts the optional `diff` tool argument, preserving raw
// trailing whitespace/blank lines. An absent, null or blank diff is not a
// supplied diff: the caller reviews the on-disk changeset, as before the
// argument was parsed strictly. Non-string values return a tool error.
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
	if strings.TrimSpace(s) == "" {
		return "", false, nil
	}
	return s, true, nil
}

// reviewAccessPolicy resolves repository-access and disk-read permissions once
// per review request. Under MultiIndexer every indexed node has a non-empty
// RepoPrefix, so an unresolved empty repoPrefix cannot query the graph or read
// disk; on a standalone single-repo server (s.multiIndexer == nil) an empty
// repoPrefix remains permitted even when callers pass repo: "." or a path.
func (s *Server) reviewAccessPolicy(ctx context.Context, req mcp.CallToolRequest, repoRoot, repoPrefix string) (allowedRepos map[string]bool, repoAllowed, diskReadAllowed bool, err error) {
	allowedRepos, _, err = s.resolveRepoFilter(ctx, req)
	if err != nil {
		return nil, false, false, err
	}
	repoAllowed = (s.multiIndexer != nil && repoPrefix != "" && (allowedRepos == nil || allowedRepos[repoPrefix])) ||
		(s.multiIndexer == nil && (repoPrefix == "" || allowedRepos == nil || allowedRepos[repoPrefix]))
	diskReadAllowed = repoRoot != "" && !requestReadsCommittedTree(ctx) && repoAllowed
	return allowedRepos, repoAllowed, diskReadAllowed, nil
}

// reviewDiskConfine is one repository root held open as an *os.Root. Every
// read resolves through that descriptor, so no path component or link can
// leave the root between a confinement check and the open: there is no
// separate pathname check to race.
type reviewDiskConfine struct {
	root      *os.Root
	closeOnce sync.Once
	closeErr  error
}

// normalizeReviewRoot makes a local repository root absolute so the symlink
// guard compares it against the indexed roots and later CWD changes cannot
// move it. Network and device paths are left as they are for the guard to
// refuse before anything touches the filesystem.
func normalizeReviewRoot(repoRoot string) (string, error) {
	if repoRoot == "" {
		return "", fmt.Errorf("%w: no repository root", errPathEscape)
	}
	if pathguard.IsNetworkOrDevicePath(repoRoot) || filepath.IsAbs(repoRoot) {
		return filepath.Clean(repoRoot), nil
	}
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// reviewRootAuthority authorizes a review root. Given the caller's absolute
// spelling it returns the trusted directory the root must be opened beneath
// (an indexed repository or routed checkout root) and the resolved location
// it authorized inside that directory. It must refuse a network or device
// path before resolving it.
type reviewRootAuthority func(requested string) (trusted, canonical string, err error)

// errReviewRootIdentityMismatch: the directory opened beneath the trusted
// root is not the directory the caller named.
var errReviewRootIdentityMismatch = fmt.Errorf("%w: review root identity changed between authorization and open", errPhysicalFileMoved)

// unconfinedReviewRootAuthority binds a root only to itself. It is for
// callers with no repository boundary to enforce.
func unconfinedReviewRootAuthority(requested string) (string, string, error) {
	canonical, err := pathguard.EvalLinks(requested)
	if err != nil {
		return "", "", err
	}
	return canonical, canonical, nil
}

// reviewRootAuthorityForRequest authorizes review roots against the indexed
// repository roots, exactly as the file-read guard does, and names the root
// that admitted each one as its trust anchor.
func (s *Server) reviewRootAuthorityForRequest(ctx context.Context) reviewRootAuthority {
	roots, known := s.guardRepoRootSet(ctx)
	return func(requested string) (string, string, error) {
		if err := refuseUnrootedNetworkPath(roots, known, requested); err != nil {
			return "", "", err
		}
		canonical, err := pathguard.EvalLinks(requested)
		if err != nil {
			return "", "", err
		}
		canonical = filepath.Clean(canonical)
		if err := s.guardResolvedPathWithinRoots(ctx, roots, known, requested, canonical); err != nil {
			return "", "", err
		}
		trusted := ""
		for _, root := range roots {
			if pathContainedIn(canonical, root) && len(root) > len(trusted) {
				trusted = root
			}
		}
		if trusted != "" {
			return trusted, canonical, nil
		}
		if checkout, routed, err := s.routedCheckoutForPath(ctx, canonical); err == nil && routed {
			root := filepath.Clean(checkout.RootPath)
			if real, err := pathguard.EvalLinks(root); err == nil {
				root = filepath.Clean(real)
			}
			if pathContainedIn(canonical, root) {
				return root, canonical, nil
			}
		}
		if !known {
			// The guard admitted it with nothing tracked (the operator
			// channel, or a server with no repository registry): there is
			// no boundary to bind to.
			return canonical, canonical, nil
		}
		return "", "", fmt.Errorf("%w: %q has no trusted repository root", errPathEscape, requested)
	}
}

// openReviewDiskConfine authorizes repoRoot, opens the trusted root that
// admitted it, and opens the review root through that descriptor, so the
// directory reads go through is confined to the trusted root by the open
// itself rather than by an earlier pathname check. The opened directory must
// be the one repoRoot names, or the open is refused. A nil authority binds
// the root only to itself. The caller must Close the result.
func openReviewDiskConfine(repoRoot string, authority reviewRootAuthority) (*reviewDiskConfine, error) {
	absRoot, err := normalizeReviewRoot(repoRoot)
	if err != nil {
		return nil, err
	}
	if authority == nil {
		authority = unconfinedReviewRootAuthority
	}
	trusted, canonical, err := authority(absRoot)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(trusted, canonical)
	if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
		return nil, fmt.Errorf("%w: %q is outside its trusted root", errPathEscape, absRoot)
	}
	anchor, err := openVerifiedRootDir(trusted)
	if err != nil {
		return nil, err
	}
	defer anchor.Close()
	handle, err := anchor.OpenRoot(rel)
	if err != nil {
		return nil, err
	}
	opened, err := handle.Stat(".")
	if err == nil {
		var requested os.FileInfo
		requested, err = os.Stat(absRoot)
		if err == nil && (!requested.IsDir() || !os.SameFile(opened, requested)) {
			err = errReviewRootIdentityMismatch
		}
	}
	if err != nil {
		_ = handle.Close()
		return nil, err
	}
	return &reviewDiskConfine{root: handle}, nil
}

// openVerifiedRootDir opens dir as an *os.Root and checks the descriptor is
// the directory the path named when it was stat'ed.
func openVerifiedRootDir(dir string) (*os.Root, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	// SameFile(info, info) loads the lazy Windows file ID now, before the
	// open, so the identity compared below is the one that was checked.
	if !info.IsDir() || !os.SameFile(info, info) {
		return nil, fmt.Errorf("%w: %s is not a directory", errPathEscape, dir)
	}
	handle, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if opened, err := handle.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = handle.Close()
		if err == nil {
			err = errPhysicalFileMoved
		}
		return nil, err
	}
	return handle, nil
}

// Close releases the root descriptor. It is safe to call more than once.
func (c *reviewDiskConfine) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.root != nil {
			c.closeErr = c.root.Close()
		}
	})
	return c.closeErr
}

// readRegularBoundedWithinRoot opens rel through the root descriptor, refuses
// non-regular files (FIFOs, sockets, devices, directories) without blocking,
// enforces astquery.DefaultMaxFileSize (returning errOversized when exceeded),
// and reads from that same descriptor. A 0-byte regular file yields a non-nil
// []byte{}.
func (c *reviewDiskConfine) readRegularBoundedWithinRoot(rel string) ([]byte, error) {
	return c.readRegularWithinLimit(rel, astquery.DefaultMaxFileSize)
}

// Check the open descriptor before allocating, then limit the read too in
// case the file grows between Stat and Read.
func (c *reviewDiskConfine) readRegularWithinLimit(rel string, limit int64) ([]byte, error) {
	if c == nil || c.root == nil {
		return nil, fmt.Errorf("%w: no repository root", errPathEscape)
	}
	rel = cleanRepoRelPath(rel)
	if rel == "" || rel == "." {
		return nil, fmt.Errorf("invalid relative path")
	}
	relOS := filepath.FromSlash(rel)
	if !filepath.IsLocal(relOS) {
		return nil, fmt.Errorf("%w: %q", errPathEscape, rel)
	}
	f, err := openRootPhysicalEvidenceFile(c.root, relOS)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s (%s)", errNotRegularFile, rel, st.Mode().Type())
	}
	if st.Size() > limit {
		return nil, errOversized
	}
	var buf bytes.Buffer
	if sz := st.Size(); sz > 0 {
		buf.Grow(int(sz) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(io.LimitReader(f, limit+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > limit {
		return nil, errOversized
	}
	data := buf.Bytes()
	if data == nil {
		data = []byte{}
	}
	if reviewDiskReadHook != nil {
		reviewDiskReadHook(rel, data)
	}
	return data, nil
}

// readRegularBoundedOneShot opens repoRoot, reads rel through it and closes it
// again. ChangeView.ReadFile callbacks outlive the request's prepare step, so
// they use this rather than hold a descriptor nobody would close.
func readRegularBoundedOneShot(repoRoot, rel string, authority reviewRootAuthority) ([]byte, error) {
	conf, err := openReviewDiskConfine(repoRoot, authority)
	if err != nil {
		return nil, err
	}
	defer conf.Close()
	return conf.readRegularBoundedWithinRoot(rel)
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
	// rulepackTruncated: a detector that scanned this file hit
	// reviewDetectorMatchLimit, so its retained matches may omit some.
	rulepackTruncated bool
	// impactVersionUnknown: the graph's recorded content for this file is
	// not the disk version the hunks were matched against (or could not be
	// read), so its symbol coordinates were not used.
	impactVersionUnknown bool
	editedNewSpans       []analysis.MatchSpan
}

// reviewVersionedSpans is one Tier 2 file's edited spans plus the identity of
// the disk bytes the hunks were matched against. The spans are joined to
// graph symbols only when the graph records that same content.
type reviewVersionedSpans struct {
	fileIdx   int
	graphPath string
	hash      string // hex BLAKE3, the indexer's FileMetaRow.ContentHash form
	size      int
	spans     []analysis.MatchSpan
}

func newReviewVersionedSpans(fileIdx int, repoPrefix, relPath string, content []byte, spans []analysis.MatchSpan) reviewVersionedSpans {
	sum := blake3.Sum256(content)
	return reviewVersionedSpans{
		fileIdx:   fileIdx,
		graphPath: analysis.GraphKey(repoPrefix, relPath, analysis.RepoRelativePath),
		hash:      hex.EncodeToString(sum[:]),
		size:      len(content),
		spans:     spans,
	}
}

// readReviewIndexedVersions reads the graph's recorded content identity for
// each file. Any failure, including a reader that cannot report file
// metadata, returns ok=false so every file is treated as unverified.
func readReviewIndexedVersions(ctx context.Context, reader graph.Reader, repoPrefix string, files []reviewVersionedSpans) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	if len(files) == 0 {
		return nil, true
	}
	keys := make([]graph.ConstantFileKey, 0, len(files))
	for _, v := range files {
		keys = append(keys, graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: v.graphPath})
	}
	return readSelectedReviewFileVersions(ctx, reader, keys)
}

// Only file metadata is needed here. A contract adjacency filter must not
// hide the selected view's file proof, or fall back to another generation.
func readSelectedReviewFileVersions(ctx context.Context, reader graph.Reader, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	if wrapped, ok := reader.(interface {
		readReviewFileVersions(context.Context, []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool)
	}); ok {
		return wrapped.readReviewFileVersions(ctx, keys)
	}
	checked, ok := reader.(graph.ConstantValueProjectionReader)
	if !ok {
		return nil, false
	}
	proof, err := checked.ReadConstantValueProjectionContext(ctx, nil, keys)
	if err != nil {
		return nil, false
	}
	return proof.Files, true
}

func reviewIndexedVersionMatches(rows map[graph.ConstantFileKey]graph.FileMetaRow, repoPrefix string, v reviewVersionedSpans) bool {
	row, ok := rows[graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: v.graphPath}]
	return ok && row.ContentHash != "" && row.ContentHash == v.hash && row.Size == v.size
}

// mapReviewVersionedSpans joins diff spans to graph symbols. spans are joined
// as given; each versioned file's spans are joined only if the graph records
// the disk bytes its hunks matched, read both before and after the join. A
// file that fails either read gives no symbols and is marked
// impactVersionUnknown, which leaves impact partial.
func mapReviewVersionedSpans(
	ctx context.Context,
	reader graph.Reader,
	repoPrefix string,
	spans []analysis.MatchSpan,
	versioned []reviewVersionedSpans,
	fileStates []reviewFileState,
	reportHunks []analysis.DiffHunk,
	fileChanges []analysis.FileChange,
) (*analysis.DiffResult, map[string]bool, error) {
	versionUnknown := func(v reviewVersionedSpans) {
		fileStates[v.fileIdx].impactMatched = false
		fileStates[v.fileIdx].impactVersionUnknown = true
	}
	before, readOK := readReviewIndexedVersions(ctx, reader, repoPrefix, versioned)
	var joined []reviewVersionedSpans
	for _, v := range versioned {
		if readOK && reviewIndexedVersionMatches(before, repoPrefix, v) {
			spans = append(spans, v.spans...)
			joined = append(joined, v)
		} else {
			versionUnknown(v)
		}
	}
	diffResult, lookedUpIndexed, err := analysis.MapDiffSpansContext(ctx, reader, repoPrefix, spans, reportHunks, fileChanges)
	if err != nil || len(joined) == 0 {
		return diffResult, lookedUpIndexed, err
	}
	after, afterOK := readReviewIndexedVersions(ctx, reader, repoPrefix, joined)
	drop := make(map[string]bool)
	for _, v := range joined {
		if !afterOK || !reviewIndexedVersionMatches(after, repoPrefix, v) {
			versionUnknown(v)
			drop[v.graphPath] = true
		}
	}
	if len(drop) > 0 {
		kept := diffResult.ChangedSymbols[:0]
		for _, cs := range diffResult.ChangedSymbols {
			if !drop[cs.FilePath] {
				kept = append(kept, cs)
			}
		}
		diffResult.ChangedSymbols = kept
	}
	return diffResult, lookedUpIndexed, nil
}

// reviewOnDiskImpactVersion returns a changed file's post-image spans with
// the identity of data, if data is the diff's post-image. Only the hash, size
// and spans are kept, so data can be released.
func reviewOnDiskImpactVersion(fileIdx int, repoPrefix string, f analysis.UnifiedFileDiff, data []byte) (reviewVersionedSpans, bool) {
	if lines, _ := splitDiskLines(data); !matchTier2b(lines, f.Hunks) {
		return reviewVersionedSpans{}, false
	}
	var spans []analysis.MatchSpan
	for _, h := range f.Hunks {
		spans = append(spans, h.EditedNewSpans...)
	}
	return newReviewVersionedSpans(fileIdx, repoPrefix, f.NewPath, data, spans), true
}

// errReviewSourceChanged marks a reread of a path whose bytes differ from an
// earlier read in the same review.
var errReviewSourceChanged = errors.New("review source changed between reads")

type collectedBatchMatch struct {
	meta  batchTargetMeta
	match astquery.Match
}

type reviewBatchRunner struct {
	server       *Server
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

func newReviewBatchRunner(s *Server, detectors []string, detLangs map[string]map[string]bool, keyPrefix string, fileStates []reviewFileState) *reviewBatchRunner {
	return &reviewBatchRunner{
		server:       s,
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
	target.RelPath = meta.relPath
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
		Limit:        reviewDetectorMatchLimit,
		ExcludeTests: true,
	})
	r.withholdMatchText(batchTargets, bundleResults)
	// Immediately release Target.Source references so GC reclaims memory before
	// the next chunked batch.
	batchKeys := make([]string, len(batchTargets))
	for i := range batchTargets {
		batchKeys[i] = batchTargets[i].GraphPath
		batchTargets[i].Source = nil
	}
	r.targets = r.targets[:0]
	r.batchBytes = 0
	if reviewBatchFlushedHook != nil {
		reviewBatchFlushedHook()
	}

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
		if dr.Result.Truncated {
			// The retention cap dropped matches, and which files lost them is
			// not reported. Edited-span filtering runs after the cap, so any
			// file this detector scanned may be missing an in-edit finding.
			langs := r.detLangs[dr.Detector]
			for _, k := range batchKeys {
				meta := r.metas[k]
				if (len(langs) == 0 || langs[meta.lang]) && meta.fileIdx >= 0 && meta.fileIdx < len(r.fileStates) {
					r.fileStates[meta.fileIdx].rulepackTruncated = true
				}
			}
		}
		for _, m := range dr.Result.Matches {
			if meta, ok := r.metas[m.File]; ok {
				r.matches = append(r.matches, collectedBatchMatch{meta: meta, match: m})
			}
		}
	}
	return nil
}

// withholdMatchText withholds the text of a match, which becomes the message of
// a finding, when it overlaps a line read_file changes. The text can be cut, so
// the lines of the file decide.
func (r *reviewBatchRunner) withholdMatchText(targets []astquery.Target, results []astquery.DetectorResult) {
	sources := make(map[string]astquery.Target, len(targets))
	for _, t := range targets {
		sources[t.GraphPath] = t
	}
	redactions := map[string]fileRedaction{}
	for _, dr := range results {
		if dr.Err != nil {
			continue
		}
		for i := range dr.Result.Matches {
			m := &dr.Result.Matches[i]
			fr, ok := redactions[m.File]
			if !ok {
				t := sources[m.File]
				fr = r.server.computeFileRedaction(t.Language, t.RelPath, t.Source)
				redactions[m.File] = fr
			}
			if redactedASTSpan(fr, fr.sourceHash, m.Line, m.EndLine) {
				m.Text = secretredact.Placeholder
			}
		}
	}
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
	var prep *preparedChangeset
	diffRoot := opts.repoRoot
	if opts.diffProvided {
		diffRoot = ""
		prep, err = s.preparePastedDiffChangeset(ctx, opts, repoAllowed, diskReadAllowed)
	} else {
		prep, err = s.prepareOnDiskChangeset(ctx, opts, repoAllowed, diskReadAllowed)
	}
	if err == nil && prep.changeView != nil {
		prep.changeView.PackView = s.packViewFor(ctx, diffRoot, prep.rawDiff, prep.changeView)
	}
	return prep, err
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
	rootAuthority := s.reviewRootAuthorityForRequest(ctx)
	absRoot, err := normalizeReviewRoot(opts.repoRoot)
	if err != nil {
		return nil, err
	}
	diskConfine, err := openReviewDiskConfine(absRoot, rootAuthority)
	if err != nil {
		return nil, err
	}
	defer diskConfine.Close()

	reportHunks, fileChanges := analysis.ReportHunksAndChanges(parsed)

	// Each changed file is read once and assessed while its bytes are in
	// hand. Only its version proof outlives that step: readDigests for the
	// ChangeView reread, and a hash and size for the impact join. The bytes
	// themselves are dropped, or held by the rulepack batch until its next
	// flush, so preparation holds at most one batch plus one file.
	readDigests := make(map[string][32]byte)
	readDisk := func(rel string) ([]byte, error) {
		rel = cleanRepoRelPath(rel)
		data, rerr := diskConfine.readRegularBoundedWithinRoot(rel)
		if rerr != nil {
			return nil, rerr
		}
		sum := blake3.Sum256(data)
		if want, seen := readDigests[rel]; seen && sum != want {
			// A second entry for the same path read different bytes.
			return nil, errReviewSourceChanged
		}
		readDigests[rel] = sum
		return data, nil
	}

	var changeView *review.ChangeView
	if opts.needChangeView {
		changeView = review.ChangeViewFromParsed("", opts.repoPrefix, parsed)
		changeView.ReadFile = func(relPath string) ([]byte, bool) {
			if !diskReadAllowed {
				return nil, false
			}
			data, rerr := readRegularBoundedOneShot(absRoot, relPath, rootAuthority)
			if rerr != nil {
				return nil, false
			}
			if want, read := readDigests[cleanRepoRelPath(relPath)]; read && blake3.Sum256(data) != want {
				// Rewritten since this review read it: not the source the
				// findings describe.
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
	runner := newReviewBatchRunner(s, detectorNames, detLangs, "\x00t:", fileStates)

	// Deduplicate on-disk rulepack candidates by clean NewPath (first entry wins
	// for identical path, while rename a.go -> b.go + added a.go keep distinct
	// NewPaths "b.go" and "a.go").
	//
	// Impact: git produced the diff before these reads, and the graph may lag
	// either. A changed file's post-image spans are joined only if disk still
	// holds the diff's post-image and the graph indexed those bytes.
	seenRulepackPath := make(map[string]bool)
	var matchSpans []analysis.MatchSpan
	var versionedSpans []reviewVersionedSpans
	for i, f := range parsed {
		fs := &fileStates[i]
		fs.fd = f
		if f.Malformed {
			// git produced something the parser could not verify; it is
			// reported as skipped by buildReviewChecks, never as clean.
			continue
		}
		if f.Kind == analysis.FileDeleted {
			fs.impactMatched = !f.UnsafeOldPath
			if !f.UnsafeOldPath {
				for _, h := range f.Hunks {
					matchSpans = append(matchSpans, h.EditedOldSpans...)
				}
			}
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
			!astquery.IsTestPath(f.NewPath) &&
			reviewLangs[fs.lang] &&
			!seenRulepackPath[f.NewPath]
		if eligible {
			seenRulepackPath[f.NewPath] = true
			fs.rulepackEligible = true
			fs.tier = tierOnDisk
		}
		versionImpact := graphReader != nil && !f.UnsafeNewPath && len(f.Hunks) > 0
		if !eligible && !versionImpact {
			continue
		}

		data, rerr := readDisk(f.NewPath)
		if rerr != nil {
			if eligible {
				if errors.Is(rerr, errOversized) {
					fs.oversized = true
				}
				fs.rulepackErrored = true
			}
			if versionImpact {
				fs.impactMatched = false
				fs.impactVersionUnknown = true
			}
			continue
		}
		if versionImpact {
			if v, ok := reviewOnDiskImpactVersion(i, opts.repoPrefix, f, data); ok {
				versionedSpans = append(versionedSpans, v)
			} else {
				fs.impactMatched = false
				fs.impactVersionUnknown = true
			}
		}
		if !eligible {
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

	diffResult, lookedUpIndexed, err := mapReviewVersionedSpans(ctx, graphReader, opts.repoPrefix, matchSpans, versionedSpans, fileStates, reportHunks, fileChanges)
	if err != nil {
		return nil, err
	}

	// Ground surviving on-disk matches with graph metadata, setting m.File to
	// graphKey strictly around enrichment+grounding and restoring relPath.
	var matches []astquery.Match
	groundingWithheld := 0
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
		kept, withheld := review.GroundReviewMatchesDetailed(graphReader, ground)
		groundingWithheld = withheld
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
	markIncompleteRulepackGrounding(checks, groundingWithheld)

	var impact map[string]*analysis.ImpactResult
	var coverageKnown bool
	if opts.needImpact {
		impact = s.reviewImpact(ctx, diffResult.ChangedSymbols, checks)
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

// rejectMalformedDiff returns an "invalid unified diff" error for the first
// parsed entry the parser flagged as malformed.
func rejectMalformedDiff(parsed []analysis.UnifiedFileDiff) error {
	for _, f := range parsed {
		if !f.Malformed {
			continue
		}
		reason := f.MalformedReason
		if reason == "" {
			reason = "malformed patch entry"
		}
		if name := f.Path(); name != "" {
			return fmt.Errorf("invalid unified diff for %q: %s", name, reason)
		}
		return fmt.Errorf("invalid unified diff: %s", reason)
	}
	return nil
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
			rawDiff:     "",
			repoAllowed: repoAllowed,
			// No changed files need repo-local rules, previews or disk
			// reads, and this keeps a rejected root failing closed here too.
			diskReadAllowed: false,
		}, nil
	}

	parsed := analysis.ParseUnifiedDiff(opts.diffText)
	if len(parsed) == 0 {
		return nil, fmt.Errorf("invalid unified diff: no file headers or hunks found")
	}
	// A pasted patch is the only evidence for an off-disk change, so an entry
	// that is not a complete patch (bad hunk header, body disagreeing with its
	// counts, zero-hunk modification without mode metadata, ...) must not reach
	// a verdict at all.
	if err := rejectMalformedDiff(parsed); err != nil {
		return nil, err
	}

	var graphReader graph.Reader
	if repoAllowed {
		graphReader = s.readerFor(ctx)
	}
	var (
		diskConfine   *reviewDiskConfine
		absRoot       string
		rootAuthority reviewRootAuthority
	)
	if diskReadAllowed {
		rootAuthority = s.reviewRootAuthorityForRequest(ctx)
		var err error
		if absRoot, err = normalizeReviewRoot(opts.repoRoot); err == nil {
			diskConfine, err = openReviewDiskConfine(absRoot, rootAuthority)
		}
		if err != nil {
			// A root the guard refuses (or that cannot be opened) turns off
			// every disk-backed step for this request: Step A, ReadFile,
			// repo-local review rules and previews downstream.
			diskConfine = nil
			diskReadAllowed = false
		} else {
			defer diskConfine.Close()
		}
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
	// verifiedPostDisk maps a path whose disk bytes matched the post-image
	// to the BLAKE3 of those bytes, so a later reread can prove it still
	// sees the version the findings and line map were built from.
	verifiedPostDisk := make(map[string][32]byte)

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
	pass1 := newReviewBatchRunner(s, detectorNames, detLangs, "\x00t:", fileStates)

	var matchSpans []analysis.MatchSpan
	// Tier 2 spans wait for Step C, which joins them to graph symbols only
	// if the graph records the disk version they were matched against.
	var versionedSpans []reviewVersionedSpans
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
			if opts.needImpact {
				_, indexed := probeSide(f.NewPath, f.UnsafeNewPath)
				if !indexed {
					_, _ = ensureNonRulepackIndexed(f.NewPath, f.UnsafeNewPath)
				}
			}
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
			prelimRulepack := (len(f.Hunks) > 0) && !astquery.IsTestPath(f.NewPath) && reviewLangs[fs.lang]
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
			!astquery.IsTestPath(f.NewPath) &&
			reviewLangs[fs.lang]

		// Zero-hunk entries handled before anchor checks.
		if len(f.Hunks) == 0 {
			switch f.Kind {
			case analysis.FileRenamed:
				invalidatePath(f.NewPath, true)
				fs.impactMatched = repoAllowed && !f.UnsafeOldPath && !f.UnsafeNewPath
			case analysis.FileModified:
				// Only a mode change (old mode + new mode) survives
				// rejectMalformedDiff here; it carries no content.
				invalidatePath(f.NewPath, true)
			case analysis.FileAdded:
				if f.Copied {
					// A 100% copy: its contents are not in the diff, so
					// there is nothing to scan and an empty buffer would
					// pass as a clean file.
					invalidatePath(f.NewPath, true)
					if fs.rulepackEligible {
						fs.rulepackErrored = true
					}
					continue
				}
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
			// The single hunk must be the whole file: no old side (a partial
			// copy diffs against its source and is not), starting at line 1,
			// with every declared new-side line present.
			if isCompleteAddedFile(f) {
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
				// An addition relative to the diff base may already exist in
				// the selected graph. Only join an entire, verified post-image.
				if opts.needImpact && !f.UnsafeNewPath && indexedCache[f.NewPath] {
					versionedSpans = append(versionedSpans, newReviewVersionedSpans(i, opts.repoPrefix, f.NewPath, buf, f.Hunks[0].EditedNewSpans))
					fs.impactMatched = true
				}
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
			if err := enqueueTier3File(ctx, opts, i, fs, pass1); err != nil {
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
				applyTier2a := func() error {
					fs.tier = tier2aPatchedDisk
					fs.impactMatched = f.Kind != analysis.FileRenamed || (!f.UnsafeOldPath && !f.UnsafeNewPath)
					var oldSpans []analysis.MatchSpan
					for _, h := range f.Hunks {
						for _, sp := range h.EditedOldSpans {
							sp.FilePath = path2a
							oldSpans = append(oldSpans, sp)
						}
						fs.editedNewSpans = append(fs.editedNewSpans, h.EditedNewSpans...)
					}
					// Pre-image coordinates: valid only against a graph
					// that indexed this same pre-image.
					versionedSpans = append(versionedSpans, newReviewVersionedSpans(i, opts.repoPrefix, path2a, disk2aBytes, oldSpans))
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
					var newSpans []analysis.MatchSpan
					for _, h := range f.Hunks {
						newSpans = append(newSpans, h.EditedNewSpans...)
						// Same edited-span scope as Tier 2a, so the verdict does
						// not depend on whether the patch is already on disk.
						fs.editedNewSpans = append(fs.editedNewSpans, h.EditedNewSpans...)
					}
					// Post-image coordinates: valid only against a graph
					// that indexed this same post-image.
					versionedSpans = append(versionedSpans, newReviewVersionedSpans(i, opts.repoPrefix, path2b, disk2bBytes, newSpans))
					clearSource(f.NewPath)
					clearLineMap(f.NewPath)
					verifiedPostDisk[cleanRepoRelPath(f.NewPath)] = blake3.Sum256(disk2bBytes)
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

				// When the hunks add lines and the file on disk already holds
				// every new-side line in place, the file is the post-image, so a
				// Tier 2b match wins. Tier 2a alone cannot tell: in an end-of-file
				// append the old side is only leading context, which sits at the
				// same place in the post-image. Tier 2a would then read the edit
				// through old-side spans, and an append has none, so the appended
				// symbol would be missing from the impact. A real pre-image almost
				// never holds every new-side line, so it still falls to Tier 2a.
				// Hunks that only delete lines keep the Tier 2a-first order.
				addedNew := countAddedNew(f.Hunks)
				switch {
				case addedNew > 0 && disk2bOK && matchTier2b(disk2bLines, f.Hunks):
					if err := applyTier2b(); err != nil {
						return nil, err
					}
					handledTier2 = true
				case disk2aOK && matchTier2a(disk2aLines, f.Hunks):
					if err := applyTier2a(); err != nil {
						return nil, err
					}
					handledTier2 = true
				case disk2bOK && matchTier2b(disk2bLines, f.Hunks):
					if err := applyTier2b(); err != nil {
						return nil, err
					}
					handledTier2 = true
				}
			}
		}

		if shortCircuitOversized || handledTier2 {
			continue
		}

		// Tier 3: Off-disk or diverged file.
		invalidatePath(f.NewPath, true)
		if err := enqueueTier3File(ctx, opts, i, fs, pass1); err != nil {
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
			if !diskReadAllowed {
				return nil, false
			}
			want, verified := verifiedPostDisk[relPath]
			if touchedPaths[relPath] && !verified {
				return nil, false
			}
			data, rerr := readRegularBoundedOneShot(absRoot, relPath, rootAuthority)
			if rerr != nil {
				return nil, false
			}
			if verified && blake3.Sum256(data) != want {
				// Rewritten since Step A matched it: this is not the
				// source the findings and line map describe.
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
	pass2 := newReviewBatchRunner(s, detectorNames, detLangs, "\x00t2:", fileStates)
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
				if matchOverlapsEditedSpans(fileStates[meta.fileIdx].editedNewSpans, m) {
					m.File = meta.relPath
					finalMatches = append(finalMatches, m)
				}
			case tier2bDiskPostImg:
				// Filtered before grounding so out-of-edit matches skip
				// enrichment and graph grounding entirely.
				if matchOverlapsEditedSpans(fileStates[meta.fileIdx].editedNewSpans, m) {
					tier2bMatches = append(tier2bMatches, cm)
				}
			case tier3Partial:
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

	groundingWithheld := 0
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
			ground, groundingWithheld = review.GroundReviewMatchesDetailed(graphReader, ground)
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
		diffResult, lookedUpIndexed, err = mapReviewVersionedSpans(ctx, graphReader, opts.repoPrefix, matchSpans, versionedSpans, fileStates, reportHunks, fileChanges)
		if err != nil {
			return nil, err
		}
	} else {
		for _, v := range versionedSpans {
			matchSpans = append(matchSpans, v.spans...)
		}
		diffResult, _, err = analysis.MapDiffSpansContext(ctx, nil, opts.repoPrefix, matchSpans, reportHunks, fileChanges)
		if err != nil {
			return nil, err
		}
	}

	checks := s.buildReviewChecks(opts, graphReader, repoAllowed, fileStates, lookedUpIndexed, indexedCache)
	markIncompleteRulepackGrounding(checks, groundingWithheld)

	var impact map[string]*analysis.ImpactResult
	var coverageKnown bool
	if opts.needImpact && repoAllowed {
		impact = s.reviewImpact(ctx, diffResult.ChangedSymbols, checks)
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

// matchOverlapsEditedSpans reports whether a rulepack match touches any edited
// new-side span. Tier 2a and Tier 2b both use it, so the same patch yields the
// same findings whether disk holds its pre-image or its post-image.
func matchOverlapsEditedSpans(spans []analysis.MatchSpan, m astquery.Match) bool {
	endLine := m.EndLine
	if endLine < m.Line {
		endLine = m.Line
	}
	return overlapsAnySpan(spans, m.Line, endLine)
}

// isCompleteAddedFile reports whether an added-file entry carries the entire
// new file in one well-formed hunk, so its reconstruction is the full file.
func isCompleteAddedFile(f analysis.UnifiedFileDiff) bool {
	if f.Kind != analysis.FileAdded || f.Malformed || f.Copied || len(f.Hunks) != 1 {
		return false
	}
	h := f.Hunks[0]
	return !h.Malformed && h.OldCount == 0 && h.NewStart == 1 && h.NewLinesSeen == h.NewCount
}

func markIncompleteRulepackGrounding(checks *review.ReviewChecks, withheld int) {
	if checks == nil || withheld <= 0 {
		return
	}
	const reason = "graph grounding incomplete: attribution withheld"
	if checks.Rulepack.Status == review.CheckRan {
		checks.Rulepack.Status = review.CheckPartial
	}
	if checks.Rulepack.Reason == "" {
		checks.Rulepack.Reason = reason
	} else if !strings.Contains(checks.Rulepack.Reason, reason) {
		checks.Rulepack.Reason += "; " + reason
	}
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
		// Checked before eligibility so a malformed entry can never be
		// skipped silently as "not a review-language file".
		if fs.fd.Malformed {
			rpSkipped++
			addRPReason("malformed or incomplete diff")
			continue
		}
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
		// A hunk-only scan is partial whether or not it parsed cleanly, and
		// so is any scan whose detector output was cut by the match limit.
		if fs.tier == tier3Partial || fs.rulepackParseErr || fs.rulepackTruncated {
			rpSkipped++
			hasPartialScan = true
			if fs.rulepackParseErr {
				addRPReason("syntax error during AST parse")
			}
			if fs.tier == tier3Partial {
				addRPReason("scanned from partial diff hunk without full file context")
			}
			if fs.rulepackTruncated {
				addRPReason("detector match limit reached; some matches were not retained")
			}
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
		// impVersion counts skipped indexed files whose graph content is
		// not the disk version the diff was matched against.
		impVersion int
	)
	for _, fs := range fileStates {
		f := fs.fd
		switch {
		case f.Malformed:
			impSkipped++
			continue
		case f.Kind == analysis.FileAdded:
			// Additions absent from this graph have no indexed impact to
			// check. Indexed additions need the same proof as modified files.
			if isIndexed(f.NewPath, f.UnsafeNewPath) {
				if fs.impactMatched {
					impChecked++
				} else {
					impSkipped++
					if fs.impactVersionUnknown {
						impVersion++
					}
				}
			}
			continue
		case f.Kind == analysis.FileModified && !f.Binary && len(f.Hunks) == 0 && f.ModeChange:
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
				if indexed && fs.impactVersionUnknown {
					impVersion++
				}
			}
		default: // FileModified with len(f.Hunks) > 0
			indexed := isIndexed(f.NewPath, f.UnsafeNewPath)
			if fs.impactMatched && indexed {
				impChecked++
			} else if indexed || isCodeExt(f.NewPath) {
				impSkipped++
				if indexed && fs.impactVersionUnknown {
					impVersion++
				}
			}
		}
	}

	versionNote := ""
	if impVersion > 0 {
		versionNote = fmt.Sprintf("; %d indexed at a different or unverified file version than the diff was matched against", impVersion)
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
			Reason:       fmt.Sprintf("%d of %d changed code file(s) not matched to indexed graph", impSkipped, impChecked+impSkipped) + versionNote,
		}
	default:
		reason := "changed code files not matched to indexed graph" + versionNote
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

// countAddedNew counts the added new-side lines across all hunks. A nonzero
// result means the patch adds lines, so a verified post-image match is tried
// before re-applying the patch.
func countAddedNew(hunks []analysis.UnifiedHunk) int {
	n := 0
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Kind == '+' {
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

func enqueueTier3File(ctx context.Context, _ reviewChangesetOpts, fileIdx int, fs *reviewFileState, pass1 *reviewBatchRunner) error {
	f := fs.fd
	if !fs.rulepackEligible {
		return nil
	}

	// Every Tier 3 scan is partial: a hunk shows only part of the file, so even
	// a fragment that parses cleanly may omit later declarations, and its
	// Rulepack check must never read as a full pass.
	fs.tier = tier3Partial

	// Single contiguous hunk starting at line 1: try the raw fragment first,
	// keeping any findings it yields, and queue a wrapped/dedented Pass 2 only
	// if it fails to parse.
	if len(f.Hunks) == 1 && f.Hunks[0].NewStart == 1 {
		rawHunk, newCount, err := extractHunkNewSideBounded(f.Hunks[0], astquery.DefaultMaxFileSize)
		if errors.Is(err, errOversized) {
			fs.oversized = true
			fs.rulepackErrored = true
			return nil
		}
		if newCount == 0 {
			// Guard newCount == 0 (pure deletion): never underflow EndLine or
			// invoke astquery on an empty hunk.
			return nil
		}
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
			tier:        tier3Partial,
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

	// Mid-file (NewStart > 1) or multi-hunk.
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

// collectReviewRulepackTargets resolves each changed file to its file node
// (1-row PK GetNode, falling back to GetFileNodes), skips files no review
// detector covers before any disk I/O, and reads each remaining file once
// through an *os.Root opened on the checkout that owns it. emit receives one
// or two targets per file (a .tsx file is scanned by both the typescript and
// tsx grammars, sharing one read-only Source slice) and the file's byte size.
func (s *Server) collectReviewRulepackTargets(
	ctx context.Context,
	changedFiles []string,
	domain analysis.PathDomain,
	repoPrefix string,
	allowedRepos map[string]bool,
	allowedLangs map[string]bool,
	emit func(group []astquery.Target, dataBytes int) error,
) error {
	reader := s.readerFor(ctx)
	if reader == nil {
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

	rootAuthority := s.reviewRootAuthorityForRequest(ctx)
	// A failed open is cached as nil so a refused root is not retried per file.
	confines := make(map[string]*reviewDiskConfine)
	defer func() {
		for _, c := range confines {
			_ = c.Close()
		}
	}()
	confineFor := func(root string) *reviewDiskConfine {
		conf, seen := confines[root]
		if !seen {
			var err error
			if conf, err = openReviewDiskConfine(root, rootAuthority); err != nil {
				conf = nil
			}
			confines[root] = conf
		}
		return conf
	}

	for _, gk := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		var fileNode *graph.Node
		if n := reader.GetNode(gk); n != nil && n.Kind == graph.KindFile {
			fileNode = n
		} else {
			for _, cn := range reader.GetFileNodes(gk) {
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
		lang := strings.ToLower(fileNode.Language)
		isTSX := lang == "typescript" && strings.HasSuffix(strings.ToLower(fileNode.FilePath), ".tsx")
		wantBase := allowedLangs[lang]
		wantTSX := isTSX && allowedLangs["tsx"]
		if !wantBase && !wantTSX {
			continue
		}
		abs, err := s.resolveNodePath(ctx, fileNode)
		if err != nil {
			continue
		}
		root, rel, ok := s.reviewCheckoutRelPath(ctx, fileNode, abs)
		if !ok || astquery.IsTestPath(rel) {
			continue
		}
		conf := confineFor(root)
		if conf == nil {
			continue
		}
		data, rerr := conf.readRegularBoundedWithinRoot(filepath.ToSlash(rel))
		if rerr != nil {
			continue
		}
		group := make([]astquery.Target, 0, 2)
		if wantBase {
			group = append(group, astquery.Target{AbsPath: abs, RelPath: rel, GraphPath: fileNode.FilePath, Language: lang, Source: data})
		}
		if wantTSX {
			group = append(group, astquery.Target{AbsPath: abs, RelPath: rel, GraphPath: fileNode.FilePath, Language: "tsx", Source: data})
		}
		if err := emit(group, len(data)); err != nil {
			return err
		}
	}
	return nil
}

// reviewCheckoutRelPath finds the checkout root that owns abs, the same way
// resolveNodePath chose it: a routed view answers outright; otherwise a linked
// worktree of the node's repository, then the repository's main root.
func (s *Server) reviewCheckoutRelPath(ctx context.Context, fileNode *graph.Node, abs string) (root, rel string, ok bool) {
	var candidates []string
	if vr := requestViewPathRoot(ctx); vr.serves(fileNode.RepoPrefix) && !requestReadsCommittedTree(ctx) {
		candidates = []string{vr.root}
	} else {
		var mainRoot string
		if s.multiIndexer != nil {
			mainRoot, _ = s.multiIndexer.RepoRoot(fileNode.RepoPrefix)
		} else if s.indexer != nil {
			mainRoot = s.indexer.RootPath()
		}
		if s.multiIndexer != nil && mainRoot != "" {
			candidates = append(candidates, s.multiIndexer.LinkedWorktreeRoots(mainRoot)...)
		}
		if mainRoot != "" {
			candidates = append(candidates, mainRoot)
		}
	}
	for _, cand := range candidates {
		if r, within := relativeWithinRoot(cand, abs); within && filepath.IsLocal(r) {
			return cand, r, true
		}
	}
	return "", "", false
}

// runReviewRulepackChangedFiles runs the review detector bundle over the
// changed files, flushing a batch before it would exceed reviewBatchCapBytes
// so peak Source memory stays bounded.
func (s *Server) runReviewRulepackChangedFiles(
	ctx context.Context,
	changedFiles []string,
	domain analysis.PathDomain,
	repoPrefix string,
	allowedRepos map[string]bool,
) []astquery.Match {
	detectorNames, reviewLangs, _ := reviewDetectorCatalog()
	if len(detectorNames) == 0 {
		return nil
	}
	var (
		batch      []astquery.Target
		batchBytes int
		collected  []astquery.Match
	)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		bundleResults, _ := astquery.RunBundle(ctx, astquery.BundleOptions{
			Detectors:    detectorNames,
			Targets:      batch,
			Resolver:     astquery.DefaultLanguageResolver,
			Limit:        reviewDetectorMatchLimit,
			ExcludeTests: true,
		})
		for _, dr := range bundleResults {
			if dr.Err != nil {
				continue
			}
			collected = append(collected, dr.Result.Matches...)
		}
		for i := range batch {
			batch[i].Source = nil
		}
		batch = batch[:0]
		batchBytes = 0
	}
	_ = s.collectReviewRulepackTargets(ctx, changedFiles, domain, repoPrefix, allowedRepos, reviewLangs,
		func(group []astquery.Target, dataBytes int) error {
			if len(batch) > 0 && batchBytes+dataBytes > reviewBatchCapBytes {
				flush()
			}
			batch = append(batch, group...)
			batchBytes += dataBytes
			return nil
		})
	flush()
	return collected
}
