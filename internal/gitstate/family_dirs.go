package gitstate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zzet/gortex/internal/pathkey"
)

// ResolveFamilyDirs resolves dir's own Git directory and shared common
// directory without enumerating worktrees. Both returned paths are absolute.
// It uses the same read-only resolver and old-Git compatibility path as
// Inventory. A failure returns empty paths and wraps ErrInventoryUnavailable.
func ResolveFamilyDirs(ctx context.Context, dir string) (gitDir, commonDir string, err error) {
	abs, err := absDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("gitstate: resolve %q: %w: %w", dir, ErrInventoryUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("gitstate: resolve git directories for %s: %w: %w", abs, ErrInventoryUnavailable, err)
	}
	gitDir, commonDir, err = resolveFamilyDirs(ctx, abs)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return "", "", fmt.Errorf("gitstate: resolve git directories for %s: %w: %w", abs, ErrInventoryUnavailable, err)
	}
	return gitDir, commonDir, nil
}

// MarkerCommonDir reads, without running Git, the common directory of the
// checkout that holds dir: the nearest .git marker at or above dir (a
// directory or a "gitdir:" file), then the commondir file of the Git
// directory it names. root is the directory holding the marker, and commonDir
// is spelled the way ResolveFamilyDirs reports it. ok is false when no marker
// is found or this read cannot follow it; Git remains the authority on
// anything that must be proven. A nonempty root with ok=false preserves
// ambiguous marker evidence; callers must not fall through to an enclosing checkout.
func MarkerCommonDir(dir string) (root, commonDir string, ok bool) {
	root, ok = checkoutMarkerRoot(dir)
	if !ok {
		return "", "", false
	}
	if _, commonDir = resolveGitDirsFromDotGit(root); commonDir == "" {
		return root, "", false
	}
	// Git reports the common directory with its symlinks resolved.
	commonDir, err := filepath.EvalSymlinks(commonDir)
	if err != nil {
		return root, "", false
	}
	return root, commonDir, true
}

