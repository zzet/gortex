package indexer

import (
	"path/filepath"
	"sync"

	"github.com/zzet/gortex/internal/gitstate"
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
	mu     sync.Mutex
	root   string
	cached gitstate.CheckoutBoundary
}

func (n *nestedFamilyCheckouts) boundary(root string) gitstate.CheckoutBoundary {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.root != root {
		n.root, n.cached = root, gitstate.NewCheckoutBoundary(root)
	}
	return n.cached
}

// familyCheckoutDir reports whether dir — a directory strictly below root —
// is the root of another checkout of root's family. Ancestors are not
// checked; a disk walk calls this for each directory it is about to enter,
// having already entered (and so cleared) every parent.
func (idx *Indexer) familyCheckoutDir(dir, root string) bool {
	if idx.contentSource() != nil || dir == root {
		return false
	}
	return idx.familyCheckouts.boundary(root).NestedRoot(dir)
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
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	if !isDir {
		rel = filepath.Dir(rel)
	}
	return idx.familyCheckouts.boundary(root).NestedDir(rel, nil)
}
