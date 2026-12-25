package gitstate

import (
	"path/filepath"
	"strings"
)

// DefaultBranchRef reads, without running Git, the branch a checkout family
// treats as its default, as a full ref ("refs/heads/main").
//
// A bare repository's own HEAD names it: that is the branch `git clone --bare`
// copied from the remote's HEAD, and the branch a bare root is resolved to
// when an operator command runs there. Otherwise the remote-tracking
// `refs/remotes/origin/HEAD` symbolic ref names it, mapped onto the local
// branch of the same name. A non-bare common directory's own HEAD is never
// used: it is only what the main checkout has checked out right now.
//
// Empty means the default branch is not known from these files — no origin
// HEAD was recorded, HEAD is detached, or the refs live in a store this read
// does not follow (reftable). Callers treat that as "no preference".
func DefaultBranchRef(commonDir string) string {
	if commonDir == "" {
		return ""
	}
	if IsBareGitDir(commonDir) {
		if ref := symbolicRefFile(filepath.Join(commonDir, "HEAD")); strings.HasPrefix(ref, "refs/heads/") {
			return ref
		}
	}
	ref := symbolicRefFile(filepath.Join(commonDir, "refs", "remotes", "origin", "HEAD"))
	if branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/"); ok && branch != "" && branch != "HEAD" {
		return "refs/heads/" + branch
	}
	return ""
}

// CheckoutHEADRef reads, without running Git, the branch checked out in the
// checkout rooted at root and the family's common directory. headRef is the
// full ref ("refs/heads/feature"), empty when HEAD is detached or unreadable;
// commonDir is empty when root holds no readable `.git` marker.
func CheckoutHEADRef(root string) (headRef, commonDir string) {
	gitDir, commonDir := resolveGitDirsFromDotGit(root)
	if gitDir == "" {
		return "", ""
	}
	return symbolicRefFile(filepath.Join(gitDir, "HEAD")), commonDir
}

// symbolicRefFile returns the ref a loose symbolic-ref file points at, or ""
// when the file is missing, oversized, or not a symbolic ref.
func symbolicRefFile(path string) string {
	ref, ok := strings.CutPrefix(strings.TrimSpace(readWorktreeMarker(path)), "ref: ")
	if !ok {
		return ""
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") {
		return ""
	}
	return ref
}

// ShortBranchName strips the "refs/heads/" prefix from a full branch ref.
func ShortBranchName(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}
