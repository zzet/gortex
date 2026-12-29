package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/zeebo/blake3"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/elide"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/secretredact"
	"github.com/zzet/gortex/internal/tokens"
)

// errPathUnresolved is returned when a relative path cannot be anchored to any
// indexed repo. Callers should surface this as a clear error rather than letting
// os.Open resolve it against the daemon process CWD, which is unrelated to any
// repo and silently produces wrong results.
var errPathUnresolved = errors.New("path is not absolute and no indexed repo could anchor it")

// errPathEscape is returned when a relative or repo-prefixed path resolves
// outside the anchor repo's root via `..` traversal. Absolute paths bypass
// this check by design — agents that hand over an absolute path are
// responsible for the location.
var errPathEscape = errors.New("relative path escapes the indexed repo root")

// errPathRepoLoading replaces errPathEscape while warmup has yet to admit the
// configured repository, or its linked worktree, that holds the path.
var errPathRepoLoading = errors.New("repository is still loading")

// errPathAmbiguousCheckout is returned when an unrouted path resolves to
// existing files in both the main checkout and a linked worktree. Silently
// preferring main here is the 2026-09-24 live incident: an unrouted mutation
// landed in the main checkout while a ready worktree also carried the file.
var errPathAmbiguousCheckout = errors.New("path exists in more than one active checkout; specify an explicit view")

// resolveFilePath turns a user-supplied path into the absolute filesystem
// path the write should target. Accepts:
//   - absolute paths (still confined: refused if outside every repo root)
//   - repo-prefixed paths (e.g. "gortex/internal/foo.go" in multi-repo mode)
//   - repo-prefixed paths into a sibling linked worktree, read from the session directory
//   - unambiguous paths starting with a tracked folder in the session directory
//   - paths relative to the single indexer's root (single-repo mode only)
//
// Returns the absolute path, the repo-relative form for session
// bookkeeping, and an error sentinel describing WHY the input was
// rejected when one of the rejection paths fires:
//
//   - errPathUnresolved — empty input, missing indexer, or a multi-repo
//     bare-relative path that doesn't match any registered prefix
//     (no implicit "primary repo", so the daemon refuses to fall
//     through to its process CWD).
//   - errPathEscape — any input (relative, repo-prefixed, or absolute)
//     whose resolved location lands outside every indexed repo root,
//     whether via `..` segments, an out-of-root absolute path, or a
//     symlink that points out. Catches `../../etc/passwd` and
//     `/etc/passwd` style attempts at the boundary instead of letting
//     them silently land on system files.
//
// Both relative and absolute inputs are confined to the indexed
// repository roots: an absolute path that points outside every root is
// refused, not honoured. See the confinement guard at the top of the body.
//
// ctx decides which checkout a resolved repo-relative path lands in: a request
// routed to a worktree view reads that checkout's working copy, every other
// request the canonical one. An absolute input names a location outright and is
// never moved between checkouts.
// Exception: a prefixed path into a sibling linked worktree resolves from the session directory.
func (s *Server) resolveFilePath(ctx context.Context, rawPath string) (absPath, relPath string, err error) {
	// Post-resolution confinement (the SECURITY.md "confined to indexed
	// repository roots" invariant): whatever path the body resolves below —
	// relative or absolute — is refused if its real, symlink-resolved
	// location falls outside every indexed repository root. This is the
	// central choke point; no caller, read or write, may bypass it. It is a
	// no-op for control clients that have no known roots (the same posture
	// guardSymlinkWithinRepo takes on the read path).
	activeView := requestViewPathRoot(ctx)
	if requestReadsCommittedTree(ctx) {
		activeView = viewPathRoot{}
	}
	defer func() {
		if err != nil {
			return
		}
		if activeView.root != "" {
			err = s.guardViewPathConfinement(ctx, absPath)
		} else {
			err = s.guardSymlinkWithinRepo(ctx, absPath)
		}
		if err != nil {
			absPath, relPath = "", ""
		}
	}()
	if rawPath == "" {
		return "", "", fmt.Errorf("%w: path is empty", errPathUnresolved)
	}

	if filepath.IsAbs(rawPath) {
		if requestReadsCommittedTree(ctx) {
			return "", "", errViewHasNoWorkingCopy
		}
		abs := filepath.Clean(rawPath)
		if pathguard.IsNetworkOrDevicePath(abs) {
			if err := refuseUnrootedNetworkPath(s.guardRepoRoots(ctx), true, abs); err != nil {
				return "", "", err
			}
		}
		// Compute the graph spelling lexically on the common path. The
		// deferred check still resolves links before releasing either path.
		if activeView.root != "" && pathContainedIn(abs, activeView.root) {
			rel, _ := filepath.Rel(activeView.root, abs)
			return abs, joinRepoPrefix(activeView.repoPrefix, filepath.ToSlash(rel)), nil
		}
		return abs, s.repoRelativeForRequest(ctx, abs), nil
	}

	if activeView.root != "" && (s.multiIndexer != nil || s.indexer != nil) {
		abs, rel, foreign, err := s.resolveViewRelativePath(ctx, activeView, rawPath)
		if err != nil || foreign == "" {
			return abs, rel, err
		}
		rawPath = foreign
	}

	if s.multiIndexer != nil {
		slashRaw := filepath.ToSlash(rawPath)
		prefix := matchedRepoPrefix(s.multiIndexer, slashRaw)
		if prefix == "" {
			// Infer bare paths only within the session's workspace.
			var inferredRepos multiRepoLookup = s.multiIndexer
			if allowed, bound := s.sessionWorkspaceRepoSet(ctx); bound {
				prefixes := make([]string, 0, len(allowed))
				for _, candidate := range s.multiIndexer.RepoPrefixes() {
					if allowed[candidate] {
						prefixes = append(prefixes, candidate)
					}
				}
				inferredRepos = filePathRepoScope{s.multiIndexer, prefixes}
			}
			if abs, rel, ok, err := s.workspaceFolderPath(ctx, inferredRepos, rawPath); ok {
				return abs, rel, err
			}
			if soleRepo, root, ok := soleTrackedRepo(inferredRepos); ok {
				abs := filepath.Clean(filepath.Join(root, rawPath))
				if !pathContainedIn(abs, root) {
					return "", "", fmt.Errorf("%w: %q resolves to %q, outside repo root %q", errPathEscape, rawPath, abs, root)
				}
				var rootErr error
				// An inferred repo is not an explicit checkout choice. Refuse
				// ambiguity: otherwise an unprefixed edit can silently land in
				// main when a linked worktree also has the file (2026-09-24).
				abs, rootErr = s.checkoutRootedPath(ctx, abs, root, soleRepo, true)
				if rootErr != nil {
					return "", "", rootErr
				}
				// Return the graph spelling, not the caller's bare path, or
				// downstream lookups report file_not_indexed for indexed bytes.
				return abs, soleRepo + "/" + rawPath, nil
			}
			// Several repos: only one existing match can disambiguate a bare
			// path. A new file needs an explicit prefix, never the daemon cwd.
			abs, rel, matches, anchorErr := anchorUnprefixedExisting(inferredRepos, activeView, rawPath)
			if anchorErr != nil {
				return "", "", anchorErr
			}
			if matches == 1 {
				return abs, rel, nil
			} else if matches > 1 {
				return "", "", fmt.Errorf("%w: path %q names a file in multiple tracked repos; prefix it with one of: %s/",
					errPathUnresolved, rawPath, strings.Join(inferredRepos.RepoPrefixes(), "/, "))
			}
			return "", "", fmt.Errorf("%w: path %q does not start with a known repo prefix; expected one of: %s/, or an absolute path",
				errPathUnresolved, rawPath, strings.Join(inferredRepos.RepoPrefixes(), "/, "))
		}
		root, ok := s.multiIndexer.RepoRoot(prefix)
		if !ok {
			return "", "", fmt.Errorf("%w: repo prefix %q has no root path", errPathUnresolved, prefix)
		}
		// Tracked prefixes are graph identity. The old stat-based collision
		// check could turn api/handlers.go into api/api/handlers.go when the
		// repo also had an api directory. Only worktree aliases need that check.
		abs := filepath.Clean(filepath.Join(root, strings.TrimPrefix(slashRaw, prefix+"/")))
		if !pathContainedIn(abs, root) {
			return "", "", fmt.Errorf("%w: %q resolves to %q, outside repo root %q", errPathEscape, rawPath, abs, root)
		}
		if !requestViewPathRoot(ctx).serves(prefix) {
			if literal, ok := siblingCheckoutPath(ctx, rawPath, prefix, abs, root); ok {
				return literal, s.repoRelative(literal), nil
			}
		}
		// An explicit prefix is not an inferred target: the same path in a
		// linked checkout must not prevent a deliberate primary checkout edit.
		var rootErr error
		abs, rootErr = s.checkoutRootedPath(ctx, abs, root, prefix, false)
		if rootErr != nil {
			return "", "", rootErr
		}
		return abs, slashRaw, nil
	}

	if s.indexer != nil {
		if root := s.indexer.RootPath(); root != "" {
			abs := filepath.Clean(filepath.Join(root, rawPath))
			if !pathContainedIn(abs, root) {
				return "", "", fmt.Errorf("%w: %q resolves to %q, outside repo root %q", errPathEscape, rawPath, abs, root)
			}
			return activeView.rooted(abs, root), rawPath, nil
		}
	}

	return "", "", fmt.Errorf("%w: no indexer is attached and path %q is not absolute", errPathUnresolved, rawPath)
}

type existingReadKey struct{}

// resolveReadPath is resolveFilePath for a call that only reads the file. A folder of the same name in another
// repository can't redirect a read, so it makes the path ambiguous only if the file is there too, or may be.
func (s *Server) resolveReadPath(ctx context.Context, rawPath string) (absPath, relPath string, err error) {
	return s.resolveFilePath(context.WithValue(ctx, existingReadKey{}, true), rawPath)
}

// workspaceFolderPath reads an unprefixed path from the session directory, where a folder can differ from its graph name (.config, app-config).
func (s *Server) workspaceFolderPath(ctx context.Context, repos multiRepoLookup, rawPath string) (abs, rel string, ok bool, err error) {
	cwd := SessionCWDFromContext(ctx)
	if requestReadsCommittedTree(ctx) || !filepath.IsAbs(cwd) || !filepath.IsLocal(rawPath) {
		return "", "", false, nil
	}
	first, suffix, separated := strings.Cut(filepath.ToSlash(filepath.Clean(rawPath)), "/")
	if !separated {
		return "", "", false, nil
	}
	folder := ""
	for _, prefix := range repos.RepoPrefixes() {
		r, found := repos.RepoRoot(prefix)
		if !found || !pathkey.EqualPaths(filepath.Base(r), first) {
			continue
		}
		dir := filepath.Dir(r)
		if dir != cwd && !pathkey.EqualPaths(pathkey.CanonicalExistingRoot(dir), pathkey.CanonicalExistingRoot(cwd)) {
			continue
		}
		if folder != "" {
			return "", "", true, fmt.Errorf("%w: folder %q matches multiple repositories; use a repo prefix or an absolute path", errPathUnresolved, first)
		}
		folder = r
	}
	if folder == "" {
		return "", "", false, nil
	}
	literal := filepath.Join(folder, suffix)
	repo := s.multiIndexer.RepoForFile(literal)
	if repo == "" || !slices.Contains(repos.RepoPrefixes(), repo) {
		return "", "", false, nil
	}
	root, found := repos.RepoRoot(repo)
	if !found || !pathContainedIn(root, folder) || !pathContainedIn(literal, root) {
		return "", "", false, nil
	}
	_, literalErr := os.Lstat(literal)
	literalExists := literalErr == nil
	reading, _ := ctx.Value(existingReadKey{}).(bool)
	ambiguous := ""
	for _, prefix := range repos.RepoPrefixes() {
		otherRoot, found := repos.RepoRoot(prefix)
		other := filepath.Join(otherRoot, rawPath)
		if !found || other == literal {
			continue
		}
		_, otherErr := os.Lstat(other)
		otherExists := otherErr == nil
		if otherExists && !literalExists {
			return "", "", false, nil
		}
		if reading && literalExists && errors.Is(otherErr, fs.ErrNotExist) {
			continue
		}
		// An existing alias file must never turn a package write into an overwrite.
		if otherExists || isDir(filepath.Join(otherRoot, first)) {
			ambiguous = other
		}
	}
	if ambiguous != "" {
		return "", "", true, fmt.Errorf("%w: path %q can mean %q or %q; use a repo prefix or an absolute path",
			errPathUnresolved, rawPath, literal, ambiguous)
	}
	abs, err = s.checkoutRootedPath(ctx, literal, root, repo, true)
	if err != nil {
		return "", "", true, err
	}
	if abs != literal {
		return "", "", true, fmt.Errorf("%w: %q would switch from %q to %q", errPathAmbiguousCheckout, rawPath, literal, abs)
	}
	return abs, s.repoRelative(literal), true, nil
}

