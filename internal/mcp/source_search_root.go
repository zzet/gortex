package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
)

// sourceSearchStage names a deterministic boundary in a source-search attempt.
// Tests install a context-scoped hook to mutate the checkout or interrupt a
// phase without relying on elapsed wall-clock thresholds.
type sourceSearchStage string

const (
	sourceSearchStageBeforeInventory       sourceSearchStage = "inventory"
	sourceSearchStageBeforeSecondInventory sourceSearchStage = "second_inventory"
	sourceSearchStageBeforeProvisionalRead sourceSearchStage = "provisional_read"
	sourceSearchStageAfterProvisionalRead  sourceSearchStage = "provisional_read_done"
	sourceSearchStageBeforeVerifyRead      sourceSearchStage = "verify_read"
	sourceSearchStageBeforeFileAdmission   sourceSearchStage = "file_admission"
	sourceSearchStageBeforeScanFile        sourceSearchStage = "scan_file"
	sourceSearchStageBeforeGrantRead       sourceSearchStage = "grant_read"
	sourceSearchStageBeforePublish         sourceSearchStage = "publish"
)

// errSourceSearchCutoff lets a deterministic test hook interrupt the searchable
// phase while the parent request context is still alive, as an internal scan
// cutoff does. It is never returned to callers.
var errSourceSearchCutoff = errors.New("source search time budget cutoff")

type sourceSearchHook func(stage sourceSearchStage, target string) error

type sourceSearchHookKey struct{}

func withSourceSearchHook(ctx context.Context, hook sourceSearchHook) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, sourceSearchHookKey{}, hook)
}

// Deterministic tests can configure the opened root's pendingTextRoot lstat /
// openRoot seams and cancel a phase without waiting for wall-clock deadlines.
type sourceSearchRootHookKey struct{}

func withSourceSearchRootHook(ctx context.Context, hook func(*sourceSearchRoot)) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, sourceSearchRootHookKey{}, hook)
}

type sourceSearchPhaseControls struct {
	Scan, Finalize, Publish                   context.Context
	CancelScan, CancelFinalize, CancelPublish context.CancelFunc
}

type sourceSearchPhaseHookKey struct{}

func withSourceSearchPhaseHook(ctx context.Context, hook func(sourceSearchPhaseControls)) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, sourceSearchPhaseHookKey{}, hook)
}

func runSourceSearchHook(ctx context.Context, stage sourceSearchStage, target string) error {
	hook, _ := ctx.Value(sourceSearchHookKey{}).(sourceSearchHook)
	if hook == nil {
		return nil
	}
	return hook(stage, target)
}

// The scan stops before the absolute search deadline so the second admission
// walk (measured ~137 ms for ~9k files on Windows), hit verification, grant
// checks and publication keep room. Publication itself keeps a further slice
// for checkout identity validation and response assembly.
const (
	sourceSearchFinalizeReserve = 750 * time.Millisecond
	sourceSearchPublishReserve  = 150 * time.Millisecond
)

func sourceSearchPhaseDeadlines(deadline, now time.Time) (scanDeadline, finalizeDeadline time.Time) {
	budget := deadline.Sub(now)
	reserve := sourceSearchFinalizeReserve
	if budget > 0 && budget < 2*reserve {
		reserve = budget / 2
	}
	if reserve < 0 {
		reserve = 0
	}
	publish := min(sourceSearchPublishReserve, reserve/3)
	return deadline.Add(-reserve), deadline.Add(-publish)
}

// sourceSearchPhaseCutoff reports whether err is an internal phase cutoff
// (the scan/finalization child deadline or a deterministic hook) while the
// caller's parent context is still live.
func sourceSearchPhaseCutoff(parent, phase context.Context, err error) bool {
	if err == nil || parent.Err() != nil {
		return false
	}
	if errors.Is(err, errSourceSearchCutoff) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return phase != nil && phase.Err() != nil
	}
	return false
}

// sourceSearchProof is what one provisional read observed for a checkout file.
// The bytes are not authoritative until an independent reopen streams and
// confirms the same version, length and SHA-256.
type sourceSearchProof struct {
	size         int64
	digest       [sha256.Size]byte
	info         os.FileInfo
	resolvedPath string
	alias        bool
	overlay      bool
	// pathStamps are the parent and leaf identities observed before the
	// provisional read. Independent verification compares the reopened path
	// against them before accepting the bytes.
	pathStamps []pendingTextPathStamp
}

