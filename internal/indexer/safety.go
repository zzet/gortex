package indexer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// UnsafeIndexRootReason returns a human-readable reason when indexing the given
// path would be dangerous — the filesystem root, a Windows drive root, the
// user's home directory, or any ancestor of it — or "" when the path is safe
// to index. Indexing such a location walks an unbounded tree (every repo,
// cache, and dotfile on the machine), risking file-descriptor exhaustion and a
// runaway crawl, so the caller should require an explicit override before
// proceeding. A tracked root is also the file-access boundary for the
// path-taking tools, which is why home's ancestors count: tracking /home or
// /Users would put every dotfile under home inside that boundary.
//
// Both the spelling given and its symlink-resolved identity are checked, so a
// link to one of these locations is refused like the location itself.
func UnsafeIndexRootReason(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	abs = filepath.Clean(abs)
	if reason := unsafeRootReasonFor(abs); reason != "" {
		return reason
	}
	if canonical := pathkey.CanonicalExistingRoot(abs); canonical != abs {
		return unsafeRootReasonFor(canonical)
	}
	return ""
}

// unsafeRootReasonFor applies the broad-root checks to one clean absolute
// spelling.
func unsafeRootReasonFor(abs string) string {
	switch {
	case isFilesystemRoot(abs):
		return "refusing to index the filesystem root " + abs + " — this would crawl the entire machine"
	case isDriveRoot(abs):
		return "refusing to index the drive root " + abs + " — this would crawl the entire drive"
	default:
		return homeDirReason(abs)
	}
}

// unsafeRootBlocked reports the refusal reason for indexing or tracking path,
// or ("", false) when the path is safe or the caller explicitly forced the
// operation. It is the shared gate behind the index and track entry points.
func unsafeRootBlocked(path string, force bool) (reason string, blocked bool) {
	if force {
		return "", false
	}
	if r := UnsafeIndexRootReason(path); r != "" {
		return r, true
	}
	return "", false
}

// isFilesystemRoot reports whether abs is the POSIX filesystem root.
func isFilesystemRoot(abs string) bool {
	return abs == "/" || abs == string(filepath.Separator)
}

// isDriveRoot reports whether abs is a bare Windows drive root such as `C:\`.
func isDriveRoot(abs string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	vol := filepath.VolumeName(abs)
	if vol == "" {
		return false
	}
	rest := strings.TrimPrefix(abs, vol)
	return rest == "" || rest == "\\" || rest == "/" || rest == string(filepath.Separator)
}

// homeDirReason returns a reason when abs is the user's home directory or an
// ancestor of it (such as /home, /Users, or C:\Users), or "" otherwise. A
// subdirectory of home is safe — only home and the directories that contain it
// are refused, because each of those spans every project and dotfile under
// home.
//
// abs is compared against both the lexical and the symlink-resolved spelling
// of home, on folded path identity, so a case variant on a case-insensitive
// volume or a differently cased drive letter matches as well.
func homeDirReason(abs string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if h, err := filepath.Abs(home); err == nil {
		home = h
	}
	home = filepath.Clean(home)
	homes := []string{home}
	if canonical := pathkey.CanonicalExistingRoot(home); canonical != home {
		homes = append(homes, canonical)
	}
	for _, h := range homes {
		if pathkey.EqualPaths(abs, h) {
			return "refusing to index the home directory " + abs + " — this would crawl every project and dotfile under it"
		}
	}
	for _, h := range homes {
		// HasPathPrefix(h, abs): home lies at or below abs, so abs contains it.
		if pathkey.HasPathPrefix(h, abs) {
			return "refusing to index " + abs + " — it contains the home directory " + home +
				", so this would crawl every project and dotfile under it"
		}
	}
	return ""
}
