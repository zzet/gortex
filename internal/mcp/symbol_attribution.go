package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/secretredact"
)

const (
	utf16StreamSniffLen        = 8192
	maxStreamBufferedLineBytes = 1 << 20
)

var (
	maxVerifiedDiffFiles = 500
	diffCacheMaxBytes    = 4 << 20
	runVerifiedGitDiff   = func(ctx context.Context, repoRoot string, args ...string) ([]byte, error) {
		return gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, args...)
	}
)

var errOversizedUTF16 = errors.New("oversized UTF-16 file cannot be verified without unbounded decoding")

// fileWitnessSnapshot captures per-file incremental replacement state alongside
// whole-repository reindex state and indexer pointer identity so unrelated
// file publications in the same repository never invalidate unchanged files.
type fileWitnessSnapshot struct {
	owner          *indexer.Indexer
	fileEpoch      indexer.FileReplaceEpoch
	idxRepoSeq     uint64
	miRepoSeq      uint64
	hasMI          bool
	immutable      bool
	repoRebuilding bool
}

// verifiedFileMeta retains compact revision proof metadata for a file whose
// disk bytes matched the selected graph reader (never raw file bytes).
// rawHash is populated only for diff verification (not search verification).
type verifiedFileMeta struct {
	key          graph.ConstantFileKey
	matchedHash  string
	matchedSize  int
	rawHash      [32]byte
	relPath      string
	overlay      bool
	oversized    bool
	witness      fileWitnessSnapshot
	pendingEntry *projectionEntry
}

// textFileProof carries compact per-file verification evidence computed from
// bytes already read during redaction or pending-file scanning, eliminating a
// second disk open in verifyFileIndexesWithProofs.
type textFileProof struct {
	valid      bool
	hash       string
	size       int
	lfHash     string
	lfSize     int
	rawHash    [32]byte
	hasRawHash bool
	linesOK    bool
	oversized  bool
}

// verifiedGitDiff carries the verified diff-to-symbol join alongside the
// projected reader, any unverified files, malformed-entry status, and a bounded
// request-local byte cache for single-read source hydration.
type verifiedGitDiff struct {
	diff            *analysis.DiffResult
	reader          graph.Reader
	baseReader      graph.Reader
	unverifiedFiles []string
	hasMalformed    bool
	metaKeys        map[string]verifiedFileMeta
	cachedBytes     map[string][]byte
}

func (s *Server) hasIndexedFilesystem(ctx context.Context) bool {
	return s != nil && (s.indexer != nil || s.multiIndexer != nil || requestViewFromContext(ctx).routed())
}

func (s *Server) engineForReader(ctx context.Context, reader graph.Reader) *query.Engine {
	eng := s.engineFor(ctx)
	if eng == nil || reader == nil || reader == s.readerFor(ctx) {
		return eng
	}
	return eng.WithReader(reader)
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

func (s *Server) captureFileWitness(ctx context.Context, owner *indexer.Indexer, repoPrefix, graphPath string) (fileWitnessSnapshot, bool) {
	if coveredByImmutableLayer(requestViewFromContext(ctx), graphPath) {
		return fileWitnessSnapshot{immutable: true}, true
	}
	if owner == nil {
		owner = s.indexerForPrefix(repoPrefix)
	}
	snap := fileWitnessSnapshot{
		owner: owner,
		hasMI: s != nil && s.multiIndexer != nil,
	}
	if s != nil && s.multiIndexer != nil {
		miSeq, miRebuilding := s.multiIndexer.RepositoryReindexState()
		snap.miRepoSeq = miSeq
		if slices.Contains(miRebuilding, repoPrefix) {
			snap.repoRebuilding = true
		}
	}
	if owner != nil {
		snap.fileEpoch = owner.FileReplaceEpoch(graphPath)
		idxSeq, idxRebuilding := owner.RepositoryReindexState()
		snap.idxRepoSeq = idxSeq
		if slices.Contains(idxRebuilding, repoPrefix) {
			snap.repoRebuilding = true
		}
	}
	return snap, !snap.repoRebuilding && !snap.fileEpoch.InFlight
}

func (s *Server) witnessStillValid(snap fileWitnessSnapshot, repoPrefix, graphPath string, allowFileSeqAdvance bool) bool {
	if snap.immutable {
		return true
	}
	if snap.repoRebuilding {
		return false
	}
	if s.indexerForPrefix(repoPrefix) != snap.owner {
		return false
	}
	if snap.owner != nil {
		curEp := snap.owner.FileReplaceEpoch(graphPath)
		if curEp.InFlight || (!allowFileSeqAdvance && curEp.Seq != snap.fileEpoch.Seq) {
			return false
		}
		curIdxSeq, curIdxReb := snap.owner.RepositoryReindexState()
		if curIdxSeq != snap.idxRepoSeq || slices.Contains(curIdxReb, repoPrefix) {
			return false
		}
	}
	if snap.hasMI && s != nil && s.multiIndexer != nil {
		curMISeq, curMIReb := s.multiIndexer.RepositoryReindexState()
		if curMISeq != snap.miRepoSeq || slices.Contains(curMIReb, repoPrefix) {
			return false
		}
	}
	return true
}

// resolveDiffRepoRoot resolves the working-tree root and repo prefix for
// diff_context and pr_review_context. When a request explicitly targets or
// CWD-routes to a linked worktree whose route is RoutePending (base fallback
// with checkoutRouteBuilding), it resolves that registered worktree checkout
// instead of silently diffing the primary checkout; if inaccessible, it
// returns an explicit error.
func (s *Server) resolveDiffRepoRoot(ctx context.Context, req mcp.CallToolRequest, allowStandaloneDot bool) (repoRoot, repoPrefix, extraAuthorityRoot string, err error) {
	repo := strings.TrimSpace(req.GetString("repo", ""))
	if !requestReadsCommittedTree(ctx) && s != nil && s.materializer != nil && s.materializer.Catalog != nil && requestViewPathRoot(ctx).root == "" {
		view := requestViewFromContext(ctx)
		if view != nil && view.checkoutRouteBuilding && view.rider != nil && view.rider.CheckoutID != "" {
			checkout, found, lookupErr := s.materializer.Catalog.GetCheckout(ctx, view.rider.CheckoutID)
			if lookupErr != nil {
				return "", "", "", fmt.Errorf("linked worktree checkout %q is inaccessible: %w", view.rider.CheckoutID, lookupErr)
			}
			if !found || checkout.RootPath == "" || checkout.State != store_sqlite.CheckoutStateReady {
				return "", "", "", fmt.Errorf("linked worktree checkout %q is unavailable (state=%s)", view.rider.CheckoutID, checkout.State)
			}
			if scopeErr := s.checkoutInSessionScope(ctx, checkout); scopeErr != nil {
				return "", "", "", scopeErr
			}
			checkoutPrefix := s.repoPrefixForCheckout(ctx, checkout)
			if repo == "" || s.resolveRepoPrefix(repo) == checkoutPrefix ||
				s.selectorMatchesViewRoot(ctx, viewPathRoot{root: checkout.RootPath, repoPrefix: checkoutPrefix}, repo, false) {
				return checkout.RootPath, checkoutPrefix, checkout.RootPath, nil
			}
		} else if repo == "" {
			if cwd := SessionCWDFromContext(ctx); cwd != "" {
				checkout, found, lookupErr := s.checkoutForRequestPath(ctx, canonicalWorktreeSelectorRoot(cwd))
				if lookupErr != nil {
					return "", "", "", lookupErr
				}
				if found && checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic {
					if checkout.RootPath == "" || checkout.State != store_sqlite.CheckoutStateReady {
						return "", "", "", fmt.Errorf("linked worktree checkout %q is unavailable (state=%s)", checkout.CheckoutID, checkout.State)
					}
					if scopeErr := s.checkoutInSessionScope(ctx, checkout); scopeErr != nil {
						return "", "", "", scopeErr
					}
					return checkout.RootPath, s.repoPrefixForCheckout(ctx, checkout), checkout.RootPath, nil
				}
			}
		}
	}
	if allowStandaloneDot {
		repoRoot, repoPrefix, err = s.resolveDiffRoot(ctx, repo)
		return repoRoot, repoPrefix, "", err
	}
	repoRoot, repoPrefix = s.diffRepoScope(ctx, repo)
	return repoRoot, repoPrefix, "", nil
}

func (s *Server) openDiffDiskConfine(ctx context.Context, repoRoot, extraAuthorityRoot string) (*reviewDiskConfine, error) {
	baseAuth := s.reviewRootAuthorityForRequest(ctx)
	if extraAuthorityRoot == "" {
		return openReviewDiskConfine(repoRoot, baseAuth)
	}
	canonicalExtra := filepath.Clean(extraAuthorityRoot)
	if realExtra, err := pathguard.EvalLinks(extraAuthorityRoot); err == nil {
		canonicalExtra = filepath.Clean(realExtra)
	}
	auth := func(requested string) (string, string, error) {
		if pathguard.IsNetworkOrDevicePath(requested) {
			return baseAuth(requested)
		}
		canonical, err := pathguard.EvalLinks(requested)
		if err != nil {
			return "", "", err
		}
		canonical = filepath.Clean(canonical)
		if pathContainedIn(canonical, canonicalExtra) {
			return canonicalExtra, canonical, nil
		}
		return baseAuth(requested)
	}
	return openReviewDiskConfine(repoRoot, auth)
}

func (c *reviewDiskConfine) openRegularWithinRoot(rel string) (*os.File, os.FileInfo, error) {
	if c == nil || c.root == nil {
		return nil, nil, fmt.Errorf("%w: no repository root", errPathEscape)
	}
	rel = cleanRepoRelPath(rel)
	if rel == "" || rel == "." {
		return nil, nil, fmt.Errorf("invalid relative path")
	}
	relOS := filepath.FromSlash(rel)
	if !filepath.IsLocal(relOS) {
		return nil, nil, fmt.Errorf("%w: %q", errPathEscape, rel)
	}
	f, err := openRootPhysicalEvidenceFile(c.root, relOS)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s (%s)", errNotRegularFile, rel, st.Mode().Type())
	}
	return f, st, nil
}