// LinkedCheckoutMain reads the linked checkout's reciprocal Git markers.
// A copied .git file does not name a member unless the family's admin
// entry points back to that exact checkout. Bare families have no main.
func LinkedCheckoutMain(dir string) string {
	root, ok := checkoutMarkerRoot(dir)
	if !ok {
		return ""
	}
	marker := filepath.Join(root, ".git")
	target, ok := strings.CutPrefix(readWorktreeMarker(marker), "gitdir: ")
	if !ok || target == "" {
		return ""
	}
	admin, err := filepath.EvalSymlinks(resolveAgainst(root, target))
	if err != nil {
		return ""
	}
	commonMarker := readWorktreeMarker(filepath.Join(admin, "commondir"))
	if commonMarker == "" {
		return ""
	}
	common, err := filepath.EvalSymlinks(resolveAgainst(admin, commonMarker))
	// A bare repository named `.git` (`git clone --bare <url> repo/.git`) is
	// still bare: `repo/` beside it is nobody's working copy.
	if err != nil || filepath.Base(common) != ".git" || IsBareGitDir(common) ||
		!sameMarkerDirectory(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return ""
	}
	backlink := readWorktreeMarker(filepath.Join(admin, "gitdir"))
	if backlink == "" {
		return ""
	}
	back, err := filepath.EvalSymlinks(resolveAgainst(admin, backlink))
	if err != nil || filepath.Base(back) != ".git" {
		return ""
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || !pathkey.SamePathIdentity(filepath.Dir(back), physicalRoot) {
		return ""
	}
	return filepath.Dir(common)
}

// CheckoutCommonDir reads the .git marker at exactly root. The result is
// absolute but keeps any symlink spelling in the marker.
func CheckoutCommonDir(root string) string {
	_, common := resolveGitDirsFromDotGit(root)
	return common
}

// CheckoutBoundary excludes other working copies of the same Git family,
// not submodules or repositories with their own common directory. Only the
// root identity is fixed: a nested worktree can appear between two saves.
type CheckoutBoundary struct {
	root, common string
}

func NewCheckoutBoundary(root string) CheckoutBoundary {
	common := CheckoutCommonDir(root)
	if common == "" && IsBareGitDir(root) {
		common = root
	}
	return CheckoutBoundary{root: filepath.Clean(root), common: common}
}

// NestedRoot is the walk-time check; the walk has cleared every parent.
func (b CheckoutBoundary) NestedRoot(dir string) bool {
	if b.common == "" || dir == b.root {
		return false
	}
	common := CheckoutCommonDir(dir)
	return common != "" && sameMarkerDirectory(common, b.common)
}

// NestedFile checks a repository-relative file without a directory walk.
func (b CheckoutBoundary) NestedFile(rel string) bool {
	if b.common == "" {
		return false
	}
	for dir := filepath.Dir(filepath.FromSlash(rel)); dir != "." && filepath.IsLocal(dir); dir = filepath.Dir(dir) {
		if b.NestedRoot(filepath.Join(b.root, dir)) {
			return true
		}
	}
	return false
}

// ReadLinkedCheckoutMarker checks a physical checkout root found by
// CheckoutMarkerRoot. A pointer shaped like a worktree marker can be a
// candidate for a separate daemon probe even when reciprocity fails.
func ReadLinkedCheckoutMarker(root string) (commonDir string, candidate bool) {
	if root == "" {
		return "", false
	}
	marker := readWorktreeMarker(filepath.Join(root, ".git"))
	firstLine, _, _ := strings.Cut(marker, "\n")
	pointer, pointerOK := strings.CutPrefix(strings.TrimSpace(firstLine), "gitdir:")
	candidate = pointerOK && strings.Contains(filepath.ToSlash(pointer), "/worktrees/")
	target, ok := strings.CutPrefix(marker, "gitdir: ")
	if !ok || target == "" {
		return "", candidate
	}
	admin, err := filepath.EvalSymlinks(resolveAgainst(root, target))
	if err != nil {
		return "", candidate
	}
	commonMarker := readWorktreeMarker(filepath.Join(admin, "commondir"))
	if commonMarker == "" {
		return "", candidate
	}
	common, err := filepath.EvalSymlinks(resolveAgainst(admin, commonMarker))
	if err != nil || !sameMarkerDirectory(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return "", candidate
	}
	backlink := readWorktreeMarker(filepath.Join(admin, "gitdir"))
	if backlink == "" {
		return "", candidate
	}
	back := resolveAgainst(admin, backlink)
	if filepath.Base(back) != ".git" || !sameMarkerDirectory(filepath.Dir(back), root) {
		return "", candidate
	}
	return common, true
}

// Git can reach the same directory through a symlink (including
// common/worktrees itself) or different casing on a case-insensitive volume.
func sameMarkerDirectory(a, b string) bool {
	if a == b {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// CheckoutMarkerRoot finds the nearest .git marker, including inaccessible
// markers that keep the enclosing checkout from owning the path.
func CheckoutMarkerRoot(dir string) (string, bool) {
	return checkoutMarkerRoot(dir)
}

func checkoutMarkerRoot(dir string) (string, bool) {
	root, err := absDir(dir)
	if err != nil {
		return "", false
	}
	for {
		// An inaccessible marker may hide a nested checkout. Preserve that
		// ambiguity rather than walking on to an enclosing repository.
		if _, err := os.Lstat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return root, true
		}
		parent := filepath.Dir(root)
		if parent == root {
			return "", false
		}
		root = parent
	}
}

const maxWorktreeMarkerBytes = 64 * 1024

func readWorktreeMarker(path string) string {
	raw, err := readWorktreeMarkerBytes(path)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
}

func readWorktreeMarkerBytes(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxWorktreeMarkerBytes {
		return nil, fmt.Errorf("gitstate: invalid marker %s", path)
	}
	// Nonblocking open also covers a regular file replaced by a FIFO after
	// Lstat. Revalidate the opened descriptor before reading any bytes.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || opened.Size() > maxWorktreeMarkerBytes || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("gitstate: changed marker %s", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxWorktreeMarkerBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxWorktreeMarkerBytes {
		return nil, fmt.Errorf("gitstate: oversized marker %s", path)
	}
	return raw, nil
}