// siblingCheckoutPath picks the sibling linked worktree a session-relative prefixed path enters, by folder, not by file existence.
func siblingCheckoutPath(ctx context.Context, rawPath, prefix, rootJoined, root string) (string, bool) {
	cwd := SessionCWDFromContext(ctx)
	if cwd == "" {
		return "", false
	}
	base := filepath.Join(cwd, prefix)
	literal := filepath.Clean(filepath.Join(cwd, rawPath))
	if literal == rootJoined || !pathContainedIn(literal, base) {
		return "", false
	}
	// base is the repository folder, never its own sibling.
	for dir := filepath.Dir(literal); dir != base && pathContainedIn(dir, base); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		// A submodule or nested clone belongs to the checkout around it, so keep walking.
		if !indexer.ResolveWorktree(dir).IsWorktree {
			continue
		}
		return literal, sameGitFamily(dir, root)
	}
	return "", false
}

// Bare-clone worktrees each report themselves as MainRepoPath, so compare the common Git directory.
func sameGitFamily(a, b string) bool {
	common := func(p string) string {
		c := indexer.ResolveWorktree(p).GitCommonDir
		if real, err := filepath.EvalSymlinks(c); err == nil {
			return real
		}
		return filepath.Clean(c)
	}
	ca := common(a)
	return ca != "." && ca == common(b)
}

// matchedRepoPrefix returns the longest repo prefix that prefixes rawPath
// (with a "/" separator) in the multi-indexer. Used to decide which repo
// anchors a repo-prefixed path before joining with its root.
func matchedRepoPrefix(mi multiRepoLookup, rawPath string) string {
	if mi == nil || rawPath == "" {
		return ""
	}
	best := ""
	for _, prefix := range mi.RepoPrefixes() {
		if prefix == "" {
			continue
		}
		// Longest match wins so a nested repo (prefix "a/b") is chosen
		// over its parent (prefix "a") for a path under the child,
		// independent of RepoPrefixes() iteration order.
		if strings.HasPrefix(rawPath, prefix+"/") && len(prefix) > len(best) {
			best = prefix
		}
	}
	return best
}

// soleTrackedRepo returns the prefix and root of the only tracked repo, or
// ok=false when zero or several are tracked.
//
// One tracked repo is what makes an unqualified path answerable: there is
// nothing for `internal/foo.go` to be ambiguous between. Callers use it to
// anchor bare repo-relative input — including paths naming files that do not
// exist yet, which an existence check could not resolve.
func soleTrackedRepo(mi multiRepoLookup) (prefix, root string, ok bool) {
	if mi == nil {
		return "", "", false
	}
	prefixes := mi.RepoPrefixes()
	if len(prefixes) != 1 || prefixes[0] == "" {
		return "", "", false
	}
	root, ok = mi.RepoRoot(prefixes[0])
	if !ok || root == "" {
		return "", "", false
	}
	return prefixes[0], root, true
}

// multiRepoLookup is the subset of *MultiIndexer that resolveFilePath
// needs. Pulled out as an interface for testability and to keep the
// resolver decoupled from the broader MultiIndexer surface.
type multiRepoLookup interface {
	RepoPrefixes() []string
	RepoRoot(prefix string) (string, bool)
	// LinkedWorktreeRoots returns the on-disk roots of every tracked
	// linked git worktree that shares a .git common directory with the
	// checkout at the given path.
	LinkedWorktreeRoots(mainRepoPath string) []string
}

// filePathRepoScope limits inferred anchors without changing checkout-family
// resolution or explicit repository selection.
type filePathRepoScope struct {
	multiRepoLookup
	prefixes []string
}

func (scope filePathRepoScope) RepoPrefixes() []string { return scope.prefixes }

// worktreeRootedPath re-roots an edit target into the linked git
// worktree the file actually belongs to. All worktrees of one repo
// reuse a single index identity, so a repo-relative path resolved
// against one checkout's root (root → abs) can name a file that
// physically lives in a sibling worktree. When the resolved root is a
// main checkout, abs does not exist there, and exactly one tracked
// linked worktree of that repo *does* contain the same repo-relative
// file, the write is re-rooted into that worktree — so editing a file
// in a linked worktree modifies the worktree's copy, not the main
// repo's.
//
// The function is deliberately conservative:
//   - It never moves a path that already exists at abs — the resolved
//     root genuinely owns the file.
//   - It never moves a path when the resolved root is itself a linked
//     worktree — abs is already inside the right checkout.
//   - It never moves a brand-new file (one that exists in no checkout):
//     a fresh write_file lands under the prefix the caller named.
//   - It re-roots only when the match is unambiguous (exactly one
//     worktree contains the file). Two or more candidates are refused
//     when refuseAmbiguous is set, and leave abs untouched otherwise.
//
// refuseAmbiguous distinguishes a caller-stated checkout selection (an
// explicit repo prefix, or a prefix recovered from graph metadata) from
// an inferred one (the sole-tracked-repo and anchorUnprefixedExisting
// fallbacks, where the caller's path carried no prefix at all). Only the
// inferred case is refused on ambiguity — refusing an explicit selection
// would break a legitimate "edit this exact named checkout" request.
func worktreeRootedPath(abs, root string, mi multiRepoLookup, refuseAmbiguous bool) (string, error) {
	if abs == "" || root == "" || mi == nil {
		return abs, nil
	}
	// Already inside a linked worktree — nothing to re-root.
	if indexer.ResolveWorktree(root).IsWorktree {
		return abs, nil
	}
	mainExists := false
	if _, err := os.Stat(abs); err == nil {
		mainExists = true
		if !refuseAmbiguous {
			return abs, nil
		}
	}
	rel, ok := relativeWithinRoot(root, abs)
	if !ok {
		return abs, nil
	}
	match := ""
	for _, wt := range mi.LinkedWorktreeRoots(root) {
		candidate := filepath.Clean(filepath.Join(wt, rel))
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		if match != "" && match != candidate {
			// Ambiguous among worktrees themselves. An inferred anchor
			// must refuse: falling back to abs would mutate (or create)
			// the main checkout's copy, the wrong-checkout write this
			// guard exists to prevent. An explicit selection keeps abs.
			if refuseAmbiguous {
				return "", fmt.Errorf("%w: %q resolves to both %q and %q", errPathAmbiguousCheckout, rel, match, candidate)
			}
			return abs, nil
		}
		match = candidate
	}
	// The file exists both where it resolved (main) and in a linked
	// worktree: silently preferring main here is exactly the 2026-09-24
	// live incident (an unrouted edit landed in main while a ready
	// worktree also carried the file). Refuse rather than guess.
	if mainExists && match != "" {
		return "", fmt.Errorf("%w: %q resolves to both %q and %q", errPathAmbiguousCheckout, rel, abs, match)
	}
	if mainExists {
		return abs, nil
	}
	if match != "" {
		return match, nil
	}
	return abs, nil
}

// anchorUnprefixedExisting tries to anchor a bare repo-relative path —
// one that carries no repo prefix — to the single tracked repo that
// actually contains it. It joins rawPath against each repo root and
// counts the repos where the resulting file exists on disk. A unique
// match (matches == 1) is unambiguous and safe for the caller to honour:
// absPath is the worktree-rooted absolute path and relPath the
// repo-prefixed form used for session bookkeeping. matches == 0 means no
// tracked repo has the file (e.g. a brand-new write target) and matches
// > 1 means the path names a file in several repos; in both cases absPath
// and relPath are unset and the caller decides how to report it. The
// existence gate is what keeps this unambiguous — it never invents a
// location for a path that does not already resolve to exactly one file.
// view is the checkout the calling request reads: the zero value keeps the
// canonical anchoring, and a routed one moves both the existence probe and the
// answer into its own working copy.
func anchorUnprefixedExisting(mi multiRepoLookup, view viewPathRoot, rawPath string) (absPath, relPath string, matches int, err error) {
	if mi == nil || rawPath == "" || filepath.IsAbs(rawPath) {
		return "", "", 0, nil
	}
	for _, prefix := range mi.RepoPrefixes() {
		if prefix == "" {
			continue
		}
		root, ok := mi.RepoRoot(prefix)
		if !ok || root == "" {
			continue
		}
		cand := filepath.Clean(filepath.Join(root, rawPath))
		if !pathContainedIn(cand, root) {
			continue
		}
		// Existence is tested in the checkout this request reads. For a base
		// request that is the canonical root, exactly as before; for a routed
		// one it is the view's working copy, so a file only that checkout
		// carries still anchors the path it uniquely names.
		var resolved string
		probe := cand
		if view.serves(prefix) {
			resolved = view.rooted(cand, root)
			probe = resolved
		} else {
			// refuseAmbiguous=true: rawPath here carries no repo prefix —
			// this whole function exists only to anchor an unprefixed
			// path, so any checkout ambiguity is inferred, not stated.
			var werr error
			resolved, werr = worktreeRootedPath(cand, root, mi, true)
			if werr != nil {
				return "", "", 0, werr
			}
		}
		if _, statErr := os.Stat(probe); statErr != nil {
			continue
		}
		matches++
		absPath = resolved
		relPath = prefix + "/" + rawPath
	}
	if matches != 1 {
		return "", "", matches, nil
	}
	return absPath, relPath, matches, nil
}