func (c *reviewDiskConfine) lstatWithinRoot(rel string) (os.FileInfo, error) {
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
	return c.root.Lstat(relOS)
}

// bindPendingFiles binds ONLY the requested targetPaths that currently have a
// live entry in pendingFileProjections for the selected checkout root, never
// touching requestProjectionFacts or whole-checkout validation. When
// pendingFileProjections is empty this is an O(1) zero-allocation no-op.
func (s *Server) bindPendingFiles(
	ctx context.Context,
	base graph.Reader,
	rootOverride string,
	repoPrefixOverride string,
	targetPaths []string,
	carryEdges bool,
) (graph.Reader, map[string]*projectionEntry) {
	if base == nil || len(targetPaths) == 0 || requestReadsCommittedTree(ctx) {
		return base, nil
	}
	snap := pendingFileProjections.snap.Load()
	if snap == nil || len(snap.entries) == 0 {
		return base, nil
	}
	var editorOverlay graph.OverlayLayerReader
	if ov := OverlayViewFromContext(ctx); ov != nil {
		editorOverlay = ov.LayerReader()
	}

	seen := make(map[string]struct{}, len(targetPaths))
	var matched []*projectionEntry
	var bound map[string]*projectionEntry

	for _, p := range targetPaths {
		if p == "" {
			continue
		}
		gp := graphPathKey(p)
		if _, dup := seen[gp]; dup {
			continue
		}
		seen[gp] = struct{}{}
		if editorOverlay != nil && (editorOverlay.HasFile(gp) || (p != gp && editorOverlay.HasFile(p))) {
			continue
		}
		var absPath string
		if rootOverride != "" {
			rel := analysis.RepoRelPath(repoPrefixOverride, gp, analysis.GraphKeyedPath)
			if rel == "" {
				continue
			}
			absPath = filepath.Join(rootOverride, filepath.FromSlash(rel))
		} else {
			var err error
			absPath, err = s.resolveGraphPath(ctx, p)
			if err != nil {
				continue
			}
		}
		entry := snap.entries[pathkey.MutationKey(absPath)]
		if entry == nil || entry.layer == nil || entry.graphPath != gp {
			continue
		}
		if repoPrefixOverride != "" && entry.repoPrefix != repoPrefixOverride {
			continue
		}
		if !liveProjectionForAcknowledgement(entry) {
			continue
		}
		if bound == nil {
			bound = make(map[string]*projectionEntry, 4)
		}
		bound[gp] = entry
		matched = append(matched, entry)
	}
	if len(matched) == 0 {
		return base, nil
	}

	sort.Slice(matched, func(i, j int) bool { return matched[i].graphPath < matched[j].graphPath })

	projected := base
	if carryEdges {
		buildCtx, cancel := context.WithDeadline(ctx, projectedReadDeadline(ctx, time.Now()))
		defer cancel()
		for _, entry := range matched {
			var layer graph.OverlayLayerReader = entry.layer
			if !entry.tombstone && buildCtx.Err() == nil {
				if carried, err := projectedFileVisibility(buildCtx, base, entry); err == nil && carried != nil {
					layer = carried
				}
			}
			projected = graph.NewOverlaidViewWithLayer(projected, layer)
		}
	} else {
		for _, entry := range matched {
			projected = graph.NewOverlaidViewWithLayer(projected, entry.layer)
		}
	}
	return projected, bound
}

