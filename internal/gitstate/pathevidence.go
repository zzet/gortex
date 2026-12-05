package gitstate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// pathIdentity is the per-platform seam, implemented once per build
// constraint (Unix, Windows, and the unsupported fallback). It
// takes the path alongside the FileInfo because not every platform can
// answer from a stat alone: Windows keeps the volume serial number and
// file identifier behind GetFileInformationByHandleEx, which needs the path
// reopened as a handle (with FILE_FLAG_BACKUP_SEMANTICS for a
// directory).
//
// The two arguments always describe the same Lstat: the path is the
// cleaned absolute path that produced the FileInfo, with symlinks left
// unresolved, so an implementation that reopens it must not follow them
// either.

// Volume kinds reported by PathEvidence.
const (
	// VolumeKindUnixDev means the volume token is a Unix device number.
	// Two paths with the same token live on the same mounted
	// filesystem.
	VolumeKindUnixDev = "unix-dev"
	// VolumeKindWindowsFileID means the volume token is FILE_ID_INFO's
	// 64-bit volume serial number, paired with its 128-bit file identifier.
	VolumeKindWindowsFileID = "windows-file-id"
	// VolumeKindUnsupported means the platform exposes no volume
	// identity this package knows how to read; the tokens are empty and
	// carry no meaning.
	VolumeKindUnsupported = "unsupported"
)

// PathEvidence is filesystem evidence about a worktree root, gathered
// so that a later claim of "this checkout is gone" can be told apart
// from "the volume it lived on is not mounted right now".
//
// Identity is sampled without following symlinks: a symlink standing
// where a directory used to be has its own identity, not its target's.
type PathEvidence struct {
	// RootExists is true when the root itself could be statted.
	RootExists bool
	// RootMissing is true only for an explicit not-exist result, never permission or I/O failure.
	RootMissing bool
	// GitMarkerExists is fresh presence of the checkout .git file or directory.
	GitMarkerExists bool
	// RootIdentity is an opaque token that stays the same for the same
	// filesystem object and changes when the object is replaced. Empty
	// when the root does not exist or the platform is unsupported.
	RootIdentity string
	// VolumeKind names how VolumeToken was derived, empty when the root
	// does not exist.
	VolumeKind string
	// VolumeToken is an opaque per-volume token. Two paths on the same
	// mounted filesystem share it. Empty when the root does not exist
	// or the platform is unsupported.
	VolumeToken string
	// AncestorPath is the nearest existing strict ancestor of the root.
	// Empty only when nothing above the root could be statted.
	AncestorPath string
	// AncestorVolumeKind names how AncestorVolumeToken was derived.
	AncestorVolumeKind string
	// AncestorVolumeToken is the ancestor's volume token. When the root
	// is missing but this token matches what it was while the root
	// existed, the volume is still mounted and the absence is real.
	AncestorVolumeToken string
}

// SamplePathEvidence gathers filesystem evidence about root.
//
// It never fails: an unreachable root simply yields RootExists false,
// and the walk up to the nearest existing ancestor still records which
// volume that ancestor sits on.
func SamplePathEvidence(root string) PathEvidence {
	var ev PathEvidence
	abs, err := absDir(root)
	if err != nil {
		return ev
	}

	if fi, statErr := os.Lstat(abs); statErr == nil {
		ev.RootExists = true
		if _, markerErr := os.Lstat(filepath.Join(abs, ".git")); markerErr == nil {
			ev.GitMarkerExists = true
		}
		ev.VolumeKind, ev.VolumeToken, ev.RootIdentity = pathIdentity(abs, fi)
	} else {
		ev.RootMissing = errors.Is(statErr, fs.ErrNotExist)
	}

	parent := filepath.Dir(abs)
	for {
		if fi, statErr := os.Lstat(parent); statErr == nil {
			ev.AncestorPath = parent
			ev.AncestorVolumeKind, ev.AncestorVolumeToken, _ = pathIdentity(parent, fi)
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	return ev
}

var ErrNotRegularFile = errors.New("file identity requires a regular file")

// RegularFileIdentity identifies a regular file without following the leaf link.
func RegularFileIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", ErrNotRegularFile
	}
	file, err := openIdentityFile(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", errors.New("file changed during identity inspection")
	}
	id := OpenFileIdentity(file)
	if id == "" {
		return "", errors.New("file identity is unavailable")
	}
	return id, nil
}