// pathContainedIn reports whether abs sits at or beneath root, after
// cleaning both. The check is purely lexical — it doesn't dereference
// symlinks — but combined with filepath.Clean it catches the standard
// `..` traversal class. A defense-in-depth pass for symlink-target
// containment is left to the OS-level rename, which fails when the
// destination resolves to a different filesystem object.
func pathContainedIn(abs, root string) bool {
	if abs == "" || root == "" {
		return false
	}
	abs = filepath.Clean(abs)
	root = filepath.Clean(root)
	if abs == root {
		return true
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// guardSymlinkWithinRepo refuses to serve a file whose REAL (symlink-resolved)
// location is outside every tracked repository root. resolveFilePath /
// resolveNodePath already block lexical `../` traversal, but a symlink INSIDE
// the repo can still point at an arbitrary file on disk (repo/link ->
// /etc/passwd) that os.ReadFile would happily follow. A Windows directory
// junction redirects everything beneath it the same way. This closes that hole
// by resolving the real path and requiring it to stay within an indexed root.
// Roots are symlink-resolved too, so a repo under a symlinked prefix (macOS
// /tmp -> /private/tmp, a temp-dir test root) still matches. A broken / missing
// target is left to the normal read path. With no known roots at all an agent
// session is refused and only the operator channel proceeds.
func (s *Server) guardSymlinkWithinRepo(ctx context.Context, absPath string) error {
	roots, known := s.guardRepoRootSet(ctx)
	if err := refuseUnrootedNetworkPath(roots, known, absPath); err != nil {
		return err
	}
	return s.guardResolvedPathWithinRoots(ctx, roots, known, absPath, guardRealPath(absPath))
}

// refuseUnrootedNetworkPath refuses, without touching the filesystem, a
// Windows UNC or device path that is not lexically inside an indexed root:
// resolving it would make an outbound connection (and send the daemon
// user's credentials) to whatever server it names. A repository that itself
// lives on a share keeps working, since its own paths are under its root.
func refuseUnrootedNetworkPath(roots []string, known bool, absPath string) error {
	if !known || !pathguard.NetworkPathOutsideRoots(absPath, roots) {
		return nil
	}
	return fmt.Errorf("%w: %q is a network or device path outside every indexed repository root", errPathEscape, absPath)
}

// symlinkGuardForRequest is guardSymlinkWithinRepo for a caller that checks
// many paths in one request (a structural search over every indexed file): the
// root set is resolved once instead of once per path.
func (s *Server) symlinkGuardForRequest(ctx context.Context) func(absPath string) error {
	roots, known := s.guardRepoRootSet(ctx)
	view := requestViewPathRoot(ctx)
	var realRoot string
	if view.root != "" {
		realRoot = guardRealPath(view.root)
	}
	return func(absPath string) error {
		if err := refuseUnrootedNetworkPath(roots, known, absPath); err != nil {
			return err
		}
		real := guardRealPath(absPath)
		if realRoot != "" && pathContainedIn(absPath, view.root) && !pathContainedIn(real, realRoot) {
			return fmt.Errorf("%w: %q is outside the selected checkout %q", errPathEscape, absPath, view.root)
		}
		return s.guardResolvedPathWithinRoots(ctx, roots, known, absPath, real)
	}
}

// guardRealPath is the real location the confinement guards compare.
func guardRealPath(absPath string) string {
	real, err := pathguard.EvalLinks(absPath)
	if err != nil {
		// Not-yet-created file (or broken symlink): EvalLinks can't resolve
		// the leaf, so resolve the nearest existing ancestor and re-append the
		// trailing components. This keeps a brand-new file under a symlinked
		// root (e.g. macOS /var -> /private/var, or a symlinked checkout) inside
		// the root, while an out-of-repo target still resolves outside and is
		// refused.
		real = resolveNearestExistingAncestor(absPath)
	}
	return real
}

// readFileWithinRepo is the disk read for a path resolved from the graph
// (resolveNodePath / resolveGraphPath) whose bytes a handler uses or serves.
// Those resolvers only join a stored repo-relative path onto its root, so a
// file indexed as a regular file and later replaced by a link out of the
// repository would otherwise be followed. Confinement is checked here, at the
// read, so a caller cannot serve bytes from beyond the indexed roots by
// forgetting the guard.
func (s *Server) readFileWithinRepo(ctx context.Context, absPath string) ([]byte, error) {
	if err := s.guardSymlinkWithinRepo(ctx, absPath); err != nil {
		return nil, err
	}
	return readRegularFile(absPath)
}

// guardMutationWithinRepo refuses a source write whose real destination is
// outside every indexed repository root. Graph-resolved paths are only joined
// onto a root, so a file or directory replaced by a link pointing out of the
// repository after indexing would otherwise let a write land outside it. A
// removal deletes the final link itself rather than its target, so only its
// parent directory has to stay inside.
func (s *Server) guardMutationWithinRepo(ctx context.Context, absPath string, remove bool) error {
	if scope, _ := ctx.Value(physicalBatchScopeKey{}).(*physicalBatchScope); scope != nil && scope.recovery {
		return scope.guardRecoveryPath(ctx, absPath, remove)
	}
	if remove {
		return s.guardSymlinkWithinRepo(ctx, filepath.Dir(absPath))
	}
	return s.guardSymlinkWithinRepo(ctx, absPath)
}

// guardResolvedPathWithinRepo validates the resolved target that was actually
// observed, not a fresh resolution of the caller's path. Physical reads use
// this to bind repository confinement to the file handle whose bytes were
// hashed, even if a symlink is retargeted out of the repo and restored before
// the request returns.
func (s *Server) guardResolvedPathWithinRepo(ctx context.Context, requestedPath, resolvedPath string) error {
	roots, known := s.guardRepoRootSet(ctx)
	return s.guardResolvedPathWithinRoots(ctx, roots, known, requestedPath, resolvedPath)
}

// guardRepoRootsForWalk resolves the tracked and routed root set once per
// read-only authorization pass. A nil walk keeps the fresh per-check lookup.
func (s *Server) guardRepoRootsForWalk(ctx context.Context, walk *gitMetadataWalk) ([]string, bool) {
	if walk != nil && walk.guardReady {
		return walk.guardRoots, walk.guardKnown
	}
	roots, known := s.guardRepoRootSet(ctx)
	if walk != nil {
		walk.guardRoots, walk.guardKnown, walk.guardReady = roots, known, true
	}
	return roots, known
}

// guardResolvedPathWithinRoots is guardResolvedPathWithinRepo against an
// already-resolved guardRepoRootSet result.
func (s *Server) guardResolvedPathWithinRoots(ctx context.Context, roots []string, known bool, requestedPath, resolvedPath string) error {
	if !known {
		// No repository is tracked yet (a fresh install, the startup
		// window before configured repositories register, an embedded
		// server with nothing to index). The operator channel has nothing
		// to be confined to; an agent session gets no file access until a
		// repository is tracked. A server with no repository registry at
		// all serves no repository files and has nothing to confine to.
		if !s.confineCallerPaths(ctx) || (s.multiIndexer == nil && s.indexer == nil) {
			return nil
		}
		if s.pathRepoStillLoading(resolvedPath) {
			return repoLoadingPathError(requestedPath)
		}
		return fmt.Errorf("%w: %q cannot be checked against an indexed repository root: no repository is tracked yet", errPathEscape, requestedPath)
	}
	real := filepath.Clean(resolvedPath)
	for _, root := range roots {
		if pathContainedIn(real, root) {
			return nil
		}
	}
	// An absolute path that resolves inside a *routed* linked worktree stays
	// inside the indexed corpus even with no view selector. guardRepoRoots only
	// adds a checkout root when its view is bound, so an unrouted-but-ready
	// worktree is absent from it. Admit the path when it lands in exactly one
	// registered checkout whose route is ready — RegisteredCheckoutForPath
	// returns the innermost checkout, and one absolute path has one physical
	// location, so the match is unambiguous.
	if _, routed, err := s.routedCheckoutForPath(ctx, real); err == nil && routed {
		return nil
	}
	if s.pathRepoStillLoading(real) {
		return repoLoadingPathError(requestedPath)
	}
	// The resolved target is deliberately not echoed: naming it would let a
	// caller read link targets anywhere on the host one refusal at a time.
	return fmt.Errorf("%w: %q resolves outside every indexed repository root", errPathEscape, requestedPath)
}

// pathRepoStillLoading reports whether a path the confinement guard is about
// to refuse belongs to a configured repository that has not finished loading.
// A repository registers before its linked worktrees are discovered and routed,
// so until warmup ends a worktree of a ready repository is still loading too.
func (s *Server) pathRepoStillLoading(path string) bool {
	rec, ok := s.multiIndexer.RepoLoadAdmissionForPath(path)
	if !ok || rec.State == indexer.RepoLoadIdentityPending {
		return false
	}
	// The lookup also matches a directory above a configured root.
	if pathkey.HasPathPrefix(rec.Root, path) && !pathkey.EqualPaths(rec.Root, path) {
		return false
	}
	return rec.State.Loading() || rec.State.Ready() && s.warmupSnapshot().enrichmentIncomplete()
}

func repoLoadingPathError(requestedPath string) error {
	return fmt.Errorf("%w: %q belongs to a configured repository that the daemon has not finished loading; the path is not wrong, retry this call shortly", errPathRepoLoading, requestedPath)
}

// resolveNearestExistingAncestor symlink-resolves the longest existing prefix
// of absPath and rejoins the non-existent trailing components, so the
// confinement check on a not-yet-created file compares like-for-like against
// the (symlink-resolved) repository roots. Falls back to the lexical clean of
// absPath when nothing along the chain resolves.
func resolveNearestExistingAncestor(absPath string) string {
	cur := filepath.Clean(absPath)
	var suffix string
	for {
		if real, err := pathguard.EvalLinks(cur); err == nil {
			if suffix == "" {
				return real
			}
			return filepath.Join(real, suffix)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(absPath) // reached the filesystem root unresolved
		}
		suffix = filepath.Join(filepath.Base(cur), suffix)
		cur = parent
	}
}

// guardRepoRoots returns the symlink-resolved root paths of every tracked repo
// (multi-repo) plus the lone indexer (single-repo), for guardSymlinkWithinRepo.
//
// A request routed to a worktree view adds that checkout's root: it is a
// working copy of a tracked repository the request was deliberately routed to,
// and it is where every path this request resolves now lands. Without it the
// confinement guard would refuse the view's own files.
func (s *Server) guardRepoRoots(ctx context.Context) []string {
	roots, _ := s.guardRepoRootSet(ctx)
	return roots
}

// guardRepoRootSet is guardRepoRoots plus whether any root was known at all.
//
// A tracked root that resolves to the filesystem root, a drive root or the
// home directory (by identity) is dropped unless the operator opted in for it
// (`allow_broad_root`, written by `gortex track --force`). Tracking refuses
// such roots without that opt-in, so one that resolves there now was swapped
// for a symlink after it was tracked. The decision rests on the opt-in, not
// on the spelling: a home legitimately reached through a symlink (/home ->
// /var/home, an automount) resolves to a different spelling too.
//
// A dropped root still counts as known, so a boundary whose only root was
// swapped stays enforced instead of falling back to "nothing to enforce".
// The single-repo indexer root is not a tracked entry and is not re-checked. A
// routed view's checkout root was checked when this request selected the
// checkout (verifyCheckoutFolder).
func (s *Server) guardRepoRootSet(ctx context.Context) (roots []string, known bool) {
	add := func(root string, tracked bool) {
		if root == "" {
			return
		}
		known = true
		configured := filepath.Clean(root)
		if real, err := pathguard.EvalLinks(root); err == nil {
			root = real
		}
		root = filepath.Clean(root)
		if tracked && s.isBroadGuardRoot(root) && !s.broadRootOptedIn(configured) {
			if _, logged := s.droppedGuardRoots.LoadOrStore(configured, true); !logged && s.logger != nil {
				s.logger.Warn("dropping a tracked root from the file-access boundary: it resolves to a filesystem or home root without an allow_broad_root opt-in",
					zap.String("root", configured), zap.String("resolved", root))
			}
			return
		}
		roots = append(roots, root)
	}
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if root, ok := s.multiIndexer.RepoRoot(prefix); ok {
				add(root, true)
			}
		}
	}
	if s.indexer != nil {
		add(s.indexer.RootPath(), false)
	}
	add(requestViewPathRoot(ctx).root, false)
	return roots, known
}

// broadRootOptedIn reports whether the global config entry for a tracked root
// carries the operator's allow_broad_root opt-in. It is consulted only for a
// root that already resolves to a broad location, so the config lookup stays
// off the common request path.
func (s *Server) broadRootOptedIn(root string) bool {
	if s.configManager == nil {
		return false
	}
	entry := s.configManager.Global().FindRepoByPath(root)
	return entry != nil && entry.AllowBroadRoot
}

// isBroadGuardRoot reports whether a resolved guard root is the filesystem
// root, a drive root or the home directory, by spelling or identity. The
// verdict is cached per resolved spelling: it depends only on that path's
// identity.
func (s *Server) isBroadGuardRoot(root string) bool {
	if v, ok := s.broadGuardRoots.Load(root); ok {
		return v.(bool)
	}
	broad := indexer.HomeOrFilesystemRootReason(root) != ""
	s.broadGuardRoots.Store(root, broad)
	return broad
}

// resolveNodePath returns the absolute filesystem path for a graph node.
// Uses node.RepoPrefix to find the owning repo's root in multi-repo mode;
// falls back to the lone indexer's RootPath in single-repo mode. Returns an
// error (not a relative path) when no repo root is available, to keep callers
// from passing a bare-relative path to os.Open and resolving against the
// daemon process CWD.
func (s *Server) resolveNodePath(ctx context.Context, node *graph.Node) (string, error) {
	if node == nil {
		return "", errors.New("nil node")
	}
	if requestReadsCommittedTree(ctx) {
		return "", errViewHasNoWorkingCopy
	}
	if node.FilePath == "" {
		return "", fmt.Errorf("node %q has no file path", node.ID)
	}
	if filepath.IsAbs(node.FilePath) {
		return filepath.Clean(node.FilePath), nil
	}
	if s.multiIndexer != nil {
		if root, ok := s.multiIndexer.RepoRoot(node.RepoPrefix); ok {
			// applyRepoPrefix stamps `<repoPrefix>/` onto node.FilePath
			// at index time, so a node's FilePath looks like
			// `gortex/internal/mcp/tools_fileops.go`. RepoRoot returns
			// the on-disk path that ALREADY corresponds to the repo
			// Joining as-is duplicates the prefix segment when the repo's basename
			// matches the prefix — strip the leading `<prefix>/` from
			// the file path before joining so the result is the real
			// on-disk file regardless of basename collision.
			rel := node.FilePath
			if node.RepoPrefix != "" {
				rel = strings.TrimPrefix(rel, node.RepoPrefix+"/")
			}
			abs := filepath.Clean(filepath.Join(root, rel))
			// Re-root onto the linked worktree the file belongs to —
			// same reasoning as resolveFilePath: worktrees of one repo
			// share an index identity, so a node's resolved path can
			// land on a sibling checkout.
			// refuseAmbiguous=false: node.RepoPrefix comes from the graph's
			// own indexed metadata, not an inferred/unprefixed caller path.
			return s.checkoutRootedPath(ctx, abs, root, node.RepoPrefix, false)
		}
		return "", fmt.Errorf("could not resolve repo root for node %q (repo_prefix=%q)", node.ID, node.RepoPrefix)
	}
	if s.indexer != nil {
		if root := s.indexer.RootPath(); root != "" {
			abs := filepath.Clean(filepath.Join(root, node.FilePath))
			return requestViewPathRoot(ctx).rooted(abs, root), nil
		}
	}
	return "", fmt.Errorf("%w: node=%q file=%q", errPathUnresolved, node.ID, node.FilePath)
}

// withAbsPath returns a shallow copy of n with AbsoluteFilePath populated
// from the indexer roots. The canonical graph node is never mutated, so
// this is safe to call from concurrent request handlers; AbsoluteFilePath
// is left empty when the path cannot be resolved (callers still carry the
// repo-relative file_path).
func (s *Server) withAbsPath(ctx context.Context, n *graph.Node) *graph.Node {
	if n == nil {
		return nil
	}
	cp := *n
	if abs, err := s.resolveNodePath(ctx, n); err == nil {
		cp.AbsoluteFilePath = abs
	}
	return &cp
}

// withAbsPaths maps withAbsPath over a slice, returning a fresh slice of
// copies. The input slice and its nodes are left untouched.
func (s *Server) withAbsPaths(ctx context.Context, nodes []*graph.Node) []*graph.Node {
	if nodes == nil {
		return nil
	}
	out := make([]*graph.Node, len(nodes))
	for i, n := range nodes {
		out[i] = s.withAbsPath(ctx, n)
	}
	return out
}

