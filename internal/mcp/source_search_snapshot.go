package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
)

const sourceSearchMaxFiles = 20000
const sourceSearchMaxBytes = 128 << 20
const sourceSearchVerifyScratch = 32 << 10

var errSourceSnapshotMoved = errors.New("source search scope changed while being sampled")

type sourceSearchFile struct {
	path     string
	abs      string
	content  []byte
	proof    sourceSearchProof
	overlay  bool
	verified bool
}

type sourceSearchInventoryEntry struct {
	path    string
	size    int64
	overlay bool
}

type sourceSearchInventory struct {
	files      []sourceSearchInventoryEntry
	overlays   map[string]sourceSearchFile
	totalBytes int64
}

type sourceSearchCorpus struct {
	files    []sourceSearchFile
	bytes    int64
	excluded bool
}

// Verification covers snapshot bytes. Only a nonempty, finished search of
// eligible files can turn a zero result into evidence of absence.
func (c *sourceSearchCorpus) evidence(scanned int, incomplete string) map[string]any {
	coverage := incomplete
	if coverage == "" {
		switch {
		case c.excluded:
			coverage = "excluded_by_policy"
		case scanned == 0:
			coverage = "no_eligible_files"
		default:
			coverage = "complete"
		}
	}
	verified := false
	for _, file := range c.files {
		if file.verified {
			verified = true
			break
		}
	}
	return map[string]any{
		"verified": verified, "files_scanned": scanned,
		"corpus_complete": coverage == "complete", "coverage": coverage,
	}
}

func (s *Server) sourceSearchIndexer(view *requestView) *indexer.Indexer {
	if s.multiIndexer != nil {
		return s.multiIndexer.GetIndexer(view.sourceRepoPrefix)
	}
	return s.indexer
}

func (s *Server) validateSourceCheckoutIdentity(ctx context.Context, view *requestView) error {
	if view != nil && view.sourceRootInfo != nil {
		info, err := indexer.SourceRootFileInfo(view.viewRoot)
		resolved, resolveErr := pathguard.EvalLinks(view.viewRoot)
		if err != nil || resolveErr != nil || !os.SameFile(view.sourceRootInfo, info) || filepath.Clean(resolved) != filepath.Clean(view.sourceResolvedRoot) {
			return sourceCheckoutRootChangedError()
		}
	}
	if view == nil || view.rider == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return nil
	}
	checkout, found, err := s.materializer.Catalog.GetCheckout(ctx, view.rider.CheckoutID)
	if err != nil {
		return err
	}
	if !found || checkout.State != store_sqlite.CheckoutStateReady || checkout.Incarnation != view.sourceCheckoutIncarnation || filepath.Clean(checkout.RootPath) != filepath.Clean(view.viewRoot) {
		return graphview.NewViewError(graphview.CodeCheckoutInaccessible, "source checkout identity changed while reading")
	}
	return s.checkoutInSessionScope(ctx, checkout)
}

type sourceSearchDomain struct {
	idx      *indexer.Indexer
	allow    func(string) bool
	allowDir func(string) bool
	target   string
}

func (s *Server) sourceSearchDomainFor(view *requestView, pathFilters []string, resolved ResolvedScope) (*sourceSearchDomain, error) {
	idx := s.sourceSearchIndexer(view)
	if idx == nil {
		return nil, fmt.Errorf("source search has no owning indexer")
	}
	if len(resolved.RepoAllow) > 0 && !resolved.RepoAllow[view.sourceRepoPrefix] {
		return nil, fmt.Errorf("source search domain is outside the selected checkout")
	}
	if (resolved.WorkspaceID != "" && resolved.WorkspaceID != idx.WorkspaceID()) || (resolved.ProjectID != "" && resolved.ProjectID != idx.ProjectID()) {
		return nil, fmt.Errorf("source search domain is outside the selected checkout")
	}
	normalized := normalizePathPrefixes(pathFilters)
	// A union of prefixes is not evidence that any single exclusion accounts
	// for the whole scope. Absolute paths can also refer to separate grants.
	var target string
	if len(pathFilters) == 1 && len(normalized) == 1 && len(normalized[0]) <= maxGlobBytes && filepath.IsLocal(pathFilters[0]) {
		target = strings.TrimPrefix(normalized[0], view.sourceRepoPrefix+"/")
		if filepath.ToSlash(filepath.Clean(target)) != target {
			target = ""
		}
	}
	prefixes := expandPathPrefixesWithRepos(normalized, []string{view.sourceRepoPrefix})
	allow := func(rel string) bool {
		path := rel
		if view.sourceRepoPrefix != "" {
			path = view.sourceRepoPrefix + "/" + rel
		}
		return len(prefixes) == 0 || pathMatchesAnyPrefix(path, prefixes)
	}
	allowDir := func(rel string) bool {
		if len(prefixes) == 0 {
			return true
		}
		path := sourceSearchGraphPath(view, rel)
		if pathMatchesAnyPrefix(path, prefixes) {
			return true
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(prefix, path+"/") {
				return true
			}
		}
		return false
	}
	return &sourceSearchDomain{idx: idx, allow: allow, allowDir: allowDir, target: target}, nil
}