// readAttributionFileVersions reads FileMetaRows from projectedReader, falling
// back to baseReader + boundPending overlays only when baseReader is a custom
// readReviewFileVersions wrapper (e.g., contractCoreEdges) that does not
// implement ConstantValueProjectionReader directly under OverlaidView.
func readAttributionFileVersions(
	ctx context.Context,
	projectedReader, baseReader graph.Reader,
	boundPending map[string]*projectionEntry,
	keys []graph.ConstantFileKey,
) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	if len(keys) == 0 {
		return nil, true
	}
	rows, ok := readSelectedReviewFileVersions(ctx, fileVersionReader(projectedReader), keys)
	if ok || len(boundPending) == 0 || baseReader == nil || baseReader == projectedReader {
		return rows, ok
	}
	baseRows, baseOK := readSelectedReviewFileVersions(ctx, fileVersionReader(baseReader), keys)
	if !baseOK {
		return nil, false
	}
	out := make(map[graph.ConstantFileKey]graph.FileMetaRow, len(baseRows)+len(boundPending))
	for k, v := range baseRows {
		if _, masked := boundPending[k.FilePath]; !masked {
			out[k] = v
		}
	}
	for gp, entry := range boundPending {
		if entry == nil || entry.tombstone || entry.layer == nil {
			continue
		}
		if meta, has := entry.layer.FileMeta(entry.repoPrefix, gp); has {
			out[graph.ConstantFileKey{RepoPrefix: entry.repoPrefix, FilePath: gp}] = meta
		}
	}
	return out, true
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
	if indexer.LooksUTF16Source(raw) {
		decoded := indexer.DecodeUTF16Source(raw)
		if !bytes.Equal(decoded, raw) {
			if gitBlobOID(decoded, sha256Format) == expected {
				return true
			}
			if bytes.Contains(decoded, []byte("\r\n")) {
				lf := bytes.ReplaceAll(decoded, []byte("\r\n"), []byte("\n"))
				if gitBlobOID(lf, sha256Format) == expected {
					return true
				}
			}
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

// writeLFNormalized writes chunk into dst replacing CRLF ("\r\n") with LF ("\n")
// without allocating a copy, tracking split CRLF pairs across chunk boundaries
// via pendingCR and returning the number of CRLF pairs collapsed.
func writeLFNormalized(dst io.Writer, chunk []byte, pendingCR *bool) int64 {
	var collapsed int64
	if *pendingCR && len(chunk) > 0 {
		if chunk[0] == '\n' {
			collapsed++
			_, _ = dst.Write([]byte{'\n'})
			chunk = chunk[1:]
		} else {
			_, _ = dst.Write([]byte{'\r'})
		}
		*pendingCR = false
	}
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\r')
		if i < 0 {
			_, _ = dst.Write(chunk)
			break
		}
		if i > 0 {
			_, _ = dst.Write(chunk[:i])
		}
		if i+1 < len(chunk) {
			if chunk[i+1] == '\n' {
				collapsed++
				_, _ = dst.Write([]byte{'\n'})
				chunk = chunk[i+2:]
			} else {
				_, _ = dst.Write([]byte{'\r'})
				chunk = chunk[i+1:]
			}
		} else {
			*pendingCR = true
			break
		}
	}
	return collapsed
}

func lfIdentityFromBytes(src []byte, stripUTF8BOM bool) (string, int) {
	body := src
	if stripUTF8BOM && len(body) >= 3 && body[0] == 0xEF && body[1] == 0xBB && body[2] == 0xBF {
		body = body[3:]
	}
	h := blake3.New()
	pendingCR := false
	collapsed := writeLFNormalized(h, body, &pendingCR)
	if pendingCR {
		_, _ = h.Write([]byte{'\r'})
	}
	return hex.EncodeToString(h.Sum(nil)), len(body) - int(collapsed)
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
		lfHash, lfSize := lfIdentityFromBytes(raw, owner != nil)
		if fileMetaMatches(rows, key, lfHash, lfSize) {
			return lfHash, lfSize, true
		}
	}
	if indexer.LooksUTF16Source(raw) {
		decoded := indexer.DecodeUTF16Source(raw)
		if !bytes.Equal(decoded, raw) && bytes.Contains(decoded, []byte("\r\n")) {
			lfHash, lfSize := lfIdentityFromBytes(decoded, false)
			if fileMetaMatches(rows, key, lfHash, lfSize) {
				return lfHash, lfSize, true
			}
		}
	}
	return "", 0, false
}

type streamingFileIdentity struct {
	rawHash     [32]byte
	contentHash string
	contentSize int
	lfHash      string
	lfSize      int
	hasLF       bool
	gitBlobOK   bool
	sniffPrefix []byte
}