// resolveGraphPath returns the absolute filesystem path for a repo-prefixed
// graph path (e.g. "gortex/internal/foo.go"). Mirrors resolveNodePath but
// works on raw path strings — used for edges, search results, and other
// references that don't carry a Node pointer. Returns errPathUnresolved
// rather than letting os.Open resolve against the daemon process CWD.
func (s *Server) resolveGraphPath(ctx context.Context, graphPath string) (string, error) {
	if graphPath == "" {
		return "", errors.New("empty path")
	}
	if requestReadsCommittedTree(ctx) {
		return "", errViewHasNoWorkingCopy
	}
	if filepath.IsAbs(graphPath) {
		return filepath.Clean(graphPath), nil
	}
	if s.multiIndexer != nil {
		if abs := s.multiIndexer.ResolveFilePath(graphPath); abs != "" {
			abs = filepath.Clean(abs)
			// Re-root onto the checkout this request reads.
			// ResolveFilePath joins against the matched prefix's root;
			// recover that root so the checkout choice has an anchor.
			if prefix := matchedRepoPrefix(s.multiIndexer, graphPath); prefix != "" {
				if root, ok := s.multiIndexer.RepoRoot(prefix); ok {
					var rootErr error
					// refuseAmbiguous=false: prefix was recovered from the
					// graph's matchedRepoPrefix, not an inferred anchor.
					abs, rootErr = s.checkoutRootedPath(ctx, abs, root, prefix, false)
					if rootErr != nil {
						return "", rootErr
					}
				}
			} else if _, root, ok := soleTrackedRepo(s.multiIndexer); ok {
				// A lone repo's graph paths are spelled without a prefix, so
				// there is no prefix to recover the root from — but a routed
				// view still has to move the path into its own checkout.
				abs = requestViewPathRoot(ctx).rooted(abs, root)
			}
			return abs, nil
		}
		return "", fmt.Errorf("could not resolve repo root for path %q", graphPath)
	}
	if s.indexer != nil {
		if root := s.indexer.RootPath(); root != "" {
			abs := filepath.Clean(filepath.Join(root, graphPath))
			return requestViewPathRoot(ctx).rooted(abs, root), nil
		}
	}
	return "", fmt.Errorf("%w: path=%q", errPathUnresolved, graphPath)
}

// graphRelPath normalises a caller-supplied file path to the
// repo-relative form the graph stores its nodes under — repo-prefixed in
// multi-repo mode (internal/x.go -> gortex/internal/x.go), unchanged in
// single-repo mode, and converted from an absolute path when one is
// given. It is the read-side companion to resolveFilePath's relPath:
// both run the same anchoring, but graphRelPath never errors — a path
// that cannot be anchored (e.g. a not-yet-created file) is returned
// as-is so a graph lookup keyed on it degrades to exactly the raw-path
// behaviour callers had before, never worse. Use it before GetFileSymbols
// / FileEditingContext so a repo-relative path doesn't silently miss the
// prefixed nodes in multi-repo mode.
//
// The result is spelled the way graph keys are — forward slashes on every
// platform (graphPathKey). resolveFilePath derives the relative form with
// filepath.Rel / filepath.Join, so on Windows it hands back
// `alpha/svc\a.go`, which matches no node: get_file_summary answered
// file_not_indexed for an indexed file.
func (s *Server) graphRelPath(ctx context.Context, fp string) string {
	if _, rel, err := s.resolveFilePath(ctx, fp); err == nil && rel != "" {
		return graphPathKey(rel)
	}
	return fp
}

// fileAttributionNode synthesizes a node carrying just the repo prefix
// and language of a file — enough for tokenStats.record to attribute an
// observation to the right per-repo / per-language bucket when no real
// symbol node is in hand.
func (s *Server) fileAttributionNode(relPath, language string) *graph.Node {
	prefix := ""
	if s.multiIndexer != nil {
		prefix = matchedRepoPrefix(s.multiIndexer, relPath)
		// Lone-repo attribution applies only to repo-relative paths —
		// an absolute path that matched no prefix points outside every
		// tracked repo and must stay unattributed rather than polluting
		// the lone repo's buckets.
		if prefix == "" && !filepath.IsAbs(relPath) {
			if prefixes := s.multiIndexer.RepoPrefixes(); len(prefixes) == 1 {
				prefix = prefixes[0]
			}
		}
	}
	return &graph.Node{RepoPrefix: prefix, Language: language, FilePath: relPath}
}

// savingsAttributionNode fills the per-repo attribution for symbol
// nodes minted in single-repo mode (RepoPrefix="") so symbol-tool
// events land in the same per-repo bucket the read-family tools use.
// The graph node itself is never mutated.
func (s *Server) savingsAttributionNode(node *graph.Node) *graph.Node {
	if node == nil || node.RepoPrefix != "" || s.multiIndexer == nil {
		return node
	}
	prefixes := s.multiIndexer.RepoPrefixes()
	if len(prefixes) != 1 {
		return node
	}
	cp := *node
	cp.RepoPrefix = prefixes[0]
	return &cp
}

// recordFileBaselineSavings books a savings observation for a tool whose
// response stands in for reading a whole file. payload is the response
// content actually produced — used both for the returned-token count and
// as the chars-per-token calibration sample — and the baseline is the
// on-disk byte size of the file the agent would otherwise have read.
// Best-effort accounting: files that don't resolve or stat book nothing.
func (s *Server) recordFileBaselineSavings(ctx context.Context, tool, relPath, language, payload string) {
	abs, err := s.resolveGraphPath(ctx, relPath)
	if err != nil {
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return
	}
	returned := tokens.CachedCountInt64(payload)
	// Calibrate the file's token count on the FILE, not on the response.
	// EstimateFromSample scales a byte count by the chars-per-token ratio of
	// its sample, and the sample is only meaningful when it is "a smaller
	// chunk of the same content" (see its doc comment). The payload here is a
	// marshalled node list or an editing-context bundle, whose ratio is
	// nothing like the source it is standing in for, so calibrating on it
	// mis-priced every summary and editing-context baseline.
	fullFile := int64(tokens.EstimateFromSample(int(info.Size()), fileHeadSample(abs)))
	stats := s.tokenStatsFor(ctx)
	// This charges the whole file as the counterfactual, so claim it for the
	// session: a later retrieval page that merely cites the file must not
	// bill it a second time (savings_retrieval.go).
	node := s.fileAttributionNode(relPath, language)
	afterFreshSymbolAcceptance(ctx, func() {
		stats.creditFile(abs)
		stats.record(node, tool, returned, fullFile)
	})
}

// pendingSavings is one source-read observation assembled before an
// if_none_match gate. Flush only after a not-modified return is ruled
// out — otherwise a warm poll mints a whole-file baseline for a
// transfer of nothing.
type pendingSavings struct {
	node     *graph.Node
	absPath  string
	tool     string
	returned int64
	fullFile int64
}

// savingsToolKey carries the tool name a delegating handler wants its
// delegate's observations booked under.
type savingsToolKey struct{}

// withSavingsTool names the ledger tool for observations booked through
// recordPendingSavings on ctx, so a handler that delegates its retrieval
// (export_context -> smart_context) is credited under the tool the caller
// invoked rather than the delegate's.
func withSavingsTool(ctx context.Context, tool string) context.Context {
	return context.WithValue(ctx, savingsToolKey{}, tool)
}

func (s *Server) recordPendingSavings(ctx context.Context, pending []pendingSavings) {
	if len(pending) == 0 {
		return
	}
	stats := s.tokenStatsFor(ctx)
	override, _ := ctx.Value(savingsToolKey{}).(string)
	for _, obs := range pending {
		if override != "" {
			obs.tool = override
		}
		stats.creditFile(obs.absPath)
		stats.record(s.savingsAttributionNode(obs.node), obs.tool, obs.returned, obs.fullFile)
	}
}

// repoRelativeForRequest spells a file the way graph keys do, for the checkout
// this request reads. Edits and the file watcher name files by absolute path.
// The marks of the request itself (markRequestStoreBusy, deferred projections)
// carry graph paths, which are already spelled that way and stay as they are:
// repoRelative would resolve one against the daemon's working directory and, in
// a daemon started inside a tracked repository, return that repository instead.
func (s *Server) repoRelativeForRequest(ctx context.Context, path string) string {
	if !filepath.IsAbs(path) {
		return graphPathKey(path)
	}
	if view := requestViewPathRoot(ctx); view.root != "" && !requestReadsCommittedTree(ctx) {
		if rel, ok := view.graphPath(path); ok {
			return rel
		}
	}
	return s.repoRelative(path)
}

// repoRelative converts an absolute path to a repo-prefixed or root-relative
// string if it falls under any indexed repo, otherwise returns the absolute
// path unchanged.
func (s *Server) repoRelative(absPath string) string {
	if s.multiIndexer != nil {
		if prefix := s.multiIndexer.RepoForFile(absPath); prefix != "" {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				if rel, ok := relativeWithinRoot(idx.RootPath(), absPath); ok {
					return filepath.ToSlash(filepath.Join(prefix, rel))
				}
			}
			return prefix
		}
	}
	if s.indexer != nil {
		if root := s.indexer.RootPath(); root != "" {
			if rel, ok := relativeWithinRoot(root, absPath); ok {
				return filepath.ToSlash(rel)
			}
		}
	}
	return absPath
}

func incrementalReindexSucceeded(result *indexer.IndexResult, err error) bool {
	return err == nil && result != nil && len(result.FailedFiles) == 0
}

func (s *Server) reindexFileObserved(absPath string, observer *indexer.ReadRepairObserver) bool {
	return s.reindexFileResult(absPath, observer) != nil
}

func (s *Server) reindexFileResult(absPath string, observer *indexer.ReadRepairObserver) *indexer.IndexResult {
	if s.multiIndexer != nil {
		if prefix := s.multiIndexer.RepoForFile(absPath); prefix != "" {
			result, err := s.multiIndexer.IncrementalReindexRepoObserved(prefix, []string{absPath}, observer)
			if incrementalReindexSucceeded(result, err) {
				return result
			}
		}
	}
	if s.indexer != nil {
		if root := s.indexer.RootPath(); root != "" {
			if _, ok := relativeWithinRoot(root, absPath); ok {
				result, reindexErr := s.indexer.IncrementalReindexPaths(root, []string{absPath})
				if incrementalReindexSucceeded(result, reindexErr) {
					return result
				}
			}
		}
	}
	return nil
}

// fileSyntaxHealth reads back the parse-error stamp the indexer places on a
// file node during (re)indexing, and returns a syntax_health block to attach
// to an edit response — but ONLY when the file now has parse errors, so a
// clean edit stays quiet. This lets an agent notice immediately that an edit
// left the file syntactically broken, before it trusts graph queries against
// it. Returns nil when the file parsed cleanly or its health is unknown.
func (s *Server) fileSyntaxHealth(relPath, absPath string) map[string]any {
	if s.graph == nil {
		return nil
	}
	graphPath := s.resolveOverlayGraphPath(relPath, absPath)
	// Base read on purpose: the parse-error stamp this reads back is written
	// by the indexer after the file lands on disk.
	for _, n := range s.graph.GetFileNodes(graphPath) {
		if n == nil || n.Kind != graph.KindFile || n.Meta == nil {
			continue
		}
		broken, _ := n.Meta["has_parse_errors"].(bool)
		if !broken {
			continue
		}
		count := 0
		switch v := n.Meta["parse_errors"].(type) {
		case int:
			count = v
		case int64:
			count = int(v)
		case float64:
			count = int(v)
		}
		return map[string]any{
			"healthy":      false,
			"parse_errors": count,
			"warning": fmt.Sprintf(
				"file has %d parse error(s) after this edit — it may be syntactically broken; review before relying on graph queries for it.",
				count),
		}
	}
	return nil
}

