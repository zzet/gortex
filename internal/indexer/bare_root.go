package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
)

// ErrBareRootNoWorktree reports a bare repository root that cannot be mapped
// to one working copy: it has no worktree at all, or several and none of them
// has the repository's HEAD branch checked out. The error text lists the
// worktrees and the command to run instead.
var ErrBareRootNoWorktree = errors.New("bare repository has no worktree to index")

// BareRootWorktree is a bare repository root resolved to the working copy an
// operator command (init, track) should act on.
type BareRootWorktree struct {
	// GitDir is the bare repository: `<root>/.git`, or root itself when the
	// operator ran the command inside a bare hub directory.
	GitDir string
	// HEADRef is the bare repository's HEAD ("refs/heads/main"), empty when
	// HEAD is detached or unreadable.
	HEADRef string
	// Worktree is the selected working copy's root.
	Worktree string
	// Branch is the selected worktree's branch, empty when it is detached.
	Branch string
	// MatchedHEAD reports that Worktree has HEADRef checked out. False means
	// it was chosen as the family's only worktree.
	MatchedHEAD bool
}

// bareGitDirAt returns the bare repository root names: `<root>/.git` when that
// is a bare git directory, or root itself when root is one. Empty when root is
// not a bare repository. No git subprocess runs.
func bareGitDirAt(root string) string {
	dotGit := filepath.Join(root, ".git")
	if info, err := os.Stat(dotGit); err == nil && info.IsDir() && gitstate.IsGitDir(dotGit) && gitstate.IsBareGitDir(dotGit) {
		return dotGit
	}
	if gitstate.IsGitDir(root) && gitstate.IsBareGitDir(root) {
		return root
	}
	return ""
}

// IsBareRepoRoot reports whether root is a bare repository's directory — the
// `repo/` of `git clone --bare <url> repo/.git`, or a bare hub itself. Such a
// directory is nobody's working copy: indexing it walks every worktree the
// repository owns, and tracking it registers a root no checkout serves.
func IsBareRepoRoot(root string) bool {
	abs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	return bareGitDirAt(abs) != ""
}

// ResolveBareRootWorktree maps a bare repository root to the worktree an
// operator command should act on in its place.
//
// It returns (nil, nil) when root is not a bare repository root, so callers
// can apply it unconditionally. For a bare root it picks the worktree whose
// branch is the repository's HEAD branch — `main/` in the usual
// `repo/.git` + `repo/main` layout. When no worktree has HEAD's branch it
// takes the only worktree, and otherwise fails with ErrBareRootNoWorktree,
// listing the worktrees with the command to run in one of them.
//
// Worktrees git lists as prunable or whose directory is gone are not
// candidates, and neither is a folder that does not name its worktree entry.
func ResolveBareRootWorktree(ctx context.Context, root string) (*BareRootWorktree, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, nil
	}
	gitDir := bareGitDirAt(abs)
	if gitDir == "" {
		return nil, nil
	}
	inv, err := gitstate.Inventory(ctx, gitDir)
	if err != nil {
		return nil, fmt.Errorf("%s is a bare git repository and its worktrees could not be listed: %w", abs, err)
	}
	headRef, _ := gitcmd.Output(ctx, gitDir, "symbolic-ref", "-q", "HEAD")
	headRef = strings.TrimSpace(headRef)

	var candidates []gitstate.WorktreeRecord
	for _, record := range inv.Records {
		if record.Bare || !record.RootAccessible || record.Prunable {
			continue
		}
		if !record.IsMain && (record.AdminName == "" ||
			gitstate.VerifyWorktreeLink(record.Path, gitDirFor(inv, &record)) != nil) {
			continue
		}
		candidates = append(candidates, record)
	}
	out := &BareRootWorktree{GitDir: gitDir, HEADRef: headRef}
	if headRef != "" {
		for _, record := range candidates {
			if record.HEADRef == headRef {
				out.Worktree = filepath.Clean(record.Path)
				out.Branch = record.Branch
				out.MatchedHEAD = true
				return out, nil
			}
		}
	}
	if len(candidates) == 1 {
		out.Worktree = filepath.Clean(candidates[0].Path)
		out.Branch = candidates[0].Branch
		return out, nil
	}
	return nil, bareRootRefusal(abs, headRef, candidates)
}

func bareRootRefusal(root, headRef string, candidates []gitstate.WorktreeRecord) error {
	var b strings.Builder
	head := strings.TrimPrefix(headRef, "refs/heads/")
	if len(candidates) == 0 {
		fmt.Fprintf(&b, "%s is a bare git repository with no worktree; it is nobody's working copy, so there is nothing to index. Add one (`git worktree add <dir>`) and run the command inside it", root)
		return fmt.Errorf("%w: %s", ErrBareRootNoWorktree, b.String())
	}
	if head != "" {
		fmt.Fprintf(&b, "%s is a bare git repository and none of its worktrees has its HEAD branch %q checked out", root, head)
	} else {
		fmt.Fprintf(&b, "%s is a bare git repository with a detached HEAD", root)
	}
	b.WriteString(", so there is no single working copy to use in its place. Run the command inside the worktree you mean:")
	for _, record := range candidates {
		label := record.Branch
		if label == "" {
			label = "detached"
		}
		fmt.Fprintf(&b, "\n  cd %s  # %s", record.Path, label)
	}
	return fmt.Errorf("%w: %s", ErrBareRootNoWorktree, b.String())
}