type sourceSearchDeadlineKey struct{}

func withSourceSearchDeadline(ctx context.Context, deadline time.Time) context.Context {
	if deadline.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, sourceSearchDeadlineKey{}, deadline)
}

// sourceSearchDeadline returns when reading the files of a source search ends,
// and whether the caller asked for that bound rather than getting the default.
func (s *Server) sourceSearchDeadline(now time.Time, ctx context.Context, view *requestView) (time.Time, bool) {
	if deadline, ok := ctx.Value(sourceSearchDeadlineKey{}).(time.Time); ok && !deadline.IsZero() {
		return deadline, false
	}
	if view != nil && view.freshness != nil && !view.freshness.deadline.IsZero() {
		return view.freshness.deadline, true
	}
	if ctx != nil {
		if deadline, ok := ctx.Value(freshSymbolDeadlineKey{}).(time.Time); ok && !deadline.IsZero() {
			return deadline, true
		}
	}
	deadline, requested := now.Add(freshnessDefaultWait), false
	if view != nil && view.sourceRequestFreshness.hasDeadline {
		deadline, requested = view.sourceRequestFreshness.deadline, true
	}
	// The freshness wait helper reserves transportDeadlineMargin for the
	// response. A source scan does not consult that wait; clamping its
	// ceiling by the margin turns a short caller deadline into an already
	// expired scan.
	if ctx != nil {
		if bound, ok := ctx.Deadline(); ok && bound.Before(deadline) {
			deadline = bound
		}
	}
	return deadline, requested
}

// sourceSearchSnapshot proves the complete admitted path scope, including new
// files and overlay additions/tombstones. It never treats old postings or a
// list of returned hits as a completeness proof. A moving scope retries inside
// the original absolute budget; resource/read errors make no complete claim.
func (s *Server) sourceSearchSnapshot(ctx context.Context, view *requestView, pathFilters []string, resolved ResolvedScope) (*sourceSearchCorpus, error) {
	domain, err := s.sourceSearchDomainFor(view, pathFilters, resolved)
	if err != nil {
		return nil, err
	}
	return s.sampleSourceSearchDomain(ctx, view, domain)
}

// sourceSearchSnapshotOf is sourceSearchSnapshot for the named files alone. A
// file that is gone, excluded or outside the scope is left out.
func (s *Server) sourceSearchSnapshotOf(ctx context.Context, view *requestView, files map[string]bool, pathFilters []string, resolved ResolvedScope) (*sourceSearchCorpus, error) {
	if len(files) == 0 {
		return &sourceSearchCorpus{}, nil
	}
	domain, err := s.sourceSearchDomainFor(view, pathFilters, resolved)
	if err != nil {
		return nil, err
	}
	dirs := make(map[string]bool)
	for file := range files {
		for at := strings.LastIndexByte(file, '/'); at > 0 && !dirs[file[:at]]; at = strings.LastIndexByte(file[:at], '/') {
			dirs[file[:at]] = true
		}
	}
	inScope := domain.allow
	domain.allow = func(rel string) bool { return files[rel] && inScope(rel) }
	domain.allowDir = func(rel string) bool { return dirs[rel] }
	domain.target = "" // no single spelling stands for this scope
	return s.sampleSourceSearchDomain(ctx, view, domain)
}