func (s *Server) handleEditFile(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rawPath, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	oldString, err := req.RequireString("old_string")
	if err != nil {
		return mcp.NewToolResultError("old_string is required"), nil
	}
	newString, err := req.RequireString("new_string")
	if err != nil {
		return mcp.NewToolResultError("new_string is required"), nil
	}
	if oldString == newString {
		return mcp.NewToolResultError("old_string and new_string are identical"), nil
	}
	replaceAll := req.GetBool("replace_all", false)
	dryRun := req.GetBool("dry_run", false)
	baseSHA := normalizeExpectedSHA(req.GetString("base_sha", ""))
	evidenceRequested, evidenceErr := parsePhysicalEvidenceRequest(req)
	if evidenceErr != nil {
		return mcp.NewToolResultError(evidenceErr.Error()), nil
	}
	if evidenceRequested && dryRun {
		return mcp.NewToolResultError(errEvidenceDryRun), nil
	}
	mutationID := strings.TrimSpace(req.GetString("mutation_id", ""))

	absPath, relPath, resolveErr := s.resolveFilePath(ctx, rawPath)
	if resolveErr != nil {
		return mcp.NewToolResultError(resolveErr.Error()), nil
	}
	ctx, releaseMutation, lockErr := acquireMutationPath(ctx, absPath)
	if lockErr != nil {
		return mcp.NewToolResultError(mutationLockError("edit", lockErr)), nil
	}
	defer releaseMutation()

	// Replay before reading the file: a landed edit has already consumed
	// old_string, so an un-replayed retry would fail the match check with a
	// confusing "not found" instead of returning the original result.
	fingerprint := mutationFingerprint(mutationID, "edit_file", absPath, oldString, newString, strconv.FormatBool(replaceAll))
	if replay, conflict, matched := s.replayMutationAfterPathRelease(ctx, mutationID, fingerprint, releaseMutation); matched {
		if conflict != "" {
			return mcp.NewToolResultError(conflict), nil
		}
		return s.respondJSONOrTOON(ctx, req, replay)
	}

	content, err := s.readFileWithinRepo(ctx, absPath)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("could not read file: %v", err)), nil
	}
	// Refuse before any match attempt: a UTF-16 file's text is
	// NUL-interleaved, so the failure mode below this point is
	// "old_string not found", which sends the agent to the read tools
	// — which serve the decoded text — a loop with no exit (#846).
	if indexer.LooksUTF16Source(content) {
		return mcp.NewToolResultError(refuseUTF16Edit("edit_file", relPath).Error()), nil
	}
	// Drift guard: when the caller observed the file at base_sha,
	// refuse to apply on top of a divergent on-disk SHA. Match the
	// overlay-push error shape so callers can re-read and retry.
	if baseSHA != "" && gitBlobSHA(content) != baseSHA {
		return mcp.NewToolResultError(errBaseSHADrift), nil
	}
	// Before anything is written, so a withheld receipt never leaves a
	// half-applied edit behind.
	if evidenceRequested {
		if err := s.guardMutationEvidenceIntent(s.detectLanguageForPath(ctx, absPath, relPath), relPath, content); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	fileStr := string(content)

	matches := findEOLMatches(fileStr, oldString)
	count := matches.count
	if expected := req.GetInt("expected_occurrences", 0); expected > 0 && count != expected {
		return mcp.NewToolResultError(fmt.Sprintf(
			"expected_occurrences=%d but old_string matches %d location(s) — refusing the edit so a wrong-cardinality replacement can't slip through. Adjust the fragment or the expected count.",
			expected, count)), nil
	}
	if count == 0 {
		return mcp.NewToolResultError(
			"old_string not found in file. Use get_file_summary or get_editing_context to inspect the current content."), nil
	}
	if count > 1 && !replaceAll {
		hint := matchSpansHint(fileStr, matches.spans)
		return mcp.NewToolResultError(fmt.Sprintf(
			"old_string matches %d locations%s. Provide a larger fragment for uniqueness or pass replace_all=true.", count, hint)), nil
	}

	newContentBytes := matches.replace(fileStr, newString)
	if matches.normalized && string(newContentBytes) == fileStr {
		return mcp.NewToolResultError(
			"old_string and new_string are identical after line-ending normalization"), nil
	}
	newSHA := gitBlobSHA(newContentBytes)

	allowParseErrors := req.GetBool("allow_parse_errors", false)
	var gate parseGateResult
	var prepared *preparedFileProjection
	if parseGateEnabled() {
		prepared, gate = s.prepareAcknowledgedProjection(ctx, relPath, absPath, content, newContentBytes)
		if gate.Blocked && !allowParseErrors && !dryRun {
			return mcp.NewToolResultError(parseGateError(relPath, gate)), nil
		}
		indexer.StampPublicationPhase(ctx, indexer.PublicationParseGated)
	}

	if dryRun {
		// Dry-run: validate everything but skip the write + reindex.
		// Returns the same shape so callers can branch on dry_run for a
		// preview before committing.
		preview := map[string]any{
			"path":          relPath,
			"status":        "would_apply",
			"dry_run":       true,
			"replacements":  count,
			"bytes_written": len(newContentBytes),
			"reindexed":     false,
			"new_sha":       newSHA,
		}
		s.previewDiff(preview, relPath, fileStr, string(newContentBytes))
		if matches.normalized {
			preview["eol_normalized"] = true
		}
		if info := parseGateInfo(gate, allowParseErrors); info != nil {
			preview["parse_gate"] = info
		}
		return s.respondJSONOrTOON(ctx, req, preview)
	}

	perm := os.FileMode(0o644)
	if info, err := os.Stat(absPath); err == nil {
		perm = info.Mode().Perm()
	}
	fallback := s.captureCommittedSourceReconcile(ctx, absPath)
	commit, writeErr := s.commitFileMutation(ctx, "edit_file", mutationID, fingerprint, relPath, absPath, newContentBytes, perm, sourceMutationOperation{
		kind:       sourceWrite,
		projection: prepared,
		beforeImage: targetBeforeImage{
			mode:        beforeImageBytes,
			raw:         content,
			fromBaseSHA: baseSHA != "",
		},
	})
	defer commit.finishResponseWait()
	if writeErr != nil {
		if errors.Is(writeErr, errMutationNotApplied) {
			return mcp.NewToolResultError(mutationNotAppliedMessage("edit", commit, writeErr)), nil
		}
		return mcp.NewToolResultError(fmt.Sprintf("could not write file: %v", writeErr)), nil
	}

	observeEditSourceEffect(ctx, true, true) // identical edits already refused above
	observeEditSourceComplete(ctx)

	sess := s.sessionFor(ctx)
	sess.recordModified(relPath)

	fallback.commit = commit
	admission := s.admitSourceMutationsWithReconcile(ctx, absPath, fallback)
	releaseMutation()
	reindexOutcome := s.awaitSourceMutations(ctx, admission)
	if admission.receipt == nil || admission.receipt.reconcileCommitSeq == 0 {
		commit.recordGraph(reindexOutcome)
	}

	resp := map[string]any{
		"path":          relPath,
		"status":        "applied",
		"replacements":  count,
		"bytes_written": len(newContentBytes),
		"new_sha":       newSHA,
	}
	if matches.normalized {
		resp["eol_normalized"] = true
	}
	if info := parseGateInfo(gate, allowParseErrors); info != nil {
		resp["parse_gate"] = info
	}
	if reindexOutcome.Err != nil {
		resp["reindex_error"] = reindexOutcome.Err.Error()
	}
	s.attachMutationFreshness(resp, relPath, absPath, reindexOutcome)
	defer s.beginEditAcknowledgement(ctx, absPath)()
	if evidenceRequested {
		s.attachMutationPhysicalEvidence(ctx, resp, absPath, content, true)
	}
	attachMutationCommit(resp, commit)
	// Retained last so a replayed retry returns the complete original payload,
	// physical evidence included.
	commit.retainResponse(resp)
	return s.respondJSONOrTOON(ctx, req, resp)
}

func (s *Server) handleWriteFile(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rawPath, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	content, err := req.RequireString("content")
	if err != nil {
		return mcp.NewToolResultError("content is required"), nil
	}
	dryRun := req.GetBool("dry_run", false)
	baseSHA := normalizeExpectedSHA(req.GetString("base_sha", ""))
	evidenceRequested, evidenceErr := parsePhysicalEvidenceRequest(req)
	if evidenceErr != nil {
		return mcp.NewToolResultError(evidenceErr.Error()), nil
	}
	if evidenceRequested && dryRun {
		return mcp.NewToolResultError(errEvidenceDryRun), nil
	}
	mutationID := strings.TrimSpace(req.GetString("mutation_id", ""))

	absPath, relPath, resolveErr := s.resolveFilePath(ctx, rawPath)
	if resolveErr != nil {
		return mcp.NewToolResultError(resolveErr.Error()), nil
	}
	ctx, releaseMutation, lockErr := acquireMutationPath(ctx, absPath)
	if lockErr != nil {
		return mcp.NewToolResultError(mutationLockError("write", lockErr)), nil
	}
	defer releaseMutation()

	// Idempotency runs under the path lock so a retry that races the original
	// call waits for it and then sees a terminal record, rather than both
	// deciding independently that they are the first.
	fingerprint := mutationFingerprint(mutationID, "write_file", absPath, content)
	if replay, conflict, matched := s.replayMutationAfterPathRelease(ctx, mutationID, fingerprint, releaseMutation); matched {
		if conflict != "" {
			return mcp.NewToolResultError(conflict), nil
		}
		return s.respondJSONOrTOON(ctx, req, replay)
	}

	status := "created"
	perm := os.FileMode(0o644)
	fileExists := false
	fileExistenceKnown := false
	if info, err := os.Stat(absPath); err == nil {
		if info.IsDir() {
			return mcp.NewToolResultError(fmt.Sprintf("path %q is a directory", rawPath)), nil
		}
		if !info.Mode().IsRegular() {
			return mcp.NewToolResultError(fmt.Sprintf("path %q is not a regular file (%s)", rawPath, info.Mode().Type())), nil
		}
		status = "overwritten"
		perm = info.Mode().Perm()
		fileExists = true
		fileExistenceKnown = true
	} else if errors.Is(err, os.ErrNotExist) {
		fileExistenceKnown = true
	} else {
		return mcp.NewToolResultError(fmt.Sprintf("could not inspect file: %v", err)), nil
	}

	// Read the prior bytes once: base_sha drift checking, parse-gate comparison,
	// UTF-16 protection, physical evidence before_sha256, and the commit-time
	// before-image guard all bind to this exact snapshot.
	var priorContent []byte
	priorContentKnown := fileExistenceKnown && !fileExists
	if fileExists {
		var readErr error
		priorContent, readErr = readRegularFile(absPath)
		if readErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not read file: %v", readErr)), nil
		}
		priorContentKnown = true
	}

	// Drift guard: when the caller observed the file at base_sha,
	// refuse to overwrite a divergent on-disk file. If the caller
	// passed base_sha for a file that no longer exists, that is
	// also drift (the file they read is gone).
	if baseSHA != "" {
		if !fileExists || gitBlobSHA(priorContent) != baseSHA {
			return mcp.NewToolResultError(errBaseSHADrift), nil
		}
	}

	contentBytes := []byte(content)
	newSHA := gitBlobSHA(contentBytes)
	// Before anything is written, so a withheld receipt never leaves an
	// overwritten file behind.
	if evidenceRequested && fileExists {
		if err := s.guardMutationEvidenceIntent(s.detectLanguageForPath(ctx, absPath, relPath), relPath, priorContent); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	allowParseErrors := req.GetBool("allow_parse_errors", false)
	var gate parseGateResult
	var prepared *preparedFileProjection
	if parseGateEnabled() {
		prepared, gate = s.prepareAcknowledgedProjection(ctx, relPath, absPath, priorContent, contentBytes)
		if gate.Blocked && !allowParseErrors && !dryRun {
			return mcp.NewToolResultError(parseGateError(relPath, gate)), nil
		}
	}

	if fileExists && indexer.LooksUTF16Source(priorContent) {
		return mcp.NewToolResultError(refuseUTF16Edit("write_file", relPath).Error()), nil
	}

	if dryRun {
		// Dry-run: skip the write + reindex but report what would happen,
		// including a unified-diff preview of the change.
		dryStatus := "would_create"
		oldContent := ""
		if status == "overwritten" {
			dryStatus = "would_overwrite"
			oldContent = string(priorContent)
		}
		preview := map[string]any{
			"path":          relPath,
			"status":        dryStatus,
			"dry_run":       true,
			"bytes_written": len(contentBytes),
			"reindexed":     false,
			"new_sha":       newSHA,
		}
		s.previewDiff(preview, relPath, oldContent, content)
		if info := parseGateInfo(gate, allowParseErrors); info != nil {
			preview["parse_gate"] = info
		}
		return s.respondJSONOrTOON(ctx, req, preview)
	}

	beforeImage := targetBeforeImage{mode: beforeImageAbsent}
	if fileExists {
		beforeImage = targetBeforeImage{
			mode:        beforeImageBytes,
			raw:         priorContent,
			fromBaseSHA: baseSHA != "",
		}
	}
	commit, writeErr := s.commitFileMutation(ctx, "write_file", mutationID, fingerprint, relPath, absPath, contentBytes, perm, sourceMutationOperation{
		kind:        sourceWrite,
		projection:  prepared,
		beforeImage: beforeImage,
	})
	defer commit.finishResponseWait()
	if writeErr != nil {
		if errors.Is(writeErr, errMutationNotApplied) {
			return mcp.NewToolResultError(mutationNotAppliedMessage("write", commit, writeErr)), nil
		}
		return mcp.NewToolResultError(fmt.Sprintf("could not write file: %v", writeErr)), nil
	}

	observeEditSourceReplacement(ctx, priorContent, contentBytes, fileExists, priorContentKnown)
	observeEditSourceComplete(ctx)

	sess := s.sessionFor(ctx)
	sess.recordModified(relPath)

	admission := s.admitSourceMutations(ctx, absPath)
	releaseMutation()
	reindexOutcome := s.awaitSourceMutations(ctx, admission)
	commit.recordGraph(reindexOutcome)

	resp := map[string]any{
		"path":          relPath,
		"status":        status,
		"bytes_written": len(contentBytes),
		"new_sha":       newSHA,
	}
	if info := parseGateInfo(gate, allowParseErrors); info != nil {
		resp["parse_gate"] = info
	}
	if reindexOutcome.Err != nil {
		resp["reindex_error"] = reindexOutcome.Err.Error()
	}
	s.attachMutationFreshness(resp, relPath, absPath, reindexOutcome)
	defer s.beginEditAcknowledgement(ctx, absPath)()
	if evidenceRequested {
		s.attachMutationPhysicalEvidence(ctx, resp, absPath, priorContent, fileExists)
	}
	attachMutationCommit(resp, commit)
	// Retained last so a replayed retry returns the complete original payload,
	// physical evidence included.
	commit.retainResponse(resp)
	return s.respondJSONOrTOON(ctx, req, resp)
}

// matchLocationsHint returns a brief " (first match lines X, Y, Z)" hint
// listing up to three line numbers where oldString matches in fileStr
// (EOL-tolerant). Empty when there are zero matches. Helps an agent choose
// a more unique fragment without re-reading the file.
func matchLocationsHint(fileStr, oldString string) string {
	return matchSpansHint(fileStr, findEOLMatches(fileStr, oldString).spans)
}

