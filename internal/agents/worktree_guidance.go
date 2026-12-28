package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

// PendingAutomaticCheckoutGuidance is shared by initialize and lifecycle hooks.
// Family recognition does not grant access, and retrying frames rechecks
// admission without requiring a new MCP session.
const PendingAutomaticCheckoutGuidance = "This checkout belongs to an already tracked or configured Git family; Gortex is identifying it. " +
	"Graph calls return `view_building` until discovery completes; retry them, no reconnect is needed. Do not run `gortex track`. " +
	"Use `gortex repos explain-view` for discovery details; explicit tracking is only for a user-requested separate graph."

// FamilyRepoRoots unions declarations with the live registry without treating
// either list as an admission decision. The caller supplies its own config.
func FamilyRepoRoots(registered, configured []string) []string {
	roots := make([]string, 0, len(registered)+len(configured))
	for _, group := range [][]string{registered, configured} {
		for _, root := range group {
			if root = strings.TrimSpace(root); root != "" {
				roots = append(roots, root)
			}
		}
	}
	slices.Sort(roots)
	return slices.Compact(roots)
}

// PendingAutomaticCheckout reports whether cwd is inside a Git checkout whose
// family is already represented by one of trackedRoots, but the checkout
// itself has not reached the tracked checkout registry yet. Callers must first
// establish that cwd is not already covered; this helper only proves family
// identity.
//
// Initialize and lifecycle hooks use this distinction before recommending a
// tracking action. An unrelated repository can legitimately be explicitly
// tracked; any other checkout of an existing family is discovered
// automatically and must not be converted into a dedicated graph merely
// because reconciliation has not published its route yet. This includes both
// directions: a new linked worktree beside a tracked primary, and the primary
// checkout when a linked worktree is the family member currently tracked.
//
// The probe is read-only and filesystem-only. It walks up to the nearest .git
// entry, then reuses the indexer's canonical worktree resolver; it never runs
// Git, starts a daemon, or mutates configuration.
func PendingAutomaticCheckout(cwd string, trackedRoots []string) bool {
	_, represented := AutomaticCheckoutFamily(cwd, trackedRoots)
	return represented != ""
}

// LinkedWorktreeFamily returns the root among roots that represents target's
// Git family, or "" when none does. A linked worktree whose family is
// represented is served automatically over that root, so `gortex track` and
// the MCP track_repository tool both refuse to build it a separate graph
// unless one is asked for explicitly. When target is itself among roots it is
// already tracked or configured, a track of it creates no new graph, and the
// result is "". Callers check that target is a linked worktree first.
func LinkedWorktreeFamily(target string, roots []string) string {
	for _, root := range roots {
		if pathkey.SamePathIdentity(pathkey.CanonicalExistingRoot(root), target) {
			return ""
		}
	}
	_, family := AutomaticCheckoutFamily(target, roots)
	return family
}

// LinkedWorktreeTrackRefusal explains why a track of target is refused.
// optIn is how the caller's surface asks for a separate graph, such as
// "--as-worktree".
func LinkedWorktreeTrackRefusal(target, family, optIn string) string {
	return fmt.Sprintf("%s is a linked worktree of %s; it is served automatically over that checkout and needs no track. Pass %s to build a separate graph anyway.", target, family, optIn)
}

// ExplainViewSummary is the one-line view state shown with a refused track.
// An empty checkout state is reported as unknown.
func ExplainViewSummary(checkoutState, effectiveMode, route, reason string) string {
	if checkoutState == "" {
		checkoutState = "unknown"
	}
	return fmt.Sprintf("explain-view: checkout_state=%s, effective_mode=%s, route=%s, reason=%s", checkoutState, effectiveMode, route, reason)
}

// AutomaticCheckoutFamily returns the nearest Git checkout and the first
// configured or registered root representing its family. A nonempty second
// result proves only family identity; callers still decide admission using
// the registry/catalog. No Git process or configuration write is involved.
func AutomaticCheckoutFamily(cwd string, knownRoots []string) (checkout, represented string) {
	root := nearestGitRoot(cwd)
	if root == "" {
		return "", ""
	}
	candidate := indexer.ResolveWorktree(root)
	if candidate.GitCommonDir == "" {
		return root, ""
	}
	candidateCommon := canonicalFamilyPath(candidate.GitCommonDir)
	for _, trackedRoot := range knownRoots {
		trackedRoot = strings.TrimSpace(trackedRoot)
		if trackedRoot == "" {
			continue
		}
		tracked := indexer.ResolveWorktree(trackedRoot)
		if tracked.GitCommonDir == "" {
			continue
		}
		if pathkey.EqualPaths(candidateCommon, canonicalFamilyPath(tracked.GitCommonDir)) {
			return root, trackedRoot
		}
	}
	return root, ""
}

func nearestGitRoot(path string) string {
	return nearestGitRootWithLstat(path, os.Lstat)
}

func nearestGitRootWithLstat(path string, lstat func(string) (os.FileInfo, error)) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	current := filepath.Clean(abs)
	if info, statErr := os.Stat(current); statErr == nil && !info.IsDir() {
		current = filepath.Dir(current)
	}
	for {
		if _, err := lstat(filepath.Join(current, ".git")); err == nil {
			return current
		} else if !os.IsNotExist(err) {
			// A nearer checkout boundary is unknown, not absent. Never
			// attribute it to an ancestor family on permission/I/O failure.
			return ""
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func canonicalFamilyPath(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}
