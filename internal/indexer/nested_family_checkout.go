package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/pathkey"
)

// nestedFamilyCheckouts decides which directories below an index root are
// other checkouts of the root's own Git family — linked worktrees (or the
// main checkout) sharing the root's git common directory.
//
// Such a directory is a second copy of the repository being indexed. Walking
// it doubles the corpus, the parse and write volume, and every name the
// resolver has to disambiguate; with the bare layout (`repo/.git` bare,
// worktrees `repo/main`, `repo/<branch>`) indexing `repo/` admitted every
// worktree in full. The family mechanism already serves each worktree as its
// own view, so the walk skips them.
//
// Worktrees of OTHER repositories and submodules (a `.git` file whose git
// directory has no commondir) are not family members and keep their current
// behaviour.
type nestedFamilyCheckouts struct {
	mu       sync.Mutex
	root     string
	common   string // canonical git common dir of root, "" when none
	resolved bool
}

// rootCommonDir returns the canonical git common directory of the family root
// belongs to, or "" when root is not inside a git repository's working copy
// (or is not a bare repository itself). The answer is cached per root.
func (n *nestedFamilyCheckouts) rootCommonDir(root string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.resolved && n.root == root {
		return n.common
	}
	n.root, n.common, n.resolved = root, familyCommonDirOf(root), true
	return n.common
}

// familyCommonDirOf resolves root's family identity without a git subprocess:
// the common dir a `.git` directory or `gitdir:` file at root leads to, or
// root itself when root is a bare git directory.
func familyCommonDirOf(root string) string {
	if root == "" {
		return ""
	}
	common := ""
	if info, err := resolveWorktreeChecked(root); err == nil {
		common = info.GitCommonDir
	}
	if common == "" && isGitDir(root) {
		common = root
	}
	if common == "" {
		return ""
	}
	return canonicalDir(common)
}

func canonicalDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(dir)
}

// isFamilyCheckoutRoot reports whether dir holds a `.git` marker naming
// common: a linked worktree whose commondir is common, or a checkout whose
// `.git` directory is common itself. One Lstat for a directory without a
// marker, which is nearly every directory a walk visits.
func isFamilyCheckoutRoot(dir, common string) bool {
	if common == "" {
		return false
	}
	marker := filepath.Join(dir, ".git")
	info, err := os.Lstat(marker)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return pathkey.SamePathIdentity(canonicalDir(marker), common)
	}
	if !info.Mode().IsRegular() {
		return false
	}
	wt, err := resolveWorktreeChecked(dir)
	if err != nil || !wt.IsWorktree || wt.GitCommonDir == "" {
		return false // submodule or separate git dir: not a family member
	}
	return pathkey.SamePathIdentity(canonicalDir(wt.GitCommonDir), common)
}

// familyCheckoutDir reports whether dir — a directory strictly below root —
// is the root of another checkout of root's family. Ancestors are not
// checked; a disk walk calls this for each directory it is about to enter,
// having already entered (and so cleared) every parent.
func (idx *Indexer) familyCheckoutDir(dir, root string) bool {
	if idx.contentSource() != nil || dir == root {
		return false
	}
	common := idx.familyCheckouts.rootCommonDir(root)
	if common == "" {
		return false
	}
	return isFamilyCheckoutRoot(dir, common)
}

// inFamilyCheckout reports whether path lies in (or, for a directory, is) a
// nested checkout of root's family: some directory between root (exclusive)
// and path (inclusive for a directory, else path's parent) is a family
// checkout root. For callers that hold an explicit path rather than a walk
// position: watcher events, explicit file lists, scoped walk roots.
//
// A content-source index is lexical — its paths are synthesised under root
// and need not exist on disk — so it never consults the filesystem here.
func (idx *Indexer) inFamilyCheckout(path, root string, isDir bool) bool {
	if idx.contentSource() != nil || root == "" {
		return false
	}
	common := idx.familyCheckouts.rootCommonDir(root)
	if common == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	dir := path
	if !isDir {
		dir = filepath.Dir(path)
	}
	for dir != root && len(dir) > len(root) {
		if isFamilyCheckoutRoot(dir, common) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return false
}