// handleReadFile returns the full content of a file as a string,
// optionally rewritten through the tree-sitter elider when
// compress_bodies=true. Path resolution shares the same rules as
// edit_file / write_file (absolute, repo-prefixed, or
// single-repo-root-relative); the file does not need to be indexed.
// fileDependents returns the distinct source files that import the given file —
// the files a change to it would ripple into. Only import edges into the file
// node count, so the header reflects real file-to-file dependencies.
func (s *Server) fileDependents(ctx context.Context, fileID string) []string {
	g := s.readerFor(ctx)
	if g == nil || fileID == "" {
		return nil
	}
	seen := map[string]bool{}
	var deps []string
	for _, e := range g.GetInEdges(fileID) {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		f := fileOfNode(g, e.From)
		if f == "" || f == fileID || seen[f] {
			continue
		}
		seen[f] = true
		deps = append(deps, f)
	}
	sort.Strings(deps)
	return deps
}

// fileOfNode returns the source file a node belongs to: a file node is its own
// file, any other node reports its FilePath; falls back to the id.
func fileOfNode(g graph.Reader, id string) string {
	if n := g.GetNode(id); n != nil {
		if n.Kind == graph.KindFile {
			return n.ID
		}
		if n.FilePath != "" {
			return n.FilePath
		}
	}
	return id
}

// fileDependentsNote renders a one-line dependents header: how many files import
// this file, and the first few of them.
func fileDependentsNote(deps []string) string {
	if len(deps) == 0 {
		return ""
	}
	shown := deps
	suffix := ""
	if len(shown) > 5 {
		shown = shown[:5]
		suffix = fmt.Sprintf(" (+%d more)", len(deps)-5)
	}
	noun := "files import"
	if len(deps) == 1 {
		noun = "file imports"
	}
	return fmt.Sprintf("↑ %d %s this file: %s%s", len(deps), noun, strings.Join(shown, ", "), suffix)
}

// attachFileDependents records the dependents list + one-line header on a file
// tool's result map, when the file has any importers.
func (s *Server) attachFileDependents(ctx context.Context, result map[string]any, fileID string) {
	if deps := s.fileDependents(ctx, fileID); len(deps) > 0 {
		result["dependents"] = deps
		result["dependents_header"] = fileDependentsNote(deps)
	}
}

// maxReadFileWholeFileRedactionBytes bounds whole-file secret redaction on
// read_file calls that serve only a part of the file. Such a read costs about
// 150 ms per MiB, and only for files whose secrets can span lines. Above the
// bound these reads are refused; every other file is redacted per part.
var maxReadFileWholeFileRedactionBytes int64 = 8 << 20

func readFileWholeFileRedactionLimit() int64 {
	limit := maxReadFileWholeFileRedactionBytes
	if maxConfigRedactionFileSize > 0 && (limit <= 0 || maxConfigRedactionFileSize < limit) {
		limit = maxConfigRedactionFileSize
	}
	return limit
}

// windowFileLines slices content to the 1-based line window [offset,
// offset+limit). offset <= 0 starts at line 1; limit <= 0 reads to EOF.
// Returns the windowed bytes, whether a window was applied, and the
// 1-based inclusive start/end lines plus the file's total line count. A
// trailing newline's phantom final line is excluded from the count and the
// window, so total_lines matches what an editor shows. An offset past EOF
// yields empty content (not an error).
func windowFileLines(content []byte, offset, limit int) (out []byte, applied bool, start, end, total int) {
	if offset <= 0 && limit <= 0 {
		return content, false, 0, 0, 0
	}
	lines := strings.Split(string(content), "\n")
	total = len(lines)
	if total > 0 && lines[total-1] == "" {
		// Trailing newline produced a phantom empty final element — don't
		// count it as a line.
		total--
	}
	start = offset
	if start < 1 {
		start = 1
	}
	if start > total {
		return []byte{}, true, start, start - 1, total
	}
	end = total
	if limit > 0 {
		if e := start + limit - 1; e < end {
			end = e
		}
	}
	return []byte(strings.Join(lines[start-1:end], "\n")), true, start, end, total
}

func capReadFileContent(content []byte, maxChars int, binary bool) ([]byte, bool) {
	if maxChars <= 0 || len(content) <= maxChars {
		return content, false
	}
	prefix := content[:maxChars]
	if binary {
		return prefix, true
	}
	// max_chars is an encoded-response budget. If the byte boundary falls
	// inside a multi-byte rune, discard only that incomplete trailing rune.
	return []byte(strings.ToValidUTF8(string(prefix), "")), true
}

var errPhysicalFileMoved = errors.New("physical file changed while it was being read; retry")

type physicalReadEvidence struct {
	resolvedPath    string
	contentSHA256   string
	byteCount       int
	symlinkResolved bool
	readAt          time.Time
}

func samePhysicalFileVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() &&
		os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// readAllSizedBounded reads f into a buffer presized from the size the caller already
// observed on the open handle, so the whole-file read costs one allocation
// instead of io.ReadAll's repeated append-and-copy growth (measured 2.1x the
// file size in total allocation for a 128 MiB file, 1.0x once presized). The
// hint is advisory: growth still reads completely subject to an optional
// maxBytes bound; exceeding a positive bound returns a budget error. An
// implausible size falls back to unhinted growth.
func readAllSizedBounded(f *os.File, size, maxBytes int64) ([]byte, error) {
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
		size = min(size, maxBytes)
	}
	var buf bytes.Buffer
	if size > 0 && size < math.MaxInt32 {
		buf.Grow(int(size) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(buf.Len()) > maxBytes {
		return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	return buf.Bytes(), nil
}

// readPhysicalFileEvidence hashes the exact buffer returned to the caller from
// one file-handle read. Metadata and path identity checks bound replacement or
// in-place drift during that read without doubling file I/O or peak memory.
func readPhysicalFileEvidence(absPath string) ([]byte, physicalReadEvidence, error) {
	return readPhysicalFileEvidenceObserved(absPath, nil)
}

func readPhysicalFileEvidenceObserved(absPath string, afterRead func()) ([]byte, physicalReadEvidence, error) {
	return readPhysicalFileEvidenceObservedBounded(absPath, afterRead, 0)
}

func readPhysicalFileEvidenceBounded(absPath string, maxBytes int64) ([]byte, physicalReadEvidence, error) {
	return readPhysicalFileEvidenceObservedBounded(absPath, nil, maxBytes)
}

func readPhysicalFileEvidenceObservedBounded(absPath string, afterRead func(), maxBytes int64) ([]byte, physicalReadEvidence, error) {
	return readPhysicalFileEvidenceObservedBoundedBuffer(absPath, afterRead, maxBytes, nil)
}

// scratch is request-owned verification workspace, never returned content or
// cached source authority. Reusing it across a pending-file scan preserves both
// full reads/hashes and every physical identity check while avoiding one 32KiB
// io.Copy allocation per file. Existing callers retain their nil-buffer path.
func readPhysicalFileEvidenceObservedBoundedBuffer(absPath string, afterRead func(), maxBytes int64, scratch []byte) ([]byte, physicalReadEvidence, error) {
	linkInfo, err := os.Lstat(absPath)
	if err != nil {
		return nil, physicalReadEvidence{}, fmt.Errorf("could not inspect physical path: %w", err)
	}
	if !linkInfo.Mode().IsRegular() && linkInfo.Mode()&os.ModeSymlink == 0 {
		return nil, physicalReadEvidence{}, fmt.Errorf("physical evidence requires a regular file, got %s", linkInfo.Mode().Type())
	}
	resolvedBefore, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, physicalReadEvidence{}, fmt.Errorf("could not resolve physical file: %w", err)
	}
	f, err := openPhysicalEvidenceFile(absPath)
	if err != nil {
		return nil, physicalReadEvidence{}, fmt.Errorf("could not open physical file: %w", err)
	}
	defer f.Close()

	content, evidence, after, err := readPhysicalEvidenceDescriptor(f, afterRead, maxBytes, scratch)
	if err != nil {
		return nil, physicalReadEvidence{}, err
	}
	pathInfo, err := os.Stat(absPath)
	if err != nil {
		return nil, physicalReadEvidence{}, fmt.Errorf("could not verify physical path: %w", err)
	}
	resolvedAfter, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, physicalReadEvidence{}, fmt.Errorf("could not verify physical path resolution: %w", err)
	}
	if filepath.Clean(resolvedBefore) != filepath.Clean(resolvedAfter) ||
		!samePhysicalFileVersion(after, pathInfo) {
		return nil, physicalReadEvidence{}, errPhysicalFileMoved
	}

	evidence.resolvedPath = resolvedAfter
	evidence.symlinkResolved = linkInfo.Mode()&os.ModeSymlink != 0
	return content, evidence, nil
}

