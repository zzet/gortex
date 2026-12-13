package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
)

// verifiedFileMeta retains only compact revision proof metadata for a file
// whose disk bytes matched the selected graph reader (never raw file bytes).
type verifiedFileMeta struct {
	key         graph.ConstantFileKey
	matchedHash string
	matchedSize int
	rawHash     [32]byte
	relPath     string
	overlay     bool
}

// verifiedGitDiff carries the verified diff-to-symbol join alongside any
// changed files whose graph revision could not be proven against current bytes.
type verifiedGitDiff struct {
	diff            *analysis.DiffResult
	unverifiedFiles []string
	metaKeys        map[string]verifiedFileMeta
}

// baseCorpusWitness tracks nonblocking gen0 publication consistency across a
// request without blocking writers or releasing a borrowed requestView.basePin.
type baseCorpusWitness struct {
	view      *requestView
	ownedPins map[string]*graphview.BasePin
	rev       uint64
	revKnown  bool
}

func (s *Server) hasIndexedFilesystem(ctx context.Context) bool {
	return s != nil && (s.indexer != nil || s.multiIndexer != nil || requestViewFromContext(ctx).routed())
}

// fileVersionReader peels only the identity-only contractIdentityLayer (which
// owns no source files) so readSelectedReviewFileVersions reaches
// contractCoreEdges.readReviewFileVersions when graph.contracts is required.
func fileVersionReader(reader graph.Reader) graph.Reader {
	if ov, ok := reader.(*graph.OverlaidView); ok && ov != nil {
		if _, isContract := ov.LayerReader().(*contractIdentityLayer); isContract {
			return ov.Base()
		}
	}
	return reader
}

func (s *Server) beginBaseCorpusWitness(ctx context.Context, reader graph.Reader, repoPrefixes []string) *baseCorpusWitness {
	view := requestViewFromContext(ctx)
	rev, revKnown := readerSearchMutationRevision(reader)
	w := &baseCorpusWitness{
		view:     view,
		rev:      rev,
		revKnown: revKnown,
	}
	if s != nil && s.materializer != nil && s.materializer.Leases != nil {
		for _, prefix := range repoPrefixes {
			if view != nil && view.basePin != nil && prefix == view.baseRepoPrefix() {
				continue
			}
			if _, dup := w.ownedPins[prefix]; dup {
				continue
			}
			if w.ownedPins == nil {
				w.ownedPins = make(map[string]*graphview.BasePin, len(repoPrefixes))
			}
			w.ownedPins[prefix] = s.materializer.Leases.AcquireBaseCorpus(prefix)
		}
	}
	return w
}

func (w *baseCorpusWitness) release() {
	if w == nil {
		return
	}
	for prefix, pin := range w.ownedPins {
		pin.Release()
		delete(w.ownedPins, prefix)
	}
}

func coveredByImmutableLayer(view *requestView, graphPath string) bool {
	if view == nil || view.materialized == nil || graphPath == "" {
		return false
	}
	for _, src := range view.materialized.GenerationSources() {
		if src.Layer != nil && src.Layer.HasFile(graphPath) {
			return true
		}
	}
	return false
}

func (w *baseCorpusWitness) validForFile(reader graph.Reader, repoPrefix, graphPath string) bool {
	if w == nil {
		return false
	}
	if coveredByImmutableLayer(w.view, graphPath) {
		return true
	}
	var pin *graphview.BasePin
	if w.view != nil && w.view.basePin != nil && repoPrefix == w.view.baseRepoPrefix() {
		pin = w.view.basePin
	} else {
		pin = w.ownedPins[repoPrefix]
	}
	if pin != nil {
		if pin.Witnessed() {
			return pin.ValidateAcceptedCurrent() == nil
		}
		if errors.Is(pin.ValidateCurrent(), graphview.ErrBaseCorpusChanged) {
			return false
		}
	}
	if w.revKnown {
		cur, ok := readerSearchMutationRevision(reader)
		return ok && cur == w.rev
	}
	return false
}