func newGitBlobHasher(size int64, sha256Format bool) hash.Hash {
	var h hash.Hash
	if sha256Format {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

// streamVerifyRegularFile hashes an already-open confined *os.File in 32 KiB
// chunks without loading >4 MiB into RAM. It checks LooksUTF16Source on the
// first 8 KiB (failing closed on oversized UTF-16), streams raw BLAKE3,
// BOM-stripped content BLAKE3, CRLF->LF BLAKE3, and raw Git blob OID in pass 1,
// and seeks for pass 2 ONLY when wantGitOID is non-empty, the raw Git blob OID
// missed, and crlfCount > 0.
func streamVerifyRegularFile(
	ctx context.Context,
	f *os.File,
	st os.FileInfo,
	owner *indexer.Indexer,
	rel, gp string,
	requireGitOID bool,
	wantGitOID string,
) (streamingFileIdentity, error) {
	if owner != nil && owner.HasDisallowedTransform(rel, gp) {
		return streamingFileIdentity{}, errors.New("disallowed source transform")
	}
	rawSize := st.Size()
	if rawSize < 0 || rawSize > int64(math.MaxInt) {
		return streamingFileIdentity{}, errors.New("invalid file size")
	}
	wantOID := strings.ToLower(strings.TrimSpace(wantGitOID))
	validOID := isFullGitOID(wantOID)
	wantGit := requireGitOID && validOID
	sha256Fmt := len(wantOID) == 64

	rawHasher := blake3.New()
	contentHasher := blake3.New()
	lfHasher := blake3.New()
	var gitRawHasher hash.Hash
	if wantGit {
		gitRawHasher = newGitBlobHasher(rawSize, sha256Fmt)
	}

	buf := make([]byte, 32<<10)
	sniff := make([]byte, 0, utf16StreamSniffLen)
	sniffChecked := false
	stripBOM := owner != nil
	bomStripped := int64(0)
	var totalRead int64
	var crlfCount int64
	pendingCR := false

	processSniff := func() error {
		if sniffChecked {
			return nil
		}
		sniffChecked = true
		if indexer.LooksUTF16Source(sniff) {
			return errOversizedUTF16
		}
		_, _ = rawHasher.Write(sniff)
		if gitRawHasher != nil {
			_, _ = gitRawHasher.Write(sniff)
		}
		content := sniff
		if stripBOM && len(content) >= 3 && content[0] == 0xEF && content[1] == 0xBB && content[2] == 0xBF {
			content = content[3:]
			bomStripped = 3
		}
		_, _ = contentHasher.Write(content)
		crlfCount += writeLFNormalized(lfHasher, content, &pendingCR)
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return streamingFileIdentity{}, err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			totalRead += int64(n)
			if !sniffChecked {
				need := utf16StreamSniffLen - len(sniff)
				if n < need {
					sniff = append(sniff, chunk...)
				} else {
					sniff = append(sniff, chunk[:need]...)
					if err := processSniff(); err != nil {
						return streamingFileIdentity{}, err
					}
					rem := chunk[need:]
					if len(rem) > 0 {
						_, _ = rawHasher.Write(rem)
						if gitRawHasher != nil {
							_, _ = gitRawHasher.Write(rem)
						}
						_, _ = contentHasher.Write(rem)
						crlfCount += writeLFNormalized(lfHasher, rem, &pendingCR)
					}
				}
			} else {
				_, _ = rawHasher.Write(chunk)
				if gitRawHasher != nil {
					_, _ = gitRawHasher.Write(chunk)
				}
				_, _ = contentHasher.Write(chunk)
				crlfCount += writeLFNormalized(lfHasher, chunk, &pendingCR)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return streamingFileIdentity{}, readErr
		}
	}
	if err := processSniff(); err != nil {
		return streamingFileIdentity{}, err
	}
	if pendingCR {
		_, _ = lfHasher.Write([]byte{'\r'})
	}
	if totalRead != rawSize {
		return streamingFileIdentity{}, errors.New("file size changed during streaming verification")
	}

	var rawSum [32]byte
	copy(rawSum[:], rawHasher.Sum(nil))
	res := streamingFileIdentity{
		rawHash:     rawSum,
		contentHash: hex.EncodeToString(contentHasher.Sum(nil)),
		contentSize: int(totalRead - bomStripped),
		sniffPrefix: sniff,
	}
	if crlfCount > 0 {
		res.lfHash = hex.EncodeToString(lfHasher.Sum(nil))
		res.lfSize = int(totalRead - bomStripped - crlfCount)
		res.hasLF = true
	}

	if !requireGitOID {
		res.gitBlobOK = true
		return res, nil
	}
	if !validOID {
		return res, nil
	}
	if hex.EncodeToString(gitRawHasher.Sum(nil)) == wantOID {
		res.gitBlobOK = true
		return res, nil
	}
	if crlfCount == 0 {
		return res, nil
	}

	// Pass 2 (lazy): only when raw Git OID missed and CRLF pairs were observed.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return res, nil
	}
	gitLFHasher := newGitBlobHasher(rawSize-crlfCount, sha256Fmt)
	pass2Raw := blake3.New()
	var pass2Read, pass2CRLF int64
	pass2PendingCR := false
	for {
		if err := ctx.Err(); err != nil {
			return streamingFileIdentity{}, err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			pass2Read += int64(n)
			_, _ = pass2Raw.Write(chunk)
			pass2CRLF += writeLFNormalized(gitLFHasher, chunk, &pass2PendingCR)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return res, nil
		}
	}
	if pass2PendingCR {
		_, _ = gitLFHasher.Write([]byte{'\r'})
	}
	var pass2Sum [32]byte
	copy(pass2Sum[:], pass2Raw.Sum(nil))
	if pass2Read == rawSize && pass2CRLF == crlfCount && pass2Sum == rawSum &&
		hex.EncodeToString(gitLFHasher.Sum(nil)) == wantOID {
		res.gitBlobOK = true
	}
	return res, nil
}

func (s *Server) reverifyFileProofs(
	ctx context.Context,
	reader, baseReader graph.Reader,
	proofs map[string]verifiedFileMeta,
) map[string]bool {
	if len(proofs) == 0 {
		return nil
	}
	var (
		regularKeys        []graph.ConstantFileKey
		retiredPendingKeys []graph.ConstantFileKey
		retiredPendingGPs  map[string]bool
		dropped            map[string]bool
	)
	dropGP := func(gp string) {
		if dropped == nil {
			dropped = make(map[string]bool)
		}
		dropped[gp] = true
	}

	snap := pendingFileProjections.snap.Load()
	for gp, meta := range proofs {
		if meta.overlay {
			continue
		}
		if meta.pendingEntry != nil {
			entry := meta.pendingEntry
			if snap != nil && snap.entries[entry.key] == entry && liveProjectionForAcknowledgement(entry) {
				// Entry is still live and unmodified on disk; no store check needed.
				continue
			}
			// Superseded by a different pending entry -> fail closed immediately.
			if snap != nil && snap.entries[entry.key] != nil {
				dropGP(gp)
				continue
			}
			// Entry retired from pendingFileProjections; verify clean landing in baseReader.
			if retiredPendingGPs == nil {
				retiredPendingGPs = make(map[string]bool)
			}
			retiredPendingGPs[gp] = true
			retiredPendingKeys = append(retiredPendingKeys, meta.key)
			continue
		}
		regularKeys = append(regularKeys, meta.key)
	}

	var (
		after   map[graph.ConstantFileKey]graph.FileMetaRow
		afterOK = true
	)
	if len(regularKeys) > 0 {
		// Read regular files from baseReader (or reader when identical) so
		// bound pending layers never interfere with ordinary file revalidation.
		checkReader := baseReader
		if checkReader == nil {
			checkReader = reader
		}
		after, afterOK = readSelectedReviewFileVersions(ctx, fileVersionReader(checkReader), regularKeys)
	}

	var (
		baseAfter   map[graph.ConstantFileKey]graph.FileMetaRow
		baseAfterOK = true
	)
	if len(retiredPendingKeys) > 0 {
		if baseReader == nil {
			baseAfterOK = false
		} else {
			baseAfter, baseAfterOK = readSelectedReviewFileVersions(ctx, fileVersionReader(baseReader), retiredPendingKeys)
		}
	}

	for gp, meta := range proofs {
		if meta.overlay || dropped[gp] {
			continue
		}
		if meta.pendingEntry != nil {
			if !retiredPendingGPs[gp] {
				continue // Still live.
			}
			// Retired pending entry must now be cleanly backed by baseReader with
			// matching hash/size and no in-flight replacement or repo rebuild.
			if !baseAfterOK ||
				!fileMetaMatches(baseAfter, meta.key, meta.matchedHash, meta.matchedSize) ||
				!s.witnessStillValid(meta.witness, meta.key.RepoPrefix, gp, true) {
				dropGP(gp)
			}
			continue
		}
		if !afterOK ||
			!s.witnessStillValid(meta.witness, meta.key.RepoPrefix, gp, false) ||
			!fileMetaMatches(after, meta.key, meta.matchedHash, meta.matchedSize) {
			dropGP(gp)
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

// readBoundedStreamLine reads one physical line from br via bounded 32 KiB
// ReadSlice chunks, feeding every raw chunk to onChunk without ever buffering
// an unbounded line into RAM. When retain is true, up to maxStreamBufferedLineBytes
// of line bytes are returned (setting overflow=true if exceeded). When checkPEM
// is true, PEM begin/end markers are detected across chunk boundaries without
// retaining the full line.
func readBoundedStreamLine(
	ctx context.Context,
	br *bufio.Reader,
	retain bool,
	checkPEM bool,
	onChunk func([]byte),
) (line string, hasBytes, hasNL, pemBegin, pemEnd, overflow, eof bool, err error) {
	var (
		buf            []byte
		overlapBuf     [32]byte
		overlapLen     int
		sawBeginPrefix bool
		sawEndPrefix   bool
		sawKeySuffix   bool
	)
	const pemOverlapBytes = len(overlapBuf)
	scanPEM := func(chunk []byte, saveOverlap bool) {
		if !checkPEM || len(chunk) == 0 {
			return
		}
		var window []byte
		if overlapLen > 0 {
			window = make([]byte, overlapLen+len(chunk))
			copy(window, overlapBuf[:overlapLen])
			copy(window[overlapLen:], chunk)
		} else {
			window = chunk
		}
		if !sawBeginPrefix && bytes.Contains(window, []byte("-----BEGIN ")) {
			sawBeginPrefix = true
		}
		if !sawEndPrefix && bytes.Contains(window, []byte("-----END ")) {
			sawEndPrefix = true
		}
		if !sawKeySuffix && (bytes.Contains(window, []byte("PRIVATE KEY-----")) || bytes.Contains(window, []byte("PGP PRIVATE KEY BLOCK-----"))) {
			sawKeySuffix = true
		}
		if saveOverlap {
			if len(window) > pemOverlapBytes {
				overlapLen = copy(overlapBuf[:], window[len(window)-pemOverlapBytes:])
			} else {
				overlapLen = copy(overlapBuf[:], window)
			}
		} else {
			overlapLen = 0
		}
	}

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", false, false, false, false, false, false, ctxErr
		}
		frag, readErr := br.ReadSlice('\n')
		moreChunks := errors.Is(readErr, bufio.ErrBufferFull)
		if len(frag) > 0 {
			hasBytes = true
			if onChunk != nil {
				onChunk(frag)
			}
			hasNL = frag[len(frag)-1] == '\n'
			scanPEM(frag, moreChunks)
			if retain && !overflow {
				if len(buf)+len(frag) > maxStreamBufferedLineBytes {
					overflow = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
		}
		if moreChunks {
			continue
		}
		if readErr == io.EOF {
			eof = true
			break
		}
		if readErr != nil {
			return "", false, false, false, false, false, false, readErr
		}
		break
	}
	if checkPEM && sawKeySuffix {
		pemBegin = sawBeginPrefix
		pemEnd = sawEndPrefix
	}
	if retain && !overflow && len(buf) > 0 {
		line = strings.TrimSuffix(strings.TrimSuffix(string(buf), "\n"), "\r")
	}
	return line, hasBytes, hasNL, pemBegin, pemEnd, overflow, eof, nil
}

// streamHydrateDiffGroup streams a >4 MiB non-config file line-by-line via
// bounded ReadSlice chunks while verifying streaming BLAKE3 == expectedRawHash
// and extracting only the surviving symbols' [StartLine, EndLine] ranges.
func (s *Server) streamHydrateDiffGroup(
	ctx context.Context,
	f *os.File,
	expectedRawHash [32]byte,
	nodes []*graph.Node,
	lang, filePath string,
) ([]string, bool) {
	if len(nodes) == 0 {
		return nil, true
	}
	type lineSpan struct {
		start, end int
	}
	spans := make([]lineSpan, len(nodes))
	for i, n := range nodes {
		if n == nil || n.StartLine < 1 || n.EndLine < n.StartLine {
			return nil, false
		}
		spans[i] = lineSpan{start: n.StartLine, end: n.EndLine}
	}
	wantLine := func(ln int) bool {
		for _, sp := range spans {
			if ln >= sp.start && ln <= sp.end {
				return true
			}
		}
		return false
	}

	redactEnabled := s.redactConfigSecretsEnabled(filePath)
	rawHasher := blake3.New()
	br := bufio.NewReaderSize(f, 32<<10)
	captured := make(map[int]string)
	pemCovered := make(map[int]bool)

	lineNum := 0
	lastByteWasNL := false
	inPEM := false
	for {
		nextLine := lineNum + 1
		retain := wantLine(nextLine)
		trimmed, hasBytes, hasNL, pemBegin, pemEnd, overflow, eof, err := readBoundedStreamLine(
			ctx, br, retain, redactEnabled,
			func(chunk []byte) { _, _ = rawHasher.Write(chunk) },
		)
		if err != nil {
			return nil, false
		}
		if hasBytes {
			lineNum = nextLine
			lastByteWasNL = hasNL
			if redactEnabled && pemBegin {
				inPEM = true
			}
			if retain {
				if overflow {
					return nil, false
				}
				if redactEnabled && inPEM {
					pemCovered[lineNum] = true
				} else {
					captured[lineNum] = trimmed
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

	var gotHash [32]byte
	copy(gotHash[:], rawHasher.Sum(nil))
	if gotHash != expectedRawHash {
		return nil, false
	}

	contentLines := lineNum
	totalSlots := lineNum
	if lastByteWasNL {
		totalSlots = lineNum + 1
	}

	sources := make([]string, len(nodes))
	for i, n := range nodes {
		if contentLines <= 0 || n.StartLine < 1 || n.StartLine > contentLines || n.EndLine < n.StartLine || n.EndLine > totalSlots {
			return nil, false
		}
		renderEnd := min(n.EndLine, contentLines)
		lines := make([]string, renderEnd-n.StartLine+1)
		for ln := n.StartLine; ln <= renderEnd; ln++ {
			if redactEnabled && pemCovered[ln] {
				lines[ln-n.StartLine] = secretredact.Placeholder
			} else {
				lines[ln-n.StartLine] = captured[ln]
			}
		}
		source := strings.Join(lines, "\n")
		source, _ = s.maybeRedactConfigLeaf(lang, filePath, false, source)
		if s.redactConfigSecretsEnabled(n.FilePath) && isSecretDataNode(n) {
			if masked, hits := secretredact.MappingValues(source); hits > 0 {
				source = masked
			}
		}
		sources[i] = source
	}
	return sources, true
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
		if idx != nil && !idx.saturated {
			idx.strictAttribution = true
		}
	}
}

func matchProofAgainstRows(
	rows map[graph.ConstantFileKey]graph.FileMetaRow,
	key graph.ConstantFileKey,
	proof textFileProof,
) (string, int, bool) {
	if fileMetaMatches(rows, key, proof.hash, proof.size) {
		return proof.hash, proof.size, true
	}
	if proof.lfHash != "" && fileMetaMatches(rows, key, proof.lfHash, proof.lfSize) {
		return proof.lfHash, proof.lfSize, true
	}
	return "", 0, false
}

// verifyFileIndexesWithCheck verifies orderedPaths against reader without
// pre-computed proofs or pending-file bindings.
func (s *Server) verifyFileIndexesWithCheck(
	ctx context.Context,
	reader graph.Reader,
	orderedPaths []string,
	opts query.QueryOptions,
	checkFile func(path string, raw []byte) bool,
) map[string]*fileSymbolIndex {
	return s.verifyFileIndexesWithProofs(ctx, reader, reader, nil, orderedPaths, opts, nil, checkFile)
}

// verifyFileIndexesWithProofs verifies each non-saturated file's live disk
// bytes against the selected graph reader's FileMetaRow (or active editor
// overlay / bound pending projection) before and after bounded node projection.
//
// Execution order preserves the shared request-wide localizationFileBudget so
// saturated paths are never opened on disk, and reuses preProofs from
// fileRedactionLookup / scanPendingTextFiles for zero extra disk opens.
func (s *Server) verifyFileIndexesWithProofs(
	ctx context.Context,
	reader, baseReader graph.Reader,
	boundPending map[string]*projectionEntry,
	orderedPaths []string,
	opts query.QueryOptions,
	preProofs map[string]textFileProof,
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
		witness    fileWitnessSnapshot
		witnessOK  bool
	}
	groups := make([]*pathGroup, 0, len(orderedPaths))
	groupByGP := make(map[string]*pathGroup, len(orderedPaths))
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
			witnessSnap, witnessOK := s.captureFileWitness(ctx, owner, repoPrefix, gp)
			g = &pathGroup{
				gp:         gp,
				firstPath:  p,
				owner:      owner,
				repoPrefix: repoPrefix,
				rel:        rel,
				keyGP:      graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: gp},
				witness:    witnessSnap,
				witnessOK:  witnessOK,
			}
			groupByGP[gp] = g
			groups = append(groups, g)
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

	// Step 1: 1 batched FileMetaRow query + per-file/repo witness snapshots.
	before, metaOK := readAttributionFileVersions(ctx, reader, baseReader, boundPending, allKeys)

	// Step 2: Build bounded candidate indexes using the shared request-wide
	// localizationFileBudget before touching disk.
	indexes := s.buildFileSymbolIndexForOrderedPathsScopedReaderContext(ctx, reader, orderedPaths, opts)
	if indexes == nil {
		indexes = make(map[string]*fileSymbolIndex, len(orderedPaths))
	}

	var overlayLayer graph.OverlayLayerReader
	if ov := OverlayViewFromContext(ctx); ov != nil {
		overlayLayer = ov.LayerReader()
	}

	saturateGroup := func(g *pathGroup) {
		sat := &fileSymbolIndex{saturated: true}
		for _, p := range g.paths {
			indexes[p] = sat
		}
		indexes[g.gp] = sat
	}

	var guard func(string) error
	guardInit := false
	getGuard := func() func(string) error {
		if !guardInit {
			guard = s.symlinkGuardForRequest(ctx)
			guardInit = true
		}
		return guard
	}

	// Step 3: Verify ONLY non-saturated candidate files.
	verifiedMeta := make(map[string]verifiedFileMeta, len(groups))
	for _, g := range groups {
		var cand *fileSymbolIndex
		for _, p := range g.paths {
			if idx := indexes[p]; idx != nil {
				cand = idx
				break
			}
		}
		if cand == nil {
			cand = indexes[g.gp]
		}
		if cand == nil || cand.saturated {
			continue
		}
		if ctx.Err() != nil {
			saturateGroup(g)
			continue
		}

		overlayOwned := overlayLayer != nil && (overlayLayer.HasFile(g.gp) || (g.firstPath != g.gp && overlayLayer.HasFile(g.firstPath)))
		boundEntry := boundPending[g.gp]

		if !overlayOwned && boundEntry == nil && !g.witnessOK {
			saturateGroup(g)
			continue
		}

		// Fast path: reuse proof computed from already-read bytes (0 extra disk opens).
		if !overlayOwned && checkFile == nil {
			if proof, hasProof := preProofs[g.gp]; hasProof {
				if !proof.valid || !proof.linesOK || !metaOK || (g.owner != nil && g.owner.HasDisallowedTransform(g.rel, g.gp)) {
					saturateGroup(g)
					continue
				}
				if boundEntry != nil && (!proof.hasRawHash || proof.rawHash != boundEntry.rawHash) {
					saturateGroup(g)
					continue
				}
				matchedKey := g.keyGP
				matchedHash, matchedSize, matched := matchProofAgainstRows(before, g.keyGP, proof)
				if !matched && g.hasExact {
					matchedKey = g.keyExact
					matchedHash, matchedSize, matched = matchProofAgainstRows(before, g.keyExact, proof)
				}
				if !matched {
					saturateGroup(g)
					continue
				}
				verifiedMeta[g.gp] = verifiedFileMeta{
					key:          matchedKey,
					matchedHash:  matchedHash,
					matchedSize:  matchedSize,
					relPath:      g.rel,
					oversized:    proof.oversized,
					witness:      g.witness,
					pendingEntry: boundEntry,
				}
				continue
			}
		}

		// Fallback path: open disk confined to repo roots.
		absPath, err := s.resolveGraphPath(ctx, g.firstPath)
		if err != nil {
			saturateGroup(g)
			continue
		}
		if gfn := getGuard(); gfn != nil {
			if err := gfn(absPath); err != nil {
				saturateGroup(g)
				continue
			}
		}
		f, err := openRegularFile(absPath)
		if err != nil {
			saturateGroup(g)
			continue
		}
		st, statErr := f.Stat()
		if statErr != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			saturateGroup(g)
			continue
		}

		if st.Size() > astquery.DefaultMaxFileSize {
			// Streaming verification for >4 MiB source files when no overlay or
			// full-buffer callback is required.
			if overlayOwned || checkFile != nil || !metaOK {
				_ = f.Close()
				saturateGroup(g)
				continue
			}
			streamRes, streamErr := streamVerifyRegularFile(ctx, f, st, g.owner, g.rel, g.gp, false, "")
			_ = f.Close()
			if streamErr != nil {
				saturateGroup(g)
				continue
			}
			if boundEntry != nil && streamRes.rawHash != boundEntry.rawHash {
				saturateGroup(g)
				continue
			}
			streamProof := textFileProof{
				valid:  true,
				hash:   streamRes.contentHash,
				size:   streamRes.contentSize,
				lfHash: streamRes.lfHash,
				lfSize: streamRes.lfSize,
			}
			matchedKey := g.keyGP
			matchedHash, matchedSize, matched := matchProofAgainstRows(before, g.keyGP, streamProof)
			if !matched && g.hasExact {
				matchedKey = g.keyExact
				matchedHash, matchedSize, matched = matchProofAgainstRows(before, g.keyExact, streamProof)
			}
			if !matched {
				saturateGroup(g)
				continue
			}
			verifiedMeta[g.gp] = verifiedFileMeta{
				key:          matchedKey,
				matchedHash:  matchedHash,
				matchedSize:  matchedSize,
				relPath:      g.rel,
				oversized:    true,
				witness:      g.witness,
				pendingEntry: boundEntry,
			}
			continue
		}

		raw, readErr := readAllSizedBounded(f, st.Size(), astquery.DefaultMaxFileSize)
		_ = f.Close()
		if readErr != nil {
			saturateGroup(g)
			continue
		}

		var meta verifiedFileMeta
		if overlayOwned {
			buf, hasBuf := s.overlayContentFor(ctx, absPath)
			if !hasBuf || buf != string(indexer.DecodeUTF16Source(raw)) {
				saturateGroup(g)
				continue
			}
			meta = verifiedFileMeta{
				relPath: g.rel,
				overlay: true,
			}
		} else {
			if !metaOK {
				saturateGroup(g)
				continue
			}
			if boundEntry != nil && blake3.Sum256(raw) != boundEntry.rawHash {
				saturateGroup(g)
				continue
			}
			matchedKey := g.keyGP
			matchedHash, matchedSize, matched := matchFileMetaWithCRLF(before, g.keyGP, g.owner, g.rel, g.gp, raw)
			if !matched && g.hasExact {
				matchedKey = g.keyExact
				matchedHash, matchedSize, matched = matchFileMetaWithCRLF(before, g.keyExact, g.owner, g.rel, g.gp, raw)
			}
			if !matched {
				saturateGroup(g)
				continue
			}
			meta = verifiedFileMeta{
				key:          matchedKey,
				matchedHash:  matchedHash,
				matchedSize:  matchedSize,
				relPath:      g.rel,
				witness:      g.witness,
				pendingEntry: boundEntry,
			}
		}

		if checkFile != nil && !checkFile(g.firstPath, raw) {
			saturateGroup(g)
			continue
		}
		verifiedMeta[g.gp] = meta
	}

	// Step 4: One batched post-verification witness & metadata check.
	if dropped := s.reverifyFileProofs(ctx, reader, baseReader, verifiedMeta); len(dropped) > 0 {
		for gp := range dropped {
			if g := groupByGP[gp]; g != nil {
				saturateGroup(g)
			} else {
				indexes[gp] = &fileSymbolIndex{saturated: true}
			}
		}
	}

	markStrictAttribution(indexes)
	return indexes
}

type gitCheckAttrEntry struct {
	filter              string
	ident               string
	workingTreeEncoding string
}

func runBatchedGitCheckAttr(ctx context.Context, repoRoot string, relPaths []string) map[string]gitCheckAttrEntry {
	if len(relPaths) == 0 {
		return nil
	}
	args := make([]string, 0, len(relPaths)+6)
	args = append(args, "check-attr", "-z", "filter", "ident", "working-tree-encoding", "--")
	args = append(args, relPaths...)
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, args...)
	if err != nil || len(out) == 0 {
		return nil
	}
	parts := bytes.Split(out, []byte{0})
	res := make(map[string]gitCheckAttrEntry, len(relPaths))
	for i := 0; i+2 < len(parts); i += 3 {
		p := filepath.ToSlash(string(parts[i]))
		attr := string(parts[i+1])
		val := string(parts[i+2])
		entry := res[p]
		switch attr {
		case "filter":
			entry.filter = val
		case "ident":
			entry.ident = val
		case "working-tree-encoding":
			entry.workingTreeEncoding = val
		}
		res[p] = entry
	}
	return res
}

// mapVerifiedGitDiffContext runs one `git diff --full-index`, binds live
// pending projections for matched paths, verifies each admitted changed file's
// post-image bytes against both its captured NewIndexOID and FileMetaRow, and
// joins only verified spans.
func (s *Server) mapVerifiedGitDiffContext(
	ctx context.Context,
	baseReader graph.Reader,
	repoRoot, repoPrefix, scope, baseRef, extraAuthorityRoot string,
) (*verifiedGitDiff, error) {
	if requestReadsCommittedTree(ctx) {
		return nil, errViewHasNoWorkingCopy
	}
	if !s.hasIndexedFilesystem(ctx) {
		diff, err := analysis.MapGitDiffContext(ctx, baseReader, repoRoot, repoPrefix, scope, baseRef)
		if err != nil {
			return nil, err
		}
		return &verifiedGitDiff{diff: diff, reader: baseReader, baseReader: baseReader}, nil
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
	output, err := runVerifiedGitDiff(diffCtx, repoRoot, args...)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}

	parsed := analysis.ParseUnifiedDiff(string(output))
	if len(parsed) == 0 {
		return &verifiedGitDiff{diff: &analysis.DiffResult{}, reader: baseReader, baseReader: baseReader}, nil
	}
	hunks, fileChanges := analysis.ReportHunksAndChanges(parsed)
	spans := analysis.MatchSpansFromParsed(parsed)

	confine, confineErr := s.openDiffDiskConfine(ctx, repoRoot, extraAuthorityRoot)
	if confine != nil {
		defer confine.Close()
	}

	owner := s.indexerForPrefix(repoPrefix)
	unverifiedSet := make(map[string]bool)
	hasMalformed := false

	var editorOverlay graph.OverlayLayerReader
	if ov := OverlayViewFromContext(ctx); ov != nil {
		editorOverlay = ov.LayerReader()
	}
	pendingSnap := pendingFileProjections.snap.Load()
	lookupPending := func(rel, gp string) *projectionEntry {
		if pendingSnap == nil || len(pendingSnap.entries) == 0 || rel == "" {
			return nil
		}
		if editorOverlay != nil && editorOverlay.HasFile(gp) {
			return nil
		}
		entry := pendingSnap.entries[pathkey.MutationKey(filepath.Join(repoRoot, filepath.FromSlash(rel)))]
		if entry == nil || entry.layer == nil || entry.graphPath != gp {
			return nil
		}
		if repoPrefix != "" && entry.repoPrefix != repoPrefix {
			return nil
		}
		if !liveProjectionForAcknowledgement(entry) {
			return nil
		}
		return entry
	}

	// Memoize GetFileNodes per (reader, gp) so it runs at most once per path
	// and zero times on clean indexed modified source files.
	baseSpanCache := make(map[string]bool)
	baseHasSpan := func(gp string) bool {
		if v, ok := baseSpanCache[gp]; ok {
			return v
		}
		v := fileHasLineSpanSymbols(baseReader.GetFileNodes(gp))
		baseSpanCache[gp] = v
		return v
	}

	type diffCandidate struct {
		f          analysis.UnifiedFileDiff
		rel        string
		gp         string
		key        graph.ConstantFileKey
		hasPending bool
		witness    fileWitnessSnapshot
		witnessOK  bool
	}
	var (
		pendingCandidates []diffCandidate
		normalCandidates  []diffCandidate
		tombstoneTargets  []string
	)

	checkVanished := func(oldRel string, unsafe bool) {
		if oldRel == "" {
			return
		}
		if unsafe {
			unverifiedSet[oldRel] = true
			return
		}
		oldGP := analysis.GraphKey(repoPrefix, oldRel, analysis.RepoRelativePath)
		// Preserve fail-closed handling when an active non-tombstone editor
		// overlay still serves line-span symbols for the vanished path.
		if editorOverlay != nil && editorOverlay.HasFile(oldGP) && !editorOverlay.IsTombstone(oldGP) {
			if baseHasSpan(oldGP) {
				unverifiedSet[oldRel] = true
				return
			}
		}
		// Bind an existing live tombstone if present without creating read-built tombstones.
		if entry := lookupPending(oldRel, oldGP); entry != nil && entry.tombstone {
			tombstoneTargets = append(tombstoneTargets, oldGP)
			return
		}
		if confineErr != nil {
			unverifiedSet[oldRel] = true
			return
		}
		// Confirm absence on disk via confined Lstat; SkipGraphJoin=true ensures
		// deleted paths never join lingering base symbols.
		if _, statErr := confine.lstatWithinRoot(oldRel); errors.Is(statErr, os.ErrNotExist) {
			return
		}
		unverifiedSet[oldRel] = true
	}

	// Phase 1: Cheap pre-read classifications and exemptions before any
	// projection binding, metadata fetch, or disk reads.
	for _, f := range parsed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.Malformed {
			if f.Path() == "" {
				hasMalformed = true
				continue
			}
			unverifiedSet[f.Path()] = true
			if f.OldPath != "" {
				unverifiedSet[f.OldPath] = true
			}
			continue
		}
		if f.IsSubmodule {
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

		assetClass, _ := fileAssetClass(owner, rel)
		if (assetClass == parser.AssetImage || assetClass == parser.AssetData) && !baseHasSpan(gp) {
			continue
		}
		if f.Binary {
			if owner != nil && owner.IsFlatExcluded(repoRoot, rel) && !baseHasSpan(gp) {
				continue
			}
			if binaryPathIsSource(owner, rel) || baseHasSpan(gp) {
				unverifiedSet[rel] = true
			}
			continue
		}

		cand := diffCandidate{
			f:   f,
			rel: rel,
			gp:  gp,
			key: graph.ConstantFileKey{RepoPrefix: repoPrefix, FilePath: gp},
		}
		if entry := lookupPending(rel, gp); entry != nil && !entry.tombstone {
			cand.hasPending = true
			pendingCandidates = append(pendingCandidates, cand)
		} else {
			normalCandidates = append(normalCandidates, cand)
		}
	}

	// Phase 2: Prioritize live pending files and enforce the upfront 500-file
	// verification attempt cap before binding, metadata queries, or disk reads.
	admitted := make([]diffCandidate, 0, min(len(pendingCandidates)+len(normalCandidates), maxVerifiedDiffFiles))
	admitted = append(admitted, pendingCandidates...)
	admitted = append(admitted, normalCandidates...)
	if len(admitted) > maxVerifiedDiffFiles {
		for _, overflow := range admitted[maxVerifiedDiffFiles:] {
			unverifiedSet[overflow.rel] = true
		}
		admitted = admitted[:maxVerifiedDiffFiles]
	}

	// Phase 3: Capture per-file witness snapshots BEFORE the batched FileMetaRow
	// read (bracketing `before` against concurrent replacements/rebuilds), then
	// bind ONLY matched pending files + 1 batched FileMetaRow query.
	pendingTargets := append([]string(nil), tombstoneTargets...)
	allKeys := make([]graph.ConstantFileKey, 0, len(admitted))
	seenKeys := make(map[graph.ConstantFileKey]struct{}, len(admitted))
	for i := range admitted {
		c := &admitted[i]
		c.witness, c.witnessOK = s.captureFileWitness(ctx, owner, repoPrefix, c.gp)
		if c.hasPending {
			pendingTargets = append(pendingTargets, c.gp)
		}
		if _, dup := seenKeys[c.key]; !dup {
			seenKeys[c.key] = struct{}{}
			allKeys = append(allKeys, c.key)
		}
	}

	projectedReader, boundPending := s.bindPendingFiles(ctx, baseReader, repoRoot, repoPrefix, pendingTargets, true)
	before, metaOK := readAttributionFileVersions(ctx, projectedReader, baseReader, boundPending, allKeys)

	projSpanCache := make(map[string]bool)
	projHasSpan := func(gp string) bool {
		if _, isBound := boundPending[gp]; !isBound {
			return baseHasSpan(gp)
		}
		if v, ok := projSpanCache[gp]; ok {
			return v
		}
		v := fileHasLineSpanSymbols(projectedReader.GetFileNodes(gp))
		projSpanCache[gp] = v
		return v
	}

	metaKeys := make(map[string]verifiedFileMeta, len(admitted))
	cachedBytes := make(map[string][]byte)
	cachedTotal := 0
	var attrCandidates []diffCandidate

	// Phase 4: Single confined disk read per admitted candidate (bounded <=4 MiB
	// or streaming >4 MiB).
	for _, c := range admitted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		boundEntry := boundPending[c.gp]
		witnessSnap, witnessOK := c.witness, c.witnessOK
		_, hasMeta := before[c.key]

		if len(c.f.Hunks) == 0 && boundEntry == nil && metaOK && witnessOK && !hasMeta && !projHasSpan(c.gp) {
			continue
		}
		if (!witnessOK && boundEntry == nil) || confineErr != nil {
			unverifiedSet[c.rel] = true
			continue
		}

		f, st, openErr := confine.openRegularWithinRoot(c.rel)
		if openErr != nil {
			unverifiedSet[c.rel] = true
			continue
		}

		if st.Size() > astquery.DefaultMaxFileSize {
			requireGitOID := len(c.f.Hunks) > 0
			streamRes, streamErr := streamVerifyRegularFile(ctx, f, st, owner, c.rel, c.gp, requireGitOID, c.f.NewIndexOID)
			_ = f.Close()
			if streamErr != nil {
				unverifiedSet[c.rel] = true
				continue
			}
			if boundEntry != nil && streamRes.rawHash != boundEntry.rawHash {
				unverifiedSet[c.rel] = true
				continue
			}
			streamProof := textFileProof{
				valid:  true,
				hash:   streamRes.contentHash,
				size:   streamRes.contentSize,
				lfHash: streamRes.lfHash,
				lfSize: streamRes.lfSize,
			}
			var (
				matchedHash string
				matchedSize int
				metaMatched bool
			)
			if metaOK {
				matchedHash, matchedSize, metaMatched = matchProofAgainstRows(before, c.key, streamProof)
			}
			if streamRes.gitBlobOK && metaMatched {
				metaKeys[c.gp] = verifiedFileMeta{
					key:          c.key,
					matchedHash:  matchedHash,
					matchedSize:  matchedSize,
					rawHash:      streamRes.rawHash,
					relPath:      c.rel,
					oversized:    true,
					witness:      witnessSnap,
					pendingEntry: boundEntry,
				}
				continue
			}
			if metaMatched && !streamRes.gitBlobOK && len(c.f.Hunks) > 0 {
				attrCandidates = append(attrCandidates, c)
				continue
			}
			if metaOK && witnessOK && boundEntry == nil && !hasMeta && streamRes.gitBlobOK && !projHasSpan(c.gp) {
				if (owner != nil && (owner.IsFlatExcluded(repoRoot, c.rel) || !binaryPathIsSource(owner, c.rel))) ||
					(owner == nil && !isCodeExt(c.rel)) {
					continue
				}
			}
			unverifiedSet[c.rel] = true
			continue
		}

		raw, readErr := readAllSizedBounded(f, st.Size(), astquery.DefaultMaxFileSize)
		_ = f.Close()
		if readErr != nil {
			unverifiedSet[c.rel] = true
			continue
		}
		rawHash := blake3.Sum256(raw)
		if boundEntry != nil && rawHash != boundEntry.rawHash {
			unverifiedSet[c.rel] = true
			continue
		}
		blobOK := len(c.f.Hunks) == 0 || (c.f.NewIndexOID != "" && gitBlobMatchesRaw(raw, c.f.NewIndexOID))
		var (
			matchedHash string
			matchedSize int
			metaMatched bool
		)
		if metaOK {
			matchedHash, matchedSize, metaMatched = matchFileMetaWithCRLF(before, c.key, owner, c.rel, c.gp, raw)
		}
		if blobOK && metaMatched {
			metaKeys[c.gp] = verifiedFileMeta{
				key:          c.key,
				matchedHash:  matchedHash,
				matchedSize:  matchedSize,
				rawHash:      rawHash,
				relPath:      c.rel,
				witness:      witnessSnap,
				pendingEntry: boundEntry,
			}
			if cachedTotal+len(raw) <= diffCacheMaxBytes {
				cachedBytes[c.gp] = raw
				cachedTotal += len(raw)
			}
			continue
		}
		if metaMatched && !blobOK && len(c.f.Hunks) > 0 {
			attrCandidates = append(attrCandidates, c)
			continue
		}
		if metaOK && witnessOK && boundEntry == nil && !hasMeta && blobOK &&
			!projHasSpan(c.gp) &&
			((owner != nil && !owner.IndexesFile(repoRoot, c.rel, raw)) || (owner == nil && !isCodeExt(c.rel))) {
			continue
		}
		unverifiedSet[c.rel] = true
	}

	// Phase 5: Batched git check-attr ONLY for rare metaMatched && !blobOK files.
	if len(attrCandidates) > 0 {
		attrPaths := make([]string, len(attrCandidates))
		for i, ac := range attrCandidates {
			attrPaths[i] = ac.rel
		}
		attrs := runBatchedGitCheckAttr(diffCtx, repoRoot, attrPaths)
		for _, ac := range attrCandidates {
			a := attrs[ac.rel]
			// Exempt non-source LFS files without graph spans; source files
			// with unverifiable external clean filters remain explicitly unverified.
			if a.filter == "lfs" && !binaryPathIsSource(owner, ac.rel) && !projHasSpan(ac.gp) {
				continue
			}
			unverifiedSet[ac.rel] = true
		}
	}

	var unverifiedFiles []string
	if len(unverifiedSet) > 0 {
		unverifiedFiles = make([]string, 0, len(unverifiedSet))
		for rel := range unverifiedSet {
			gp := analysis.GraphKey(repoPrefix, rel, analysis.RepoRelativePath)
			delete(metaKeys, gp)
			delete(cachedBytes, gp)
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
	joined, _, err := analysis.MapDiffSpansContext(ctx, projectedReader, repoPrefix, verifiedSpans, hunks, skipJoinChanges)
	if err != nil {
		return nil, err
	}
	joined.FileChanges = fileChanges

	return &verifiedGitDiff{
		diff:            joined,
		reader:          projectedReader,
		baseReader:      baseReader,
		unverifiedFiles: unverifiedFiles,
		hasMalformed:    hasMalformed,
		metaKeys:        metaKeys,
		cachedBytes:     cachedBytes,
	}, nil
}

// reverifyDiffFiles performs the post-walk/post-section per-file witness and
// metadata validation over every admitted file proof in vd.metaKeys.
func (s *Server) reverifyDiffFiles(ctx context.Context, vd *verifiedGitDiff) map[string]bool {
	if vd == nil || len(vd.metaKeys) == 0 {
		return nil
	}
	dropped := s.reverifyFileProofs(ctx, vd.reader, vd.baseReader, vd.metaKeys)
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
			delete(vd.cachedBytes, gp)
		}
	}
	if len(newlyUnverified) > 0 {
		vd.unverifiedFiles = appendUnverifiedFiles(vd.unverifiedFiles, newlyUnverified...)
	}
	return dropped
}