// sourceSearchRoot owns the single *os.Root opened for one attempt. It reuses
// the rooted walk and parent/leaf validation of pendingTextRoot; provisional
// reads and independent verification remain snapshot-specific and never reuse
// the stronger single-call evidence reader.
type sourceSearchRoot struct {
	view      *requestView
	text      *pendingTextRoot
	root      string
	canonical string
	handle    os.FileInfo
}

func sourceCheckoutRootChangedError() error {
	return graphview.NewViewError(graphview.CodeCheckoutInaccessible, "source checkout physical root changed while reading")
}

func (s *Server) openSourceSearchRoot(ctx context.Context, view *requestView) (*sourceSearchRoot, error) {
	if view == nil || view.viewRoot == "" {
		return nil, fmt.Errorf("source search has no selected checkout root")
	}
	text, err := openPendingTextRootResolved(view.viewRoot, pathguard.EvalLinks)
	if err != nil {
		return nil, sourceCheckoutRootChangedError()
	}
	text.grouped = true
	opened, err := text.handle.Stat(".")
	if err != nil {
		_ = text.handle.Close()
		return nil, sourceCheckoutRootChangedError()
	}
	rootInfo, err := indexer.SourceRootFileInfo(view.viewRoot)
	if err != nil || !os.SameFile(rootInfo, opened) || !os.SameFile(text.info, opened) {
		_ = text.handle.Close()
		return nil, sourceCheckoutRootChangedError()
	}
	if view.sourceRootInfo != nil && !os.SameFile(view.sourceRootInfo, opened) {
		_ = text.handle.Close()
		return nil, sourceCheckoutRootChangedError()
	}
	if view.sourceResolvedRoot != "" && filepath.Clean(text.canonical) != filepath.Clean(view.sourceResolvedRoot) {
		_ = text.handle.Close()
		return nil, sourceCheckoutRootChangedError()
	}
	root := &sourceSearchRoot{
		view:      view,
		text:      text,
		root:      view.viewRoot,
		canonical: text.canonical,
		handle:    opened,
	}
	if err := root.validate(); err != nil {
		root.closeHandle()
		return nil, err
	}
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		root.closeHandle()
		return nil, err
	}
	return root, nil
}

// validate checks the named root, its resolved spelling and the open root
// handle against the checkout identity and the attempt's witness. Root identity
// loss is a refusal, never a resampling candidate.
func (r *sourceSearchRoot) validate() error {
	if r == nil || r.text == nil || r.text.handle == nil {
		return sourceCheckoutRootChangedError()
	}
	info, err := indexer.SourceRootFileInfo(r.root)
	if err != nil || !os.SameFile(info, r.handle) {
		return sourceCheckoutRootChangedError()
	}
	resolved, err := pathguard.EvalLinks(r.root)
	if err != nil || filepath.Clean(resolved) != filepath.Clean(r.canonical) {
		return sourceCheckoutRootChangedError()
	}
	if r.view != nil {
		if r.view.sourceRootInfo != nil && !os.SameFile(r.view.sourceRootInfo, r.handle) {
			return sourceCheckoutRootChangedError()
		}
		if r.view.sourceResolvedRoot != "" && filepath.Clean(resolved) != filepath.Clean(r.view.sourceResolvedRoot) {
			return sourceCheckoutRootChangedError()
		}
	}
	opened, err := r.text.handle.Stat(".")
	if err != nil || !os.SameFile(opened, r.handle) {
		return sourceCheckoutRootChangedError()
	}
	return nil
}

func (r *sourceSearchRoot) closeHandle() {
	if r != nil && r.text != nil && r.text.handle != nil {
		_ = r.text.handle.Close()
	}
}

// close always closes every borrowed directory and the root handle. A changed
// path or directory is reported as errPhysicalFileMoved so an attempt that
// observed a moving scope is discarded; root identity loss is the terminal
// checkout refusal.
func (r *sourceSearchRoot) close() error {
	if r == nil || r.text == nil {
		return nil
	}
	var dirsErr error
	if r.text.grouped {
		dirsErr = r.text.closeDirectories(0)
	}
	identityErr := r.validate()
	closeErr := r.text.handle.Close()
	return errors.Join(dirsErr, identityErr, closeErr)
}