func readBoundedWithGuard(guard func(string) error, absPath string, limit int64) ([]byte, error) {
	if guard != nil {
		if err := guard(absPath); err != nil {
			return nil, err
		}
	}
	f, err := openRegularFile(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if limit > 0 && st.Size() > limit {
		return nil, fmt.Errorf("%w: file size %d exceeds %d", errOversized, st.Size(), limit)
	}
	return readAllSizedBounded(f, st.Size(), limit)
}

func isFullGitOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func gitBlobOID(data []byte, sha256Format bool) string {
	if !sha256Format {
		return gitBlobSHA(data)
	}
	h := sha256.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func gitBlobMatchesRaw(raw []byte, expectedOID string) bool {
	expected := strings.ToLower(strings.TrimSpace(expectedOID))
	if !isFullGitOID(expected) {
		return false
	}
	sha256Format := len(expected) == 64
	if gitBlobOID(raw, sha256Format) == expected {
		return true
	}
	if bytes.Contains(raw, []byte("\r\n")) {
		lf := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		if gitBlobOID(lf, sha256Format) == expected {
			return true
		}
	}
	return false
}

func fileMetaMatches(rows map[graph.ConstantFileKey]graph.FileMetaRow, key graph.ConstantFileKey, hash string, size int) bool {
	row, ok := rows[key]
	return ok && row.ContentHash != "" && row.ContentHash == hash && row.Size == size
}

func coordinateSafeIdentity(owner *indexer.Indexer, rel, gp string, raw []byte) (string, int, bool) {
	if owner != nil {
		return owner.CoordinateSafeContentIdentity(rel, gp, raw)
	}
	sum := blake3.Sum256(raw)
	return hex.EncodeToString(sum[:]), len(raw), true
}

func matchFileMetaWithCRLF(
	rows map[graph.ConstantFileKey]graph.FileMetaRow,
	key graph.ConstantFileKey,
	owner *indexer.Indexer,
	rel, gp string,
	raw []byte,
) (matchedHash string, matchedSize int, ok bool) {
	hash, size, safe := coordinateSafeIdentity(owner, rel, gp, raw)
	if !safe {
		return "", 0, false
	}
	if fileMetaMatches(rows, key, hash, size) {
		return hash, size, true
	}
	if bytes.Contains(raw, []byte("\r\n")) {
		lf := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		lfHash, lfSize, lfSafe := coordinateSafeIdentity(owner, rel, gp, lf)
		if lfSafe && fileMetaMatches(rows, key, lfHash, lfSize) {
			return lfHash, lfSize, true
		}
	}
	return "", 0, false
}

func reverifyFileProofs(
	ctx context.Context,
	reader graph.Reader,
	witness *baseCorpusWitness,
	proofs map[string]verifiedFileMeta,
) map[string]bool {
	if len(proofs) == 0 {
		return nil
	}
	keys := make([]graph.ConstantFileKey, 0, len(proofs))
	for _, meta := range proofs {
		if !meta.overlay {
			keys = append(keys, meta.key)
		}
	}
	var (
		after   map[graph.ConstantFileKey]graph.FileMetaRow
		afterOK = true
	)
	if len(keys) > 0 {
		after, afterOK = readSelectedReviewFileVersions(ctx, fileVersionReader(reader), keys)
	}
	var dropped map[string]bool
	for gp, meta := range proofs {
		if meta.overlay {
			continue
		}
		if !afterOK || !witness.validForFile(reader, meta.key.RepoPrefix, gp) || !fileMetaMatches(after, meta.key, meta.matchedHash, meta.matchedSize) {
			if dropped == nil {
				dropped = make(map[string]bool)
			}
			dropped[gp] = true
		}
	}
	return dropped
}

func fileHasLineSpanSymbols(nodes []*graph.Node) bool {
	for _, n := range nodes {
		if n != nil && n.Kind != graph.KindFile && n.StartLine > 0 && n.EndLine >= n.StartLine {
			return true
		}
	}
	return false
}

// sliceVerifiedLines extracts 1-based inclusive [startLine, endLine] from
// pre-split lines while validating declaration coordinates against the verified
// file's line bounds.
func sliceVerifiedLines(lines []string, hasTrailingNL bool, startLine, endLine int) (string, bool) {
	contentLines := len(lines)
	if hasTrailingNL && contentLines > 0 {
		contentLines--
	}
	if contentLines <= 0 || startLine < 1 || startLine > contentLines || endLine < startLine || endLine > len(lines) {
		return "", false
	}
	renderEnd := min(endLine, contentLines)
	rendered := make([]string, renderEnd-startLine+1)
	for i := startLine; i <= renderEnd; i++ {
		rendered[i-startLine] = strings.TrimSuffix(lines[i-1], "\r")
	}
	return strings.Join(rendered, "\n"), true
}

func formatUnverifiedFileSummary(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	const maxShown = 5
	if len(paths) <= maxShown {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(paths[:maxShown], ", "), len(paths)-maxShown)
}

func appendUnverifiedFiles(existing []string, extra ...string) []string {
	if len(extra) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(extra))
	out := make([]string, 0, len(existing)+len(extra))
	for _, p := range existing {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range extra {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) indexerForPrefix(repoPrefix string) *indexer.Indexer {
	if s == nil {
		return nil
	}
	if s.multiIndexer != nil {
		if repoPrefix != "" {
			if idx := s.multiIndexer.GetIndexer(repoPrefix); idx != nil {
				return idx
			}
		}
		if p, _, ok := soleTrackedRepo(s.multiIndexer); ok {
			return s.multiIndexer.GetIndexer(p)
		}
		return nil
	}
	return s.indexer
}

func (s *Server) fileMetaTarget(ctx context.Context, path string) (owner *indexer.Indexer, repoPrefix, rel, graphPath string) {
	graphPath = graphPathKey(path)
	if s == nil {
		return nil, "", graphPath, graphPath
	}
	if s.multiIndexer != nil {
		if prefix := matchedRepoPrefix(s.multiIndexer, graphPath); prefix != "" {
			return s.multiIndexer.GetIndexer(prefix), prefix, strings.TrimPrefix(graphPath, prefix+"/"), graphPath
		}
		if filepath.IsAbs(path) {
			if idx, prefix := s.multiIndexer.IndexerForFile(filepath.Clean(path)); idx != nil {
				r := graphPath
				if root := idx.RootPath(); root != "" {
					if relOS, err := filepath.Rel(root, filepath.Clean(path)); err == nil && !strings.HasPrefix(relOS, "..") {
						r = filepath.ToSlash(relOS)
					}
				}
				return idx, prefix, r, graphPath
			}
		}
		if prefix, _, ok := soleTrackedRepo(s.multiIndexer); ok {
			idx := s.multiIndexer.GetIndexer(prefix)
			if idx != nil {
				repoPrefix = idx.RepoPrefix()
			} else {
				repoPrefix = prefix
			}
			r := graphPath
			if repoPrefix != "" {
				r = strings.TrimPrefix(r, repoPrefix+"/")
			}
			return idx, repoPrefix, r, graphPath
		}
		return nil, "", graphPath, graphPath
	}
	if s.indexer != nil {
		repoPrefix = s.indexer.RepoPrefix()
		r := graphPath
		if repoPrefix != "" {
			r = strings.TrimPrefix(r, repoPrefix+"/")
		}
		if filepath.IsAbs(path) {
			if root := s.indexer.RootPath(); root != "" {
				if relOS, err := filepath.Rel(root, filepath.Clean(path)); err == nil && !strings.HasPrefix(relOS, "..") {
					r = filepath.ToSlash(relOS)
				}
			}
		}
		return s.indexer, repoPrefix, r, graphPath
	}
	if view := requestViewFromContext(ctx); view != nil {
		repoPrefix = view.baseRepoPrefix()
	}
	r := graphPath
	if repoPrefix != "" {
		r = strings.TrimPrefix(r, repoPrefix+"/")
	}
	return nil, repoPrefix, r, graphPath
}

func fileAssetClass(owner *indexer.Indexer, rel string) (parser.AssetClass, bool) {
	if owner == nil || owner.Registry() == nil {
		return "", false
	}
	reg := owner.Registry()
	lang, ok := reg.DetectLanguage(rel)
	if !ok {
		return "", false
	}
	ext, ok := reg.GetByLanguage(lang)
	if !ok || ext == nil {
		return "", false
	}
	return parser.AssetClassOf(ext), true
}

func binaryPathIsSource(owner *indexer.Indexer, rel string) bool {
	if owner != nil && owner.Registry() != nil {
		assetClass, registered := fileAssetClass(owner, rel)
		return registered && assetClass == ""
	}
	return isCodeExt(rel)
}

func markStrictAttribution(indexes map[string]*fileSymbolIndex) {
	for _, idx := range indexes {
		if idx != nil {
			idx.strictAttribution = true
		}
	}
}

// verifyFileIndexesWithCheck verifies each file's live disk bytes against the
// selected graph reader's FileMetaRow (or active editor overlay) before and
// after bounded node projection, streaming one bounded file at a time.
func (s *Server) verifyFileIndexesWithCheck(
	ctx context.Context,
	reader graph.Reader,
	orderedPaths []string,
	opts query.QueryOptions,
	checkFile func(path string, raw []byte) bool,
) map[string]*fileSymbolIndex {
	if len(orderedPaths) == 0 {
		return nil
	}
	if requestReadsCommittedTree(ctx) {
		return saturatedFileSymbolIndexes(orderedPaths)
	}
	if !s.hasIndexedFilesystem(ctx) {
		indexes := s.buildFileSymbolIndexForOrderedPathsScopedReaderContext(ctx, reader, orderedPaths, opts)
		markStrictAttribution(indexes)
		return indexes
	}
	if reader == nil || ctx.Err() != nil {
		return saturatedFileSymbolIndexes(orderedPaths)
	}

	type pathGroup struct {
		gp         string
		firstPath  string
		paths      []string
		owner      *indexer.Indexer
		repoPrefix string
		rel        string
		keyGP      graph.ConstantFileKey
		keyExact   graph.ConstantFileKey
		hasExact   bool
	}
	groups := make([]*pathGroup, 0, len(orderedPaths))
	groupByGP := make(map[string]*pathGroup, len(orderedPaths))
	repoPrefixes := make([]string, 0, 2)
	seenPrefixes := make(map[string]struct{}, 2)
	allKeys := make([]graph.ConstantFileKey, 0, len(orderedPaths))
	seenKeys := make(map[graph.ConstantFileKey]struct{}, len(orderedPaths))
	addKey := func(k graph.ConstantFileKey) {
		if _, dup := seenKeys[k]; !dup {
			seenKeys[k] = struct{}{}
			allKeys = append(allKeys, k)
		}
	}

	for _, p := range orderedPaths {
		if p == "" {
			continue
		}
		gp := graphPathKey(p)
		g, exists := groupByGP[gp]
		if !exists {
			owner, repoPrefix, rel, _ := s.fileMetaTarget(ctx, p)
			g = &pathGroup{
				gp:         gp,
				firstPath:  p,
				owner:      owner,
				repoPrefix: repoPrefix,
				rel:        rel,
				keyGP:      graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: gp},
			}
			groupByGP[gp] = g
			groups = append(groups, g)
			if _, dup := seenPrefixes[repoPrefix]; !dup {
				seenPrefixes[repoPrefix] = struct{}{}
				repoPrefixes = append(repoPrefixes, repoPrefix)
			}
			addKey(g.keyGP)
		}
		g.paths = append(g.paths, p)
		if p != gp && !g.hasExact {
			g.keyExact = graph.ConstantFileKey{RepoPrefix: g.repoPrefix, FilePath: p}
			g.hasExact = true
			addKey(g.keyExact)
		}
	}
	if len(groups) == 0 {
		return nil
	}

	guard := s.symlinkGuardForRequest(ctx)
	witness := s.beginBaseCorpusWitness(ctx, reader, repoPrefixes)
	defer witness.release()

	before, metaOK := readSelectedReviewFileVersions(ctx, fileVersionReader(reader), allKeys)
	var overlayLayer graph.OverlayLayerReader
	if ov := OverlayViewFromContext(ctx); ov != nil {
		overlayLayer = ov.LayerReader()
	}

	verifiedPaths := make([]string, 0, len(orderedPaths))
	verifiedMeta := make(map[string]verifiedFileMeta, len(groups))
	for _, g := range groups {
		if ctx.Err() != nil {
			break
		}
		overlayOwned := overlayLayer != nil && (overlayLayer.HasFile(g.gp) || (g.firstPath != g.gp && overlayLayer.HasFile(g.firstPath)))
		if !overlayOwned && !witness.validForFile(reader, g.repoPrefix, g.gp) {
			continue
		}
		absPath, err := s.resolveGraphPath(ctx, g.firstPath)
		if err != nil {
			continue
		}
		raw, err := readBoundedWithGuard(guard, absPath, astquery.DefaultMaxFileSize)
		if err != nil {
			continue
		}

		var meta verifiedFileMeta
		if overlayOwned {
			buf, hasBuf := s.overlayContentFor(ctx, absPath)
			if !hasBuf || buf != string(indexer.DecodeUTF16Source(raw)) {
				continue
			}
			meta = verifiedFileMeta{
				rawHash: blake3.Sum256(raw),
				relPath: g.rel,
				overlay: true,
			}
		} else {
			if !metaOK {
				continue
			}
			matchedKey := g.keyGP
			matchedHash, matchedSize, matched := matchFileMetaWithCRLF(before, g.keyGP, g.owner, g.rel, g.gp, raw)
			if !matched && g.hasExact {
				matchedKey = g.keyExact
				matchedHash, matchedSize, matched = matchFileMetaWithCRLF(before, g.keyExact, g.owner, g.rel, g.gp, raw)
			}
			if !matched {
				continue
			}
			meta = verifiedFileMeta{
				key:         matchedKey,
				matchedHash: matchedHash,
				matchedSize: matchedSize,
				rawHash:     blake3.Sum256(raw),
				relPath:     g.rel,
			}
		}

		if checkFile != nil && !checkFile(g.firstPath, raw) {
			continue
		}

		verifiedMeta[g.gp] = meta
		verifiedPaths = append(verifiedPaths, g.paths...)
	}

	if len(verifiedPaths) == 0 {
		return saturatedFileSymbolIndexes(orderedPaths)
	}

	indexes := s.buildFileSymbolIndexForOrderedPathsScopedReaderContext(ctx, reader, verifiedPaths, opts)
	if indexes == nil {
		indexes = make(map[string]*fileSymbolIndex, len(orderedPaths))
	}
	markStrictAttribution(indexes)

	dropped := reverifyFileProofs(ctx, reader, witness, verifiedMeta)
	if len(dropped) > 0 {
		for k := range indexes {
			if dropped[graphPathKey(k)] {
				indexes[k] = &fileSymbolIndex{saturated: true}
			}
		}
	}
	for _, p := range orderedPaths {
		if p == "" {
			continue
		}
		gp := graphPathKey(p)
		if _, ok := verifiedMeta[gp]; !ok || dropped[gp] {
			sat := &fileSymbolIndex{saturated: true}
			indexes[p] = sat
			indexes[gp] = sat
		}
	}
	return indexes
}

// mapVerifiedGitDiffContext runs one `git diff --full-index`, verifies each
// changed file's post-image bytes against both its captured NewIndexOID and
// the selected graph reader's FileMetaRow, and joins only verified spans.
func (s *Server) mapVerifiedGitDiffContext(
	ctx context.Context,
	reader graph.Reader,
	witness *baseCorpusWitness,
	repoRoot, repoPrefix, scope, baseRef string,
) (*verifiedGitDiff, error) {
	if requestReadsCommittedTree(ctx) {
		return nil, errViewHasNoWorkingCopy
	}
	if !s.hasIndexedFilesystem(ctx) {
		diff, err := analysis.MapGitDiffContext(ctx, reader, repoRoot, repoPrefix, scope, baseRef)
		if err != nil {
			return nil, err
		}
		return &verifiedGitDiff{diff: diff}, nil
	}
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return nil, err
	}

	diffCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		diffCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	args := append(analysis.GitDiffArgs(scope, baseRef, 0), "--full-index")
	output, err := gitcmd.Run(gitcmd.WithClass(diffCtx, gitcmd.Interactive), repoRoot, args...)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}

	parsed := analysis.ParseUnifiedDiff(string(output))
	if len(parsed) == 0 {
		return &verifiedGitDiff{diff: &analysis.DiffResult{}}, nil
	}
	hunks, fileChanges := analysis.ReportHunksAndChanges(parsed)
	spans := analysis.MatchSpansFromParsed(parsed)

	allKeys := make([]graph.ConstantFileKey, 0, len(parsed))
	seenKeys := make(map[graph.ConstantFileKey]struct{}, len(parsed))
	addKey := func(rel string) {
		if rel == "" {
			return
		}
		k := graph.ConstantFileKey{
			RepoPrefix: repoPrefix,
			FilePath:   analysis.GraphKey(repoPrefix, rel, analysis.RepoRelativePath),
		}
		if _, dup := seenKeys[k]; !dup {
			seenKeys[k] = struct{}{}
			allKeys = append(allKeys, k)
		}
	}
	for _, f := range parsed {
		if f.Kind == analysis.FileDeleted {
			if !f.UnsafeOldPath {
				addKey(f.OldPath)
			}
			continue
		}
		if !f.UnsafeNewPath {
			addKey(f.NewPath)
		}
		if f.Kind == analysis.FileRenamed && !f.UnsafeOldPath {
			addKey(f.OldPath)
		}
	}
	before, metaOK := readSelectedReviewFileVersions(ctx, fileVersionReader(reader), allKeys)

	confine, confineErr := openReviewDiskConfine(repoRoot, s.reviewRootAuthorityForRequest(ctx))
	if confine != nil {
		defer confine.Close()
	}

	owner := s.indexerForPrefix(repoPrefix)
	unverifiedSet := make(map[string]bool)
	metaKeys := make(map[string]verifiedFileMeta, len(parsed))

	checkVanished := func(oldRel string, unsafe bool) {
		if oldRel == "" {
			return
		}
		if unsafe {
			unverifiedSet[oldRel] = true
			return
		}
		oldGP := analysis.GraphKey(repoPrefix, oldRel, analysis.RepoRelativePath)
		oldKey := graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: oldGP}
		_, hasMeta := before[oldKey]
		if !metaOK || !witness.validForFile(reader, repoPrefix, oldGP) || hasMeta || fileHasLineSpanSymbols(reader.GetFileNodes(oldGP)) {
			unverifiedSet[oldRel] = true
		}
	}

	for _, f := range parsed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.Malformed {
			if f.Path() == "" {
				return nil, rejectMalformedDiff([]analysis.UnifiedFileDiff{f})
			}
			unverifiedSet[f.Path()] = true
			if f.OldPath != "" {
				unverifiedSet[f.OldPath] = true
			}
			continue
		}
		if f.Kind == analysis.FileDeleted {
			checkVanished(f.OldPath, f.UnsafeOldPath)
			continue
		}
		if f.Kind == analysis.FileRenamed {
			checkVanished(f.OldPath, f.UnsafeOldPath)
		}

		rel := f.NewPath
		if rel == "" {
			continue
		}
		if f.UnsafeNewPath {
			unverifiedSet[rel] = true
			continue
		}
		gp := analysis.GraphKey(repoPrefix, rel, analysis.RepoRelativePath)
		key := graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: gp}

		assetClass, _ := fileAssetClass(owner, rel)
		if (assetClass == parser.AssetImage || assetClass == parser.AssetData) && !fileHasLineSpanSymbols(reader.GetFileNodes(gp)) {
			continue
		}
		if f.Binary {
			if binaryPathIsSource(owner, rel) || fileHasLineSpanSymbols(reader.GetFileNodes(gp)) {
				unverifiedSet[rel] = true
			}
			continue
		}

		_, hasMeta := before[key]
		witnessOK := witness.validForFile(reader, repoPrefix, gp)
		if len(f.Hunks) == 0 && metaOK && witnessOK && !hasMeta && !fileHasLineSpanSymbols(reader.GetFileNodes(gp)) {
			continue
		}

		var (
			raw     []byte
			readErr error
		)
		if !witnessOK {
			readErr = errors.New("unwitnessed base corpus")
		} else if confineErr != nil {
			readErr = confineErr
		} else {
			raw, readErr = confine.readRegularBoundedWithinRoot(rel)
		}
		blobOK := readErr == nil && (len(f.Hunks) == 0 || (f.NewIndexOID != "" && gitBlobMatchesRaw(raw, f.NewIndexOID)))
		var (
			matchedHash string
			matchedSize int
			metaMatched bool
		)
		if readErr == nil && blobOK && metaOK {
			matchedHash, matchedSize, metaMatched = matchFileMetaWithCRLF(before, key, owner, rel, gp, raw)
		}
		if readErr == nil && blobOK && metaMatched {
			metaKeys[gp] = verifiedFileMeta{
				key:         key,
				matchedHash: matchedHash,
				matchedSize: matchedSize,
				rawHash:     blake3.Sum256(raw),
				relPath:     rel,
			}
			continue
		}

		if metaOK && witnessOK && !hasMeta && readErr == nil && blobOK &&
			!fileHasLineSpanSymbols(reader.GetFileNodes(gp)) &&
			((owner != nil && !owner.IndexesFile(repoRoot, rel, raw)) || (owner == nil && !isCodeExt(rel))) {
			continue
		}
		unverifiedSet[rel] = true
	}

	var unverifiedFiles []string
	if len(unverifiedSet) > 0 {
		unverifiedFiles = make([]string, 0, len(unverifiedSet))
		for rel := range unverifiedSet {
			gp := analysis.GraphKey(repoPrefix, rel, analysis.RepoRelativePath)
			delete(metaKeys, gp)
			unverifiedFiles = append(unverifiedFiles, rel)
		}
		sort.Strings(unverifiedFiles)
	}

	verifiedSpans := make([]analysis.MatchSpan, 0, len(spans))
	for _, span := range spans {
		if span.Deleted || unverifiedSet[span.FilePath] {
			continue
		}
		gp := analysis.GraphKey(repoPrefix, span.FilePath, analysis.RepoRelativePath)
		if _, ok := metaKeys[gp]; ok {
			verifiedSpans = append(verifiedSpans, span)
		}
	}

	skipJoinChanges := make([]analysis.FileChange, len(fileChanges))
	for i, fc := range fileChanges {
		fc.SkipGraphJoin = true
		skipJoinChanges[i] = fc
	}
	joined, _, err := analysis.MapDiffSpansContext(ctx, reader, repoPrefix, verifiedSpans, hunks, skipJoinChanges)
	if err != nil {
		return nil, err
	}
	joined.FileChanges = fileChanges

	return &verifiedGitDiff{
		diff:            joined,
		unverifiedFiles: unverifiedFiles,
		metaKeys:        metaKeys,
	}, nil
}

// reverifyDiffFiles performs the single post-walk/post-section metadata and
// base-witness validation over every admitted file proof in vd.metaKeys.
func (s *Server) reverifyDiffFiles(
	ctx context.Context,
	reader graph.Reader,
	witness *baseCorpusWitness,
	vd *verifiedGitDiff,
) map[string]bool {
	if vd == nil || len(vd.metaKeys) == 0 {
		return nil
	}
	dropped := reverifyFileProofs(ctx, reader, witness, vd.metaKeys)
	if len(dropped) == 0 {
		return nil
	}
	newlyUnverified := make([]string, 0, len(dropped))
	for gp := range dropped {
		if meta, ok := vd.metaKeys[gp]; ok {
			if meta.relPath != "" {
				newlyUnverified = append(newlyUnverified, meta.relPath)
			}
			delete(vd.metaKeys, gp)
		}
	}
	if len(newlyUnverified) > 0 {
		vd.unverifiedFiles = appendUnverifiedFiles(vd.unverifiedFiles, newlyUnverified...)
	}
	return dropped
}
