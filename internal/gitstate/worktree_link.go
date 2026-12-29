package gitstate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/zzet/gortex/internal/pathkey"
)

// ErrWorktreeNotLinked reports a folder that exists and does not belong to the
// worktree entry that names it. Any other error of VerifyWorktreeLink means the
// check could not be made, which says nothing about the folder.
var ErrWorktreeNotLinked = errors.New("the folder does not point back to the repository's worktree entry")

// VerifyWorktreeLink checks that the folder root is the linked worktree
// administered by adminDir (<common dir>/worktrees/<name>).
//
// `git worktree list` repeats whatever path the entry records, so the listing
// alone does not make a folder a worktree of the repository. The folder does:
// its .git is a regular file whose gitdir line names adminDir, relative to the
// folder when it is not absolute. The two directories are compared by file
// identity, so symlinks and other spellings of one directory match. The entry
// has to belong to the common directory as well: one that is a link into
// another repository is that repository's worktree.
func VerifyWorktreeLink(root, adminDir string) error {
	if root == "" || adminDir == "" {
		return fmt.Errorf("gitstate: incomplete worktree entry for %q", root)
	}
	if err := VerifyRootSpelling(root); err != nil {
		return err
	}
	marker := filepath.Join(root, ".git")
	raw, err := readWorktreeMarkerBytes(marker)
	if err != nil {
		return worktreeMarkerError(root, marker, err)
	}
	line := strings.TrimRight(string(raw), "\r\n")
	if line == "" {
		return fmt.Errorf("gitstate: %s is empty", marker) // git is writing it
	}
	target, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok || target == "" {
		return fmt.Errorf("%w: %s names no git directory", ErrWorktreeNotLinked, marker)
	}
	admin, err := os.Stat(adminDir)
	if err != nil {
		return err
	}
	named, err := os.Stat(followAgainst(root, target))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	if err != nil || !admin.IsDir() || !os.SameFile(admin, named) {
		return fmt.Errorf("%w: %s names another git directory", ErrWorktreeNotLinked, marker)
	}
	return verifyAdminCommonDir(adminDir)
}

// VerifyRootSpelling refuses a checkout root with a ".." element. After a
// symlink the file system follows it to another folder than filepath.Clean
// names, so a check of the one says nothing about the other. Git lists
// worktrees without such elements unless the entry itself records one.
func VerifyRootSpelling(root string) error {
	if slices.Contains(strings.Split(filepath.ToSlash(root), "/"), "..") {
		return fmt.Errorf("%w: %s contains \"..\"", ErrWorktreeNotLinked, root)
	}
	return nil
}

// followAgainst is resolveAgainst without filepath.Clean: the file system
// follows a ".." after a symlink itself, as it does for Git.
func followAgainst(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return dir + string(filepath.Separator) + path
}

// VerifyMainFolder checks that root is the main checkout of commonDir: the
// folder that holds it, commonDir itself (a bare repository), or a folder whose
// .git leads to it (a submodule, a separate git directory). It returns
// ErrWorktreeNotLinked for a folder that is none of them.
func VerifyMainFolder(root, commonDir string) error {
	if err := VerifyRootSpelling(root); err != nil {
		return err
	}
	if pathkey.EqualPaths(root, filepath.Dir(commonDir)) || pathkey.EqualPaths(root, commonDir) {
		return nil
	}
	common, err := os.Stat(commonDir)
	if err != nil {
		return err
	}
	if folder, err := os.Stat(root); err == nil && os.SameFile(common, folder) {
		return nil
	}
	marker := filepath.Join(root, ".git")
	named, err := os.Stat(marker)
	if err == nil && named.Mode().IsRegular() {
		raw, readErr := readWorktreeMarkerBytes(marker)
		if readErr != nil {
			return readErr
		}
		target := strings.TrimPrefix(strings.TrimRight(string(raw), "\r\n"), "gitdir: ")
		named, err = os.Stat(followAgainst(root, target))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	if err != nil || !os.SameFile(common, named) {
		return fmt.Errorf("%w: %s is not the main checkout of %s", ErrWorktreeNotLinked, root, commonDir)
	}
	return nil
}

// worktreeMarkerError tells a folder without a usable .git file from one whose
// .git file could not be read now.
func worktreeMarkerError(root, marker string, readErr error) error {
	info, err := os.Lstat(marker)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		// A missing folder (a drive that is away) proves nothing. A folder
		// that is there without a .git file is not a worktree.
		if _, rootErr := os.Stat(root); rootErr != nil {
			return rootErr
		}
		return fmt.Errorf("%w: %s has no .git file", ErrWorktreeNotLinked, root)
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("%w: %s is not a regular file", ErrWorktreeNotLinked, marker)
	}
	return readErr
}

// verifyAdminCommonDir checks that the commondir file of adminDir leads to the
// common directory adminDir was found in. A relative value starts at the real
// location of adminDir, as it does for Git.
func verifyAdminCommonDir(adminDir string) error {
	raw, err := readWorktreeMarkerBytes(filepath.Join(adminDir, "commondir"))
	if err != nil {
		return err
	}
	target := strings.TrimRight(string(raw), "\r\n")
	if target == "" {
		return fmt.Errorf("gitstate: %s has an empty commondir file", adminDir)
	}
	worktrees := filepath.Dir(adminDir)
	commonDir := filepath.Dir(worktrees)
	if target == "../.." && isRealDir(adminDir) && isRealDir(worktrees) {
		return nil // what Git writes, and no link on the way
	}
	resolved, err := filepath.EvalSymlinks(adminDir)
	if err != nil {
		return err
	}
	common, err := os.Stat(commonDir)
	if err != nil {
		return err
	}
	named, err := os.Stat(followAgainst(resolved, target))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || !os.SameFile(common, named) {
		return fmt.Errorf("%w: %s belongs to another repository", ErrWorktreeNotLinked, adminDir)
	}
	return nil
}

// isRealDir reports a directory that is no symlink or junction.
func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}