// readPhysicalEvidenceDescriptor preserves the same full-buffer read, second
// streaming hash and descriptor version checks for both physical path readers.
// Path and parent identity remain the responsibility of their respective caller.
func readPhysicalEvidenceDescriptor(f *os.File, afterRead func(), maxBytes int64, scratch []byte) ([]byte, physicalReadEvidence, os.FileInfo, error) {
	before, err := f.Stat()
	if err != nil {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("could not stat physical file: %w", err)
	}
	if !before.Mode().IsRegular() {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("physical evidence requires a regular file, got %s", before.Mode().Type())
	}
	if maxBytes > 0 && before.Size() > maxBytes {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	content, err := readAllSizedBounded(f, before.Size(), maxBytes)
	if err != nil {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("could not read physical file: %w", err)
	}
	sum := sha256.Sum256(content)
	if afterRead != nil {
		afterRead()
	}

	// Verify the snapshot with a second streaming hash on the same handle.
	// This doubles I/O only for explicit physical evidence, while retaining one
	// full buffer and detecting in-place same-size rewrites whose mtime was
	// restored. Metadata-only checks cannot prove that invariant.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("could not rewind physical file for verification: %w", err)
	}
	verificationHash := sha256.New()
	var verificationReader io.Reader = f
	if maxBytes > 0 {
		verificationReader = io.LimitReader(f, maxBytes+1)
	}
	if len(scratch) == 0 {
		scratch = nil
	}
	verifiedBytes, err := io.CopyBuffer(verificationHash, verificationReader, scratch)
	if err != nil {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("could not verify physical file content: %w", err)
	}
	if maxBytes > 0 && verifiedBytes > maxBytes {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	if !bytes.Equal(sum[:], verificationHash.Sum(nil)) {
		return nil, physicalReadEvidence{}, nil, errPhysicalFileMoved
	}

	after, err := f.Stat()
	if err != nil {
		return nil, physicalReadEvidence{}, nil, fmt.Errorf("could not restat physical file: %w", err)
	}
	if !samePhysicalFileVersion(before, after) {
		return nil, physicalReadEvidence{}, nil, errPhysicalFileMoved
	}
	return content, physicalReadEvidence{
		contentSHA256: hex.EncodeToString(sum[:]),
		byteCount:     len(content),
		readAt:        time.Now().UTC(),
	}, after, nil
}

func (s *Server) handleReadFile(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rawPath, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	// Admission before any work: a fidelity_globs value that breaks a size
	// bound refuses the request. Dropping the offending rule would rewrite
	// a first-match policy silently — an over-budget `omit` disappearing
	// lets a later `full` win, and the content the caller asked to hide
	// comes back in a response that looks like a normal success. Parsed
	// here rather than at the point of use so a malformed request cannot
	// be served by a path that happens not to reach the compressor.
	fidelityRules, fidelityErr := parseFidelityGlobs(req.GetString("fidelity_globs", ""))
	if fidelityErr != nil {
		return mcp.NewToolResultError("read_file: " + fidelityErr.Error()), nil
	}
	physicalEvidenceRequested, evidenceErr := parsePhysicalEvidenceRequest(req)
	if evidenceErr != nil {
		return mcp.NewToolResultError(evidenceErr.Error()), nil
	}

	releaseInteractiveRead := func() {}
	defer func() { releaseInteractiveRead() }()
	var (
		absPath, relPath  string
		viewURI           string
		content           []byte
		diskContent       []byte
		physicalEvidence  physicalReadEvidence
		servedFromOverlay bool
		utf16Decoded      bool
	)

	grant, granted := s.fileGrant(ctx, req, rawPath)
	if files := refViewFilesFor(ctx); files != nil {
		// The view is a committed tree, so there is no file on disk to stat,
		// hash or confine — the bytes come out of the object store and the
		// location they came from is the view's own identity.
		if physicalEvidenceRequested {
			return mcp.NewToolResultError(
				"physical_evidence describes a file on disk, and this request reads a committed tree " +
					"that is not checked out anywhere"), nil
		}
		bytes, rel, viewErr := readViewFile(ctx, files, rawPath)
		if viewErr != nil {
			return mcp.NewToolResultError(viewErr.Error()), nil
		}
		bytes, utf16Decoded = decodedSourceForRead(bytes)
		content = bytes
		relPath = files.graphPath(rel)
		viewURI = files.uri(rel)
		// The URI stands in for the absolute path in the language probe: it
		// carries the extension, and nothing can open it.
		absPath = viewURI
	} else if granted {
		absPath, relPath = grant.Path, grant.node.FilePath
		diskContent, physicalEvidence, err = grant.read(0)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		content, err = grant.currentContent(diskContent)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		servedFromOverlay = grant.overlay != nil
		content, utf16Decoded = decodedSourceForRead(content)
	} else if installedSkillPath(rawPath) {
		// Gortex installs its own skills outside repository roots. Read those
		// exact files without widening the resolver shared by mutation tools.
		absPath = filepath.Clean(rawPath)
		relPath = absPath
		diskContent, physicalEvidence, err = s.readInstalledSkillFile(absPath)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		content = diskContent
	} else {
		var resolveErr error
		absPath, relPath, resolveErr = s.resolveReadPath(ctx, rawPath)
		if resolveErr != nil {
			return mcp.NewToolResultError(resolveErr.Error()), nil
		}
		// resolveFilePath has already checked the selected checkout. Recheck
		// against the opened file's identity below, not the same input again.
		sourceView := sourceRequestView(ctx)
		overlayContent, overlayPresent, overlayDeleted, overlayBaseSHA := s.sourceOverlayFile(ctx, absPath)
		if sourceView != nil && overlayDeleted {
			return mcp.NewToolResultError("file is deleted in the current editor buffer"), nil
		}
		if !overlayPresent {
			releaseInteractiveRead = s.beginEditedFileRead(ctx, absPath)
		}
		info, statErr := os.Stat(absPath)
		if statErr != nil && (sourceView == nil || !overlayPresent || physicalEvidenceRequested) {
			return mcp.NewToolResultError(fmt.Sprintf("could not stat file: %v", statErr)), nil
		}
		if info != nil && info.IsDir() {
			return mcp.NewToolResultError(fmt.Sprintf("path %q is a directory", rawPath)), nil
		}
		if info != nil && !info.Mode().IsRegular() {
			return mcp.NewToolResultError(fmt.Sprintf("path %q is not a regular file (%s)", rawPath, info.Mode().Type())), nil
		}

		if physicalEvidenceRequested || (sourceView != nil && info != nil) {
			var readErr error
			read := readPhysicalFileEvidence
			if s.physicalEvidenceOverride != nil {
				read = s.physicalEvidenceOverride
			}
			diskContent, physicalEvidence, readErr = read(absPath)
			if readErr != nil {
				return mcp.NewToolResultError(readErr.Error()), nil
			}
			// Bind confinement to the resolved target that supplied the hashed
			// bytes. Re-resolving only absPath is insufficient when a symlink is
			// retargeted outside the repo for the read and restored afterward.
			if guardErr := s.guardResolvedPathWithinRepo(ctx, absPath, physicalEvidence.resolvedPath); guardErr != nil {
				return mcp.NewToolResultError(guardErr.Error()), nil
			}
			if guardErr := s.guardViewPathConfinement(ctx, physicalEvidence.resolvedPath); guardErr != nil {
				return mcp.NewToolResultError(guardErr.Error()), nil
			}
			if sourceView != nil && !requestViewPathRoot(ctx).contains(physicalEvidence.resolvedPath) {
				return mcp.NewToolResultError("resolved source path is outside the selected checkout"), nil
			}
			// Also reject a path retargeted outside after the evidence snapshot.
			if guardErr := s.guardSymlinkWithinRepo(ctx, absPath); guardErr != nil {
				return mcp.NewToolResultError(guardErr.Error()), nil
			}
		}

		// Honour the editor-buffer overlay if one is active for this path. A
		// drifted overlay is already rejected upstream by the overlay view
		// guard; what reaches here is a live buffer, which we flag as such so
		// the caller knows the bytes are an unsaved editor view, not disk.
		if sourceView != nil && overlayPresent {
			if expected := normalizeExpectedSHA(overlayBaseSHA); expected != "" && (info == nil || gitBlobSHA(diskContent) != expected) {
				return mcp.NewToolResultError("overlay drift: current disk bytes differ from the editor buffer base"), nil
			}
			content = []byte(overlayContent)
			servedFromOverlay = true
		} else if buf, ok := s.overlayContentFor(ctx, absPath); ok {
			content = []byte(buf)
			servedFromOverlay = true
		} else if physicalEvidenceRequested || sourceRequestView(ctx) != nil {
			content = diskContent
		} else {
			b, rerr := readRegularFile(absPath)
			if rerr != nil {
				return mcp.NewToolResultError(fmt.Sprintf("could not read file: %v", rerr)), nil
			}
			// Decode a UTF-16 source so the served text matches what the
			// indexer extracted (#846); the indexer holds symbols from the
			// decoded file, so serving raw NUL-interleaved bytes makes
			// discovery and reads disagree.
			diskContent = b
			b, utf16Decoded = decodedSourceForRead(b)
			content = b
		}
	}

	releaseInteractiveRead() // before graph/projection queries; this marker covered physical read-back only
	releaseInteractiveRead = func() {}
	originalBytes := len(content)
	sourceHead := content[:min(512, len(content))]
	allowSecrets := req.GetBool("allow_secrets", false)
	secretsRedacted := false
	grantConfigRedacted := false
	if granted {
		var red string
		red, grantConfigRedacted = grant.redact(s, content, allowSecrets)
		if physicalEvidenceRequested && servedFromOverlay && !allowSecrets {
			disk, _ := decodedSourceForRead(diskContent)
			_, grantConfigRedacted = grant.redact(s, disk, false)
		}
		if grantConfigRedacted && physicalEvidenceRequested {
			return mcp.NewToolResultError("physical_evidence for redacted content requires allow_secrets=true"), nil
		}
		if red != string(content) {
			content = []byte(red)
			secretsRedacted = true
		}
	}

	// Line-window: when offset/limit are given, return only that slice of
	// the file's lines. This is the bounded-read path for large files — the
	// salience/compress transforms below reshape a whole body, whereas a
	// window is a plain "lines M..N" cut the caller asked for explicitly.
	rawFull := content
	origHasTrailingNewline := bytes.HasSuffix(content, []byte("\n"))
	requestedOffset := req.GetInt("offset", 0)
	requestedLimit := req.GetInt("limit", 0)
	windowed := false
	var winStart, winEnd, winTotal int
	if requestedOffset > 0 || requestedLimit > 0 {
		content, windowed, winStart, winEnd, winTotal = windowFileLines(content, requestedOffset, requestedLimit)
	}

	isBinary := looksBinary(content)
	bodiesElided := false
	compressionPending := false
	compressionBound := false
	var compressionSymbols []*graph.Node
	var keptSymbols []string
	var language string
	if granted || sourceRequestView(ctx) != nil {
		language = s.detectLanguageForContent(absPath, sourceHead)
	} else {
		language = s.detectLanguageForPath(ctx, absPath, relPath)
	}
	compressBodies := req.GetBool("compress_bodies", false)
	compress := func(src []byte) ([]byte, bool) { return src, false }
	keepSpec := req.GetString("keep", "")
	fidelityGlobsSpec := req.GetString("fidelity_globs", "")
	textMode := s.useTextReadFormat(ctx, req)
	preTransformLines := 0
	if textMode && !isBinary && !windowed {
		preTransformLines = countSourceLines(content, origHasTrailingNewline)
	}
	// Graph-dependent compression must use the same current file as its
	// source bytes. Ordinary raw reads and unsupported eliders stay untouched.
	if compressBodies && keepSpec != "" && elide.IsSupported(language) && sourceRequestView(ctx) == nil && refViewFilesFor(ctx) == nil && !granted && !installedSkillPath(rawPath) {
		ctx, err = s.ensureProjected(ctx, []string{relPath})
		if err != nil {
			return s.metadataReadError(ctx, req, err), nil
		}
		if !servedFromOverlay {
			var entry *projectionEntry
			if facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts); ok {
				facts.mu.RLock()
				entry = facts.entries[pathkey.MutationKey(absPath)]
				facts.mu.RUnlock()
				if entry != nil && (!liveProjectionForAcknowledgement(entry) || entry.rawHash != blake3.Sum256(diskContent)) {
					return mcp.NewToolResultError(errProjectedSourceMoved.Error()), nil
				}
			}
			if entry != nil {
				compressionSymbols = entry.layer.FileNodes(relPath)
				compressionBound = true
			} else {
				compressionSymbols, compressionBound = s.readFileCompressionSymbols(ctx, absPath, relPath, content)
			}
			compressionPending = !compressionBound
		}
	}
	// Tool-call observer: credit the recent search for the symbols in
	// the file the agent is reading.
	var fileSymbols []*graph.Node
	if sourceRequestView(ctx) == nil && !compressionPending {
		afterFreshSymbolAcceptance(ctx, func() { s.creditFileConsumption(ctx, relPath) })
		// Compression and frecency consume nodes only. Keep the selected
		// request reader without fetching every symbol's unused adjacency.
		fileSymbols = s.engineFor(ctx).Reader().GetFileNodes(relPath)
	}
	if !compressionPending && compressBodies && language != "" && elide.IsSupported(language) {
		symbols := fileSymbols
		if compressionBound {
			symbols = compressionSymbols // Never re-query ranges after their proof.
		}
		keepPred, resolved := resolveKeepPredicate(keepSpec, symbols)
		decide := fidelityDecideForPath(fidelityRules, relPath)
		compress = func(src []byte) ([]byte, bool) {
			out, eerr := elide.CompressWith(src, language, elide.Options{Keep: keepPred, Decide: decide})
			if eerr != nil || len(out) == len(src) {
				return src, false
			}
			return out, true
		}
		if content, bodiesElided = compress(content); bodiesElided {
			keptSymbols = resolved
		}
	}

	// Salience truncation: collapse leaf-statement runs (and head-cut
	// non-code files) when the file is still over the max_lines budget.
	salienceTruncated := false
	maxLines := req.GetInt("max_lines", 0)
	if maxLines > 0 {
		if out, truncated, _ := elide.SalienceTruncate(content, language, maxLines); truncated {
			content = out
			salienceTruncated = true
		}
	}

	// Record the access for frecency credit on any node defined in
	// this file. read_file is a heavy access (full file), so we
	// credit every defined symbol — keeps the "agent is working in
	// this area" signal aligned with how the agent burned its
	// budget.
	afterFreshSymbolAcceptance(ctx, func() {
		s.sessionFor(ctx).recordFile(relPath)
		for _, n := range fileSymbols {
			if n == nil || n.Kind == graph.KindFile {
				continue
			}
			s.frecency.Record(n.ID)
		}
	})

	// Withhold secret-shaped values from config / data-leaf files unless the
	// caller explicitly opts out. Keys stay readable; only secret-shaped values
	// are replaced.
	//
	// A window, elided bodies and a line budget can all cut away the line that
	// marks the ones below it as secret: a Kubernetes `kind: Secret` header, a PEM
	// BEGIN marker, or a YAML/JSON credential key above its value. When the file
	// may hold such a secret, redact the whole file first and make the same cuts
	// in the result. Redaction keeps the line count, so the window stays the same.
	// Every other file is redacted after the cuts, without a full-file scan.
	// Only a file that is binary as a whole is left alone: a NUL byte far down in a
	// text file must not switch redaction off for the window around it.
	//
	// !allowSecrets and redactConfigSecretsEnabled are intentional short-circuits
	// before scanning or copying rawFull (maybeRedactConfigLeaf enforces both too).
	if !granted && (!isBinary || !looksBinary(rawFull)) && !allowSecrets && s.redactConfigSecretsEnabled(relPath) {
		configLeaf := isConfigLeafContent(language, relPath, "")
		if (windowed || bodiesElided || salienceTruncated) && secretredact.NeedsWholeFileRedaction(relPath, rawFull, configLeaf) {
			if int64(len(rawFull)) > readFileWholeFileRedactionLimit() {
				return mcp.NewToolResultError("cannot safely redact multiline credentials in a partial read of a file this large; read the whole file instead"), nil
			}
			if redFull, did := s.maybeRedactConfigLeaf(language, relPath, allowSecrets, string(rawFull)); did {
				red := []byte(redFull)
				if windowed {
					red, _, _, _, _ = windowFileLines(red, requestedOffset, requestedLimit)
				}
				if bodiesElided {
					red, _ = compress(red)
				}
				if salienceTruncated {
					red, _, _ = elide.SalienceTruncate(red, language, maxLines)
				}
				if !bytes.Equal(red, content) {
					content = red
					secretsRedacted = true
				}
			}
		} else if red, did := s.maybeRedactConfigLeaf(language, relPath, allowSecrets, string(content)); did {
			content = []byte(red)
			secretsRedacted = true
		}
	}

	// The digest's scope is the full disk buffer, so the secret-intent gate has
	// to be judged on those bytes rather than on whatever survived into the
	// response. Keying it off secretsRedacted let any transform that dropped the
	// secret-shaped lines first — an offset/limit window, a max_lines cut —
	// leave hits at zero, so the gate stayed silent and the full-file digest of
	// a secrets file shipped anyway. Judged on diskContent the window no longer
	// matters. An overlay buffer carrying secrets the file on disk does not is
	// now allowed through, which is correct: the digest describes disk, and the
	// overlay bytes are still redacted in the response.
	if !granted && physicalEvidenceRequested && !allowSecrets {
		if s.configLeafWouldRedact(language, relPath, string(diskContent)) {
			return mcp.NewToolResultError("physical_evidence for redacted content requires allow_secrets=true"), nil
		}
	}

	maxChars := req.GetInt("max_chars", 0)
	preMaxCharsLines := 0
	if textMode && !isBinary && !windowed && maxChars > 0 {
		preMaxCharsLines = countSourceLines(content, origHasTrailingNewline)
	}
	content, maxCharsTruncated := capReadFileContent(content, maxChars, isBinary)

	if view := sourceRequestView(ctx); view != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if view.freshness != nil {
			view.freshness.fresh = true
		}
	}

	// Base non-window omission notes are computed ahead of text-mode windowing
	// so fitReadFileTextWindow measures exact header bytes before slicing.
	baseOmissions := pathOmissions(relPath)
	if servedFromOverlay {
		baseOmissions = append(baseOmissions, omission("overlay",
			"served from an active editor-buffer overlay, not the file currently on disk"))
	}
	if isBinary {
		baseOmissions = append(baseOmissions, omission("binary",
			"file is binary — the content field holds raw bytes, not source text"))
	}
	if bodiesElided {
		baseOmissions = append(baseOmissions, omission("compressed",
			"function and method bodies replaced with elided stubs; signatures and structure kept"))
	}
	if salienceTruncated {
		baseOmissions = append(baseOmissions, omission("truncated",
			"oversized source reduced toward its control-flow skeleton; runs of leaf statements collapsed"))
	}
	if maxCharsTruncated {
		baseOmissions = append(baseOmissions, omission("content_truncated",
			fmt.Sprintf("content limited to max_chars=%d encoded bytes at a valid UTF-8 boundary", maxChars)))
	}
	if utf16Decoded {
		baseOmissions = append(baseOmissions, utf16DecodedOmission())
	}
	var secretsOmission map[string]any
	if secretsRedacted {
		detail := "secret-shaped values in this config file were withheld; pass allow_secrets:true to read them"
		if !grantConfigRedacted && !isConfigLeafContent(language, relPath, string(diskContent)) {
			detail = "credential-shaped values (private keys, provider tokens) in this file were withheld; pass allow_secrets:true to read them"
		}
		secretsOmission = omission("secrets_withheld", detail)
	}

	var sourceEvidence map[string]any
	if sourceRequestView(ctx) != nil {
		source := "disk"
		if servedFromOverlay {
			source = "overlay"
		}
		sourceEvidence = map[string]any{"verified": true, "content_source": source, "byte_count": originalBytes}
	}
	servedFrom := ""
	if servedFromOverlay {
		servedFrom = "overlay"
	}
	if viewURI != "" {
		servedFrom = "view"
	}

	var (
		precomputedDeps       []string
		dependentsHeader      string
		budgetWindowed        bool
		singleLineTruncated   bool
		binaryBudgetTruncated bool
		budgetTruncated       bool
		budgetOmission        map[string]any
		textWindowMeta        readFileTextFitOutput
	)
	baseAltered := servedFromOverlay || isBinary || bodiesElided || salienceTruncated || secretsRedacted || maxCharsTruncated || utf16Decoded || !utf8.Valid(content)
	if textMode {
		if sourceRequestView(ctx) == nil {
			precomputedDeps = s.fileDependents(ctx, relPath)
			if len(precomputedDeps) > 0 {
				dependentsHeader = fileDependentsNote(precomputedDeps)
			}
		}
		fitOmissions := append([]map[string]any(nil), baseOmissions...)
		if secretsOmission != nil {
			fitOmissions = append(fitOmissions, secretsOmission)
		}
		var physMeta readFileTextPhysicalMeta
		if physicalEvidenceRequested {
			contentSource := "disk"
			if servedFromOverlay {
				contentSource = "overlay"
			}
			physMeta = readFileTextPhysicalMeta{
				requested:       true,
				resolvedPath:    physicalEvidence.resolvedPath,
				byteCount:       physicalEvidence.byteCount,
				contentSHA256:   physicalEvidence.contentSHA256,
				contentSource:   contentSource,
				symlinkResolved: physicalEvidence.symlinkResolved,
				readAt:          readFileReadAtPlaceholder,
			}
		}
		budget := s.effectiveToolBudget(ctx, "read_file", req)
		textWindowMeta = fitReadFileTextWindow(readFileTextFitInput{
			relPath:                relPath,
			language:               language,
			content:                content,
			originalBytes:          originalBytes,
			origHasTrailingNewline: origHasTrailingNewline,
			preTransformLines:      preTransformLines,
			preMaxCharsLines:       preMaxCharsLines,
			windowed:               windowed,
			winStart:               winStart,
			winEnd:                 winEnd,
			winTotal:               winTotal,
			requestedOffset:        requestedOffset,
			requestedLimit:         requestedLimit,
			compressBodies:         compressBodies,
			keepSpec:               keepSpec,
			maxLines:               maxLines,
			maxChars:               maxChars,
			fidelityGlobs:          fidelityGlobsSpec,
			isBinary:               isBinary,
			bodiesElided:           bodiesElided,
			salienceTruncated:      salienceTruncated,
			maxCharsTruncated:      maxCharsTruncated,
			compressionPending:     compressionPending,
			servedFrom:             servedFrom,
			viewURI:                viewURI,
			dependentsHeader:       dependentsHeader,
			sourceEvidence:         sourceEvidence,
			physical:               physMeta,
			baseContentAltered:     baseAltered,
			baseOmissions:          fitOmissions,
			budget:                 budget,
			displayBudget:          displayBudgetForNotice(ctx, budget),
			viewReserve:            viewRiderReserveBytes(ctx),
			facade:                 isFacadeCall(ctx),
			allowSecrets:           allowSecrets,
			explicitText:           s.explicitTextFormatOverride(ctx, req),
			viewSelector:           explicitRequestViewSelector(ctx),
		})
		content = textWindowMeta.content
		windowed = textWindowMeta.windowed
		winStart = textWindowMeta.winStart
		winEnd = textWindowMeta.winEnd
		winTotal = textWindowMeta.winTotal
		budgetWindowed = textWindowMeta.budgetWindowed
		singleLineTruncated = textWindowMeta.singleLineTruncated
		binaryBudgetTruncated = textWindowMeta.binaryBudgetTruncated
		budgetTruncated = textWindowMeta.budgetTruncated
		budgetOmission = textWindowMeta.budgetOmission
	}

	result := map[string]any{
		"path":           relPath,
		"language":       language,
		"bytes":          len(content),
		"original_bytes": originalBytes,
		"content":        string(content),
	}
	if compressionPending {
		result["compression_state"] = "pending"
		result["compression_reason"] = "source_projection_unavailable"
	}
	if sourceEvidence != nil {
		result["source_evidence"] = sourceEvidence
	}
	if maxCharsTruncated {
		result["content_truncated"] = true
		result["max_chars"] = maxChars
	}
	if secretsRedacted {
		result["secrets_redacted"] = true
	}
	if servedFromOverlay {
		result["served_from"] = "overlay"
	}
	if viewURI != "" {
		// The file has no location outside the view, so the view's identity is
		// the location: no absolute path is reported, and the one that is
		// reported resolves only against this exact content.
		result["served_from"] = "view"
		result["view_uri"] = viewURI
	}
	if bodiesElided {
		result["bodies_elided"] = true
		if len(keptSymbols) > 0 {
			result["kept_symbols"] = keptSymbols
		}
	}
	if salienceTruncated {
		result["salience_truncated"] = true
	}
	if windowed {
		result["window"] = map[string]any{
			"start_line":  winStart,
			"end_line":    winEnd,
			"total_lines": winTotal,
		}
	}
	if physicalEvidenceRequested {
		contentAltered := baseAltered || windowed || budgetWindowed || singleLineTruncated || binaryBudgetTruncated || budgetTruncated
		contentSource := "disk"
		if servedFromOverlay {
			contentSource = "overlay"
		}
		result["resolved_path"] = physicalEvidence.resolvedPath
		result["file_kind"] = "regular"
		result["byte_count"] = physicalEvidence.byteCount
		result["content_sha256"] = physicalEvidence.contentSHA256
		result["hash_algorithm"] = "sha256"
		result["hash_scope"] = "full_file"
		result["hash_source"] = "disk"
		result["content_source"] = contentSource
		result["disk_verified"] = true
		result["same_buffer_as_content"] = !contentAltered
		result["symlink_resolved"] = physicalEvidence.symlinkResolved
	}

	// Omission notes: tell the model what the payload deliberately
	// leaves out or reshapes, so it does not reason about absent code.
	omissions := make([]map[string]any, 0, len(baseOmissions)+2)
	omissions = append(omissions, baseOmissions...)
	if windowed && !budgetWindowed && !singleLineTruncated {
		omissions = append(omissions, omission("windowed",
			fmt.Sprintf("returned lines %d-%d of %d; the rest of the file was not included (offset/limit window)", winStart, winEnd, winTotal)))
	}
	if secretsOmission != nil {
		omissions = append(omissions, secretsOmission)
	}
	if budgetOmission != nil {
		omissions = append(omissions, budgetOmission)
	}
	if len(omissions) > 0 {
		result["omissions"] = omissions
	}

	etag := computeETag(result)
	if ifNoneMatch := req.GetString("if_none_match", ""); ifNoneMatch != "" && ifNoneMatch == etag {
		return notModifiedResult(etag), nil
	}
	result["etag"] = etag
	if physicalEvidenceRequested {
		// Keep the observation timestamp outside the ETag so conditional reads
		// remain stable while the verified disk bytes are unchanged.
		result["read_at"] = physicalEvidence.readAt.Format(time.RFC3339Nano)
	}

	// Server-side accounting only — read_file is the heaviest source
	// fetch and must show up in the savings ledger even when nothing
	// was saved (an uncompressed read returns the whole file, so
	// returned == baseline and only the call is counted). Recorded
	// after the conditional-fetch return so a not_modified turnaround
	// books nothing and skips the tokenization entirely.
	if !isBinary {
		contentStr := string(content)
		returned := tokens.CachedCountInt64(contentStr)
		fullFile := returned
		if bodiesElided || salienceTruncated || windowed || maxCharsTruncated || budgetWindowed || singleLineTruncated || binaryBudgetTruncated || budgetTruncated {
			fullFile = int64(tokens.EstimateFromSample(originalBytes, contentStr))
		}
		stats := s.tokenStatsFor(ctx)
		afterFreshSymbolAcceptance(ctx, func() {
			stats.creditFile(absPath)
			stats.record(s.fileAttributionNode(relPath, language), "read_file", returned, fullFile)
		})
	}

	if sourceRequestView(ctx) == nil {
		if textMode {
			if len(precomputedDeps) > 0 {
				result["dependents"] = precomputedDeps
				result["dependents_header"] = dependentsHeader
			}
		} else {
			s.attachFileDependents(ctx, result, relPath)
		}
	}

	// Record only unmodified disk text (including complete line windows),
	// after conditional reads have returned and before choosing the format.
	if file, ok := ctx.Value(diskReadFileKey{}).(*string); ok && viewURI == "" && !baseAltered && !singleLineTruncated && !budgetTruncated {
		*file = relPath
	}
	if textMode {
		return s.renderReadFileText(ctx, result, textWindowMeta), nil
	}
	if s.isTOON(ctx, req) {
		return returnTOON(result)
	}
	return s.respondJSONOrTOON(ctx, req, result)
}