func sourceSearchMovedError(err error) bool {
	return errors.Is(err, errPhysicalFileMoved) || errors.Is(err, os.ErrNotExist)
}

// sourceSearchAliasWithinRoot reports whether a symlink-resolved path is
// strictly beneath the checkout root. It keeps main's case-sensitive lexical
// containment, which pathWithinFold cannot provide on Darwin; resolved paths
// are already cleaned by pathguard.EvalLinks.
func sourceSearchAliasWithinRoot(canonical, resolved string) bool {
	resolved = filepath.Clean(resolved)
	canonical = filepath.Clean(canonical)
	return resolved != canonical && pathContainedIn(resolved, canonical)
}

// readProvisional performs the one initial read of a physical checkout file.
// The returned bytes and proof are provisional until verify succeeds.
func (r *sourceSearchRoot) readProvisional(ctx context.Context, rel string, expectedSize, maxBytes int64) ([]byte, sourceSearchProof, error) {
	if err := runSourceSearchHook(ctx, sourceSearchStageBeforeProvisionalRead, rel); err != nil {
		return nil, sourceSearchProof{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, sourceSearchProof{}, err
	}
	relOS := filepath.FromSlash(rel)
	if !filepath.IsLocal(relOS) || relOS == "." {
		return nil, sourceSearchProof{}, fmt.Errorf("source search path is not a local file: %q", rel)
	}
	stamps, parent, legacy, err := r.text.walk(ctx, relOS, nil)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	if legacy {
		raw, proof, err := r.readAliasProvisional(ctx, relOS, expectedSize, maxBytes)
		if err != nil {
			return nil, sourceSearchProof{}, err
		}
		if err := runSourceSearchHook(ctx, sourceSearchStageAfterProvisionalRead, rel); err != nil {
			return nil, sourceSearchProof{}, err
		}
		return raw, proof, nil
	}
	leaf := stamps[len(stamps)-1]
	if !leaf.info.Mode().IsRegular() {
		return nil, sourceSearchProof{}, fmt.Errorf("physical evidence requires a regular file, got %s", leaf.info.Mode().Type())
	}
	if maxBytes > 0 && leaf.info.Size() > maxBytes {
		return nil, sourceSearchProof{}, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	if leaf.info.Size() != expectedSize {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	f, err := openRootPhysicalEvidenceFile(parent, filepath.Base(relOS))
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	raw, proof, err := readProvisionalDescriptor(ctx, f, leaf.info, expectedSize, maxBytes)
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	proof.pathStamps = stamps
	proof.resolvedPath = filepath.Join(r.canonical, relOS)
	if err := runSourceSearchHook(ctx, sourceSearchStageAfterProvisionalRead, rel); err != nil {
		return nil, sourceSearchProof{}, err
	}
	return raw, proof, nil
}

func readProvisionalDescriptor(ctx context.Context, f *os.File, leaf os.FileInfo, expectedSize, maxBytes int64) ([]byte, sourceSearchProof, error) {
	before, err := f.Stat()
	if err != nil {
		return nil, sourceSearchProof{}, fmt.Errorf("could not stat physical file: %w", err)
	}
	if !before.Mode().IsRegular() {
		return nil, sourceSearchProof{}, fmt.Errorf("physical evidence requires a regular file, got %s", before.Mode().Type())
	}
	if !samePhysicalFileVersion(leaf, before) {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	if maxBytes > 0 && before.Size() > maxBytes {
		return nil, sourceSearchProof{}, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	if before.Size() != expectedSize {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	raw, err := readExactBoundedContext(ctx, f, expectedSize, maxBytes)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, sourceSearchProof{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, sourceSearchProof{}, fmt.Errorf("could not restat physical file: %w", err)
	}
	if !samePhysicalFileVersion(before, after) || int64(len(raw)) != after.Size() {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	return raw, sourceSearchProof{
		size:   int64(len(raw)),
		digest: sha256.Sum256(raw),
		info:   after,
	}, nil
}

// readExactBoundedContext reads exactly expectedSize bytes while checking the
// context between chunks. A handle that grew is bounded by maxBytes and
// reported as a moving file; a file over the shared bound stays a budget error.
func readExactBoundedContext(ctx context.Context, f *os.File, expectedSize, maxBytes int64) ([]byte, error) {
	if expectedSize < 0 {
		return nil, errPhysicalFileMoved
	}
	if maxBytes > 0 && expectedSize > maxBytes {
		return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	capacity := expectedSize + 1
	if capacity > int64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	buf := make([]byte, 0, int(capacity))
	const chunk = 32 << 10
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		space := cap(buf) - len(buf)
		if space > chunk {
			space = chunk
		}
		if space == 0 {
			space = 1
		}
		n, readErr := f.Read(buf[len(buf) : len(buf)+space])
		if n > 0 {
			buf = buf[:len(buf)+n]
			if maxBytes > 0 && int64(len(buf)) > maxBytes {
				return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
			}
			if int64(len(buf)) > expectedSize {
				return nil, errPhysicalFileMoved
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	if int64(len(buf)) != expectedSize {
		return nil, errPhysicalFileMoved
	}
	return buf, nil
}

func (r *sourceSearchRoot) readAliasProvisional(ctx context.Context, relOS string, expectedSize, maxBytes int64) ([]byte, sourceSearchProof, error) {
	if err := r.validate(); err != nil {
		return nil, sourceSearchProof{}, err
	}
	abs := filepath.Join(r.root, relOS)
	linkInfo, err := os.Lstat(abs)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	if !linkInfo.Mode().IsRegular() && linkInfo.Mode()&os.ModeSymlink == 0 {
		return nil, sourceSearchProof{}, fmt.Errorf("physical evidence requires a regular file, got %s", linkInfo.Mode().Type())
	}
	resolvedBefore, err := pathguard.EvalLinks(abs)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	if !sourceSearchAliasWithinRoot(r.canonical, resolvedBefore) {
		return nil, sourceSearchProof{}, fmt.Errorf("source search resolved path escapes selected checkout")
	}
	f, err := openPhysicalEvidenceFile(abs)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	before, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, sourceSearchProof{}, fmt.Errorf("could not stat physical file: %w", statErr)
	}
	if !before.Mode().IsRegular() {
		_ = f.Close()
		return nil, sourceSearchProof{}, fmt.Errorf("physical evidence requires a regular file, got %s", before.Mode().Type())
	}
	if maxBytes > 0 && before.Size() > maxBytes {
		_ = f.Close()
		return nil, sourceSearchProof{}, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	if before.Size() != expectedSize {
		_ = f.Close()
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	raw, readErr := readExactBoundedContext(ctx, f, expectedSize, maxBytes)
	after, statErr := f.Stat()
	closeErr := f.Close()
	if readErr != nil {
		return nil, sourceSearchProof{}, readErr
	}
	if statErr != nil {
		return nil, sourceSearchProof{}, fmt.Errorf("could not restat physical file: %w", statErr)
	}
	if closeErr != nil {
		return nil, sourceSearchProof{}, closeErr
	}
	if !samePhysicalFileVersion(before, after) || int64(len(raw)) != after.Size() {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	pathInfo, err := os.Stat(abs)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	resolvedAfter, err := pathguard.EvalLinks(abs)
	if err != nil {
		return nil, sourceSearchProof{}, err
	}
	if !sourceSearchAliasWithinRoot(r.canonical, resolvedAfter) {
		return nil, sourceSearchProof{}, fmt.Errorf("source search resolved path escapes selected checkout")
	}
	if filepath.Clean(resolvedBefore) != filepath.Clean(resolvedAfter) || !samePhysicalFileVersion(after, pathInfo) {
		return nil, sourceSearchProof{}, errPhysicalFileMoved
	}
	if err := r.validate(); err != nil {
		return nil, sourceSearchProof{}, err
	}
	return raw, sourceSearchProof{
		size:         int64(len(raw)),
		digest:       sha256.Sum256(raw),
		info:         after,
		resolvedPath: resolvedAfter,
		alias:        true,
	}, nil
}

// verify reopens the confined path independently, checks descriptor and path
// identity/version around a streaming SHA-256, and confirms the exact length
// and digest of the provisional bytes with one reusable scratch buffer.
func (r *sourceSearchRoot) verify(ctx context.Context, rel string, proof sourceSearchProof, scratch []byte) error {
	if err := runSourceSearchHook(ctx, sourceSearchStageBeforeVerifyRead, rel); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	relOS := filepath.FromSlash(rel)
	if proof.alias {
		return r.verifyAlias(ctx, relOS, proof, scratch)
	}
	if len(proof.pathStamps) == 0 {
		return errPhysicalFileMoved
	}
	f, err := openRootPhysicalEvidenceFile(r.text.handle, relOS)
	if err != nil {
		return err
	}
	err = verifyDescriptor(ctx, f, proof, scratch)
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	checked, _, legacy, err := r.text.walk(ctx, relOS, proof.pathStamps)
	if err != nil {
		return err
	}
	if legacy {
		return errPhysicalFileMoved
	}
	if !samePhysicalFileVersion(proof.info, checked[len(checked)-1].info) {
		return errPhysicalFileMoved
	}
	if filepath.Clean(proof.resolvedPath) != filepath.Clean(filepath.Join(r.canonical, relOS)) {
		return errPhysicalFileMoved
	}
	return nil
}

func verifyDescriptor(ctx context.Context, f *os.File, proof sourceSearchProof, scratch []byte) error {
	before, err := f.Stat()
	if err != nil {
		return fmt.Errorf("could not stat physical file: %w", err)
	}
	if !before.Mode().IsRegular() {
		return fmt.Errorf("physical evidence requires a regular file, got %s", before.Mode().Type())
	}
	if !samePhysicalFileVersion(proof.info, before) {
		return errPhysicalFileMoved
	}
	digest, size, err := streamSHA256Bounded(ctx, f, scratch, proof.size)
	if err != nil {
		return err
	}
	if size != proof.size || digest != proof.digest {
		return errPhysicalFileMoved
	}
	after, err := f.Stat()
	if err != nil {
		return fmt.Errorf("could not restat physical file: %w", err)
	}
	if !samePhysicalFileVersion(before, after) {
		return errPhysicalFileMoved
	}
	return nil
}

func streamSHA256Bounded(ctx context.Context, f *os.File, scratch []byte, expectedSize int64) ([sha256.Size]byte, int64, error) {
	var zero [sha256.Size]byte
	if len(scratch) == 0 {
		scratch = make([]byte, 32<<10)
	}
	hasher := sha256.New()
	var total int64
	limit := expectedSize + 1
	stalled := 0
	for total < limit {
		if err := ctx.Err(); err != nil {
			return zero, total, err
		}
		want := int64(len(scratch))
		if remain := limit - total; remain < want {
			want = remain
		}
		n, readErr := f.Read(scratch[:want])
		if n > 0 {
			_, _ = hasher.Write(scratch[:n])
			total += int64(n)
			stalled = 0
		} else if readErr == nil {
			stalled++
			if stalled >= 100 {
				return zero, total, io.ErrNoProgress
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return zero, total, readErr
		}
	}
	var sum [sha256.Size]byte
	copy(sum[:], hasher.Sum(nil))
	return sum, total, nil
}

func (r *sourceSearchRoot) verifyAlias(ctx context.Context, relOS string, proof sourceSearchProof, scratch []byte) error {
	if !proof.alias {
		return errPhysicalFileMoved
	}
	if err := r.validate(); err != nil {
		return err
	}
	abs := filepath.Join(r.root, relOS)
	if _, err := os.Lstat(abs); err != nil {
		return err
	}
	resolvedBefore, err := pathguard.EvalLinks(abs)
	if err != nil {
		return err
	}
	if !sourceSearchAliasWithinRoot(r.canonical, resolvedBefore) {
		return fmt.Errorf("source search resolved path escapes selected checkout")
	}
	if filepath.Clean(resolvedBefore) != filepath.Clean(proof.resolvedPath) {
		return errPhysicalFileMoved
	}
	f, err := openPhysicalEvidenceFile(abs)
	if err != nil {
		return err
	}
	verifyErr := verifyDescriptor(ctx, f, proof, scratch)
	closeErr := f.Close()
	if verifyErr != nil {
		return verifyErr
	}
	if closeErr != nil {
		return closeErr
	}
	pathInfo, err := os.Stat(abs)
	if err != nil {
		return err
	}
	resolvedAfter, err := pathguard.EvalLinks(abs)
	if err != nil {
		return err
	}
	if !sourceSearchAliasWithinRoot(r.canonical, resolvedAfter) {
		return fmt.Errorf("source search resolved path escapes selected checkout")
	}
	if filepath.Clean(resolvedAfter) != filepath.Clean(proof.resolvedPath) || !samePhysicalFileVersion(proof.info, pathInfo) {
		return errPhysicalFileMoved
	}
	return r.validate()
}