func (s *Server) sampleSourceSearchDomain(ctx context.Context, view *requestView, domain *sourceSearchDomain) (*sourceSearchCorpus, error) {
	deadline, _ := s.sourceSearchDeadline(time.Now(), ctx, view)
	scanCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		corpus, err := s.sampleSourceSearchSnapshot(scanCtx, view, domain.idx, domain.allow, domain.allowDir, domain.target)
		if !errors.Is(err, errSourceSnapshotMoved) {
			return corpus, err
		}
		if err := waitFreshnessRetry(scanCtx, deadline); err != nil {
			return nil, err
		}
	}
}

func (s *Server) sourceSearchPatterns(view *requestView) []string {
	if s.configManager == nil {
		return nil
	}
	return s.configManager.EffectiveExcludeForRoot(view.sourceRepoPrefix, view.viewRoot)
}

func (s *Server) sourceSearchInventory(ctx context.Context, view *requestView, walkRoot string, idx *indexer.Indexer, allow, allowDir func(string) bool, patterns []string) (*sourceSearchInventory, error) {
	if walkRoot == "" {
		walkRoot = view.viewRoot
	}
	entries, err := idx.CurrentSourceSearchFileEntries(ctx, walkRoot, allow, allowDir, sourceSearchMaxFiles, patterns)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errSourceSnapshotMoved
		}
		return nil, err
	}
	effective := make(map[string]int64, len(entries))
	for _, entry := range entries {
		effective[entry.Path] = entry.Size
	}
	overlays := make(map[string]sourceSearchFile)
	if snapshot, ok := overlayRequestSnapshotFromContext(ctx); ok && snapshot != nil {
		for _, file := range snapshot.files {
			abs, err := s.resolveOverlayRequestAbsPath(ctx, file.Path)
			if err != nil {
				return nil, err
			}
			if !requestViewPathRoot(ctx).contains(abs) {
				continue
			}
			rel, err := filepath.Rel(view.viewRoot, abs)
			if err != nil {
				return nil, err
			}
			rel = filepath.ToSlash(rel)
			if !allow(rel) {
				continue
			}
			delete(effective, rel)
			if file.Deleted {
				continue
			}
			content := []byte(file.Content)
			if !idx.AdmitSourceSearchBuffer(ctx, view.viewRoot, abs, content, patterns) {
				continue
			}
			// Overlay BaseSHA must be tied to verified bytes, not a separate stat.
			if expected := normalizeExpectedSHA(file.BaseSHA); expected != "" {
				disk, evidence, err := readPhysicalFileEvidenceBounded(abs, sourceSearchMaxBytes)
				if err != nil {
					return nil, err
				}
				if !requestViewPathRoot(ctx).contains(evidence.resolvedPath) || gitBlobSHA(disk) != expected {
					return nil, fmt.Errorf("overlay drift: %s", rel)
				}
			}
			overlays[rel] = sourceSearchFile{
				path: rel, abs: abs, content: content, overlay: true,
				proof: sourceSearchProof{size: int64(len(content)), overlay: true},
			}
			effective[rel] = int64(len(content))
		}
	}
	paths := make([]string, 0, len(effective))
	for path := range effective {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	if len(paths) > sourceSearchMaxFiles {
		return nil, fmt.Errorf("%w: admitted file bound", indexer.ErrSourceSearchBudget)
	}
	files := make([]sourceSearchInventoryEntry, 0, len(paths))
	var total int64
	for _, path := range paths {
		size := max(effective[path], 0)
		if size > sourceSearchMaxBytes || total > sourceSearchMaxBytes-size {
			return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
		}
		total += size
		_, isOverlay := overlays[path]
		files = append(files, sourceSearchInventoryEntry{path: path, size: size, overlay: isOverlay})
	}
	return &sourceSearchInventory{files: files, overlays: overlays, totalBytes: total}, nil
}

func (s *Server) sampleSourceSearchSnapshot(ctx context.Context, view *requestView, idx *indexer.Indexer, allow, allowDir func(string) bool, target string) (*sourceSearchCorpus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := s.openSourceSearchRoot(ctx, view)
	if err != nil {
		return nil, err
	}
	corpus, sampleErr := s.sampleSourceSearchSnapshotAttempt(ctx, view, idx, allow, allowDir, target, root)
	closeErr := root.close()
	if closeErr != nil {
		if errors.Is(closeErr, graphview.ErrCheckoutInaccessible) {
			return nil, closeErr
		}
		if sampleErr == nil {
			switch {
			case errors.Is(closeErr, context.Canceled), errors.Is(closeErr, context.DeadlineExceeded):
				return nil, closeErr
			case sourceSearchMovedError(closeErr):
				return nil, errSourceSnapshotMoved
			default:
				return nil, closeErr
			}
		}
	}
	return corpus, sampleErr
}

