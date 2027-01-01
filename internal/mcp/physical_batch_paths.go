package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/pathguard"
)

// resolvePhysicalBatchPath never asks the ordinary resolver to infer a checkout:
// that heuristic probes candidates with Stat before checking confinement. Both
// preview and execution already have exactly one selected source view.
func (s *Server) resolvePhysicalBatchPath(ctx context.Context, rawPath string) (absPath, relPath string, err error) {
	view := physicalEditRequestView(ctx)
	if view == nil || view.viewRoot == "" {
		return "", "", fmt.Errorf("%w: physical batch requires a selected working copy", errPathUnresolved)
	}
	bare := false
	rel := filepath.Clean(rawPath)
	if filepath.IsAbs(rawPath) {
		rel, err = filepath.Rel(view.viewRoot, rel)
		if err != nil || filepath.Join(view.viewRoot, rel) != filepath.Clean(rawPath) {
			return "", "", fmt.Errorf("%w: %q is outside selected working copy", errPathEscape, rawPath)
		}
	} else {
		root := requestViewPathRoot(ctx)
		shadowed := func(first string) bool {
			exists, err := physicalBatchCandidate(view.viewRoot, first, view.sourceRootInfo)
			return err != nil || exists
		}
		c := classifyRelativeViewPath(s.repoPrefixesSnapshot(), root, SessionCWDFromContext(ctx), s.primaryRootForView(root), rawPath, false, shadowed)
		switch c.kind {
		case viewPathEscaped, viewPathTrackedForeign:
			return "", "", fmt.Errorf("%w: %q is outside selected working copy", errPathEscape, rawPath)
		case viewPathBare:
			bare = s.multiIndexer != nil
		}
		rel = filepath.Clean(filepath.FromSlash(c.rel))
	}
	if rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("%w: %q is not a file within the selected working copy", errPathEscape, rawPath)
	}
	exists, err := physicalBatchCandidate(view.viewRoot, rel, view.sourceRootInfo)
	if err != nil {
		return "", "", err
	}
	if bare {
		if err := s.guardPhysicalBatchAnchor(ctx, view, rel, exists); err != nil {
			return "", "", err
		}
	}
	absPath = filepath.Join(view.viewRoot, rel)
	// The lease-bound guard alone is a no-op on a preview. Check the named
	// entry and its target before the planner can inspect aliases.
	if err := guardCheckoutMutationRootPath(view.viewRoot, absPath); err != nil {
		return "", "", err
	}
	if err := s.guardSymlinkWithinRepo(ctx, absPath); err != nil {
		return "", "", err
	}
	return absPath, joinRepoPrefix(view.sourceRepoPrefix, filepath.ToSlash(rel)), nil
}

// As in anchorUnprefixedExisting, a bare path across repositories must
// already exist in exactly one visible repo. A foreign match can only veto
// the edit, never select another root. An unsafe probe is not a miss.
func (s *Server) guardPhysicalBatchAnchor(ctx context.Context, view *requestView, rel string, exists bool) error {
	allowed, bound := s.sessionWorkspaceRepoSet(ctx)
	visible, selected := 0, false
	for _, prefix := range s.multiIndexer.RepoPrefixes() {
		if prefix == "" || bound && !allowed[prefix] {
			continue
		}
		visible++
		if prefix == view.sourceRepoPrefix {
			selected = true
			continue
		}
		root, ok := s.multiIndexer.RepoRoot(prefix)
		if !ok {
			continue
		}
		found, err := physicalBatchCandidate(root, rel, nil)
		if err != nil {
			return err
		}
		if found && exists {
			return fmt.Errorf("%w: path %q names a file in multiple tracked repos; prefix it with %s/", errPathUnresolved, rel, view.sourceRepoPrefix)
		}
		if found {
			return fmt.Errorf("%w: %q is outside selected working copy", errPathEscape, rel)
		}
	}
	if !selected || visible > 1 && !exists {
		return fmt.Errorf("%w: path %q has no match in the selected working copy", errPathUnresolved, rel)
	}
	return nil
}

func physicalBatchCandidate(root, rel string, expected os.FileInfo) (bool, error) {
	if expected == nil {
		// Foreign roots have no pinned source view. Don't let a replaced
		// registry entry redirect the existence probe before the walk starts.
		info, err := os.Lstat(root)
		if err != nil {
			return false, err
		}
		if pathguard.IsLink(root, info) {
			return false, fmt.Errorf("%w: linked repository root for %q", errPathEscape, rel)
		}
		expected = info
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(expected, opened) {
		return false, sourceCheckoutRootChangedError()
	}
	return walkPhysicalBatchCandidate(root, rel, dir.Lstat)
}

// Walk from the root, never Lstat a leaf through an unchecked parent. Rooted
// probes also confine a concurrent replacement of an already checked parent.
func walkPhysicalBatchCandidate(root, rel string, lstat func(string) (os.FileInfo, error)) (bool, error) {
	var name string
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		name = filepath.Join(name, part)
		info, err := lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if pathguard.IsLink(filepath.Join(root, name), info) {
			return false, fmt.Errorf("%w: physical batch path %q contains a link at %q", errPathEscape, rel, name)
		}
		if name != rel && !info.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

// The resolver derives one repo-prefixed spelling from each clean absolute
// path. Keep distinct spellings of the filesystem entry (case, hard links)
// separate for alias preflight, and keep dependent hunks in caller order.
func orderPhysicalBatchPlans(plans []plannedBatchEdit) {
	sort.Slice(plans, func(i, j int) bool {
		if plans[i].absPath != plans[j].absPath {
			return plans[i].absPath < plans[j].absPath
		}
		return plans[i].idx < plans[j].idx
	})
}