// detectLanguageForPath resolves the language code for a file. Prefers
// the indexed file node's Node.Language (canonical: same code the
// extractor stamped at index time). Falls back to the parser
// Registry's extension-based detection so unindexed files (or files
// outside any tracked repo) still get a language tag.
func (s *Server) detectLanguageForPath(ctx context.Context, absPath, relPath string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ""
	}
	// File nodes use the graph path as their canonical identity, including
	// the repo prefix. Language attribution needs that one selected node,
	// never the file's declarations or adjacency. Legacy custom identities
	// use the bounded registry/content fallback below.
	// Source-only reads still bypass graph evidence entirely.
	if sourceRequestView(ctx) == nil {
		reader := s.readerFor(ctx)
		var node *graph.Node
		var err error
		switch checked := reader.(type) {
		case interface {
			GetNodeContext(context.Context, string) (*graph.Node, error)
		}:
			node, err = checked.GetNodeContext(ctx, relPath)
		case interface {
			GetNodesByIDsContext(context.Context, []string) (map[string]*graph.Node, error)
		}:
			var nodes map[string]*graph.Node
			nodes, err = checked.GetNodesByIDsContext(ctx, []string{relPath})
			node = nodes[relPath]
		default:
			if reader != nil {
				node = reader.GetNode(relPath)
			}
		}
		if ctx.Err() != nil {
			return ""
		}
		// Attribution is best effort, including after a committed operation:
		// a failed checked read uses the registry, never a late tool refusal.
		if err == nil && node != nil && node.ID == relPath && node.Kind == graph.KindFile && node.FilePath == relPath && node.Language != "" && s.nodeInSessionScope(ctx, node) {
			return node.Language
		}
	}
	// Fall back to the parser registry from whichever indexer owns
	// the file. In multi-repo mode, every indexer holds the same
	// registry instance; in single-repo mode we ask the lone indexer.
	//
	// A bounded prefix read lets the registry's content probe place
	// an ambiguous extension (.h, .m) or an unknown-extension script.
	var head []byte
	if f, err := openRegularFile(absPath); err == nil {
		buf := make([]byte, 512)
		if n, _ := f.Read(buf); n > 0 {
			head = buf[:n]
		}
		_ = f.Close()
	}
	return s.detectLanguageForContent(absPath, head)
}

func (s *Server) detectLanguageForContent(absPath string, head []byte) string {
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				if reg := idx.Registry(); reg != nil {
					if lang, ok := reg.DetectLanguageContent(absPath, head); ok {
						return lang
					}
				}
			}
		}
	}
	if s.indexer != nil {
		if reg := s.indexer.Registry(); reg != nil {
			if lang, ok := reg.DetectLanguageContent(absPath, head); ok {
				return lang
			}
		}
	}
	return ""
}