func (s *Server) classifySourceSearchError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSourceSnapshotMoved) {
		return err
	}
	if errors.Is(err, errSourceSearchCutoff) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, indexer.ErrSourceSearchBudget) || errors.Is(err, graphview.ErrCheckoutInaccessible) {
		return err
	}
	if sourceSearchMovedError(err) {
		return errSourceSnapshotMoved
	}
	return fmt.Errorf("source search verification: %w", err)
}

func (s *Server) sampleSourceSearchSnapshotAttempt(ctx context.Context, view *requestView, idx *indexer.Indexer, allow, allowDir func(string) bool, target string, root *sourceSearchRoot) (*sourceSearchCorpus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := runSourceSearchHook(ctx, sourceSearchStageBeforeInventory, ""); err != nil {
		return nil, s.classifySourceSearchError(err)
	}
	first, err := s.sourceSearchInventory(ctx, view, root.canonical, idx, allow, allowDir, s.sourceSearchPatterns(view))
	if err != nil {
		return nil, s.classifySourceSearchError(err)
	}
	files := make([]sourceSearchFile, 0, len(first.files))
	var total int64
	for _, entry := range first.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.overlay {
			file := first.overlays[entry.path]
			if total > sourceSearchMaxBytes-int64(len(file.content)) {
				return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
			}
			total += int64(len(file.content))
			files = append(files, file)
			continue
		}
		if total >= sourceSearchMaxBytes {
			return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
		}
		abs := filepath.Join(view.viewRoot, filepath.FromSlash(entry.path))
		raw, proof, err := root.readProvisional(ctx, entry.path, entry.size, sourceSearchMaxBytes-total)
		if err != nil {
			return nil, s.classifySourceSearchError(err)
		}
		files = append(files, sourceSearchFile{path: entry.path, abs: abs, content: raw, proof: proof})
		total += int64(len(raw))
		if total > sourceSearchMaxBytes {
			return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := runSourceSearchHook(ctx, sourceSearchStageBeforeSecondInventory, ""); err != nil {
		return nil, s.classifySourceSearchError(err)
	}
	patterns := s.sourceSearchPatterns(view)
	second, err := s.sourceSearchInventory(ctx, view, root.canonical, idx, allow, allowDir, patterns)
	if err != nil {
		return nil, s.classifySourceSearchError(err)
	}
	if !sourceSearchInventorySameScope(first, second) {
		return nil, errSourceSnapshotMoved
	}
	for i := range files {
		if !files[i].overlay {
			continue
		}
		// The second walk already re-applied admission, precedence and any
		// BaseSHA check for the pinned overlay.
		files[i].verified = true
	}
	scratch := make([]byte, sourceSearchVerifyScratch)
	for i := range files {
		if files[i].overlay {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := root.verify(ctx, files[i].path, files[i].proof, scratch); err != nil {
			return nil, s.classifySourceSearchError(err)
		}
		files[i].verified = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		return nil, err
	}
	excluded := len(files) == 0 && target != "" && idx.SourceSearchPolicyExcludes(view.viewRoot, target, patterns)
	return &sourceSearchCorpus{
		files: files, bytes: total, excluded: excluded,
	}, nil
}

func sourceSearchInventorySameScope(a, b *sourceSearchInventory) bool {
	if len(a.files) != len(b.files) {
		return false
	}
	for i := range a.files {
		left, right := a.files[i], b.files[i]
		if left.path != right.path || left.overlay != right.overlay || left.size != right.size {
			return false
		}
	}
	for path, left := range a.overlays {
		right, ok := b.overlays[path]
		if !ok || string(left.content) != string(right.content) {
			return false
		}
	}
	return true
}

func sourceSearchGraphPath(view *requestView, path string) string {
	if view.sourceRepoPrefix == "" {
		return path
	}
	return strings.TrimSuffix(view.sourceRepoPrefix, "/") + "/" + path
}
