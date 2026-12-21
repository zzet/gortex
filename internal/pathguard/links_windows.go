//go:build windows

package pathguard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// IsNetworkOrDevicePath reports whether path names a UNC share
// (\\server\share, also spelled //server/share) or the device and
// extended-length namespaces (\\.\, \\?\). Resolving such a path can open
// an outbound network connection, so a confinement check refuses one it has
// no root for before touching the filesystem. A local drive path in
// extended-length form (\\?\C:\...) is an ordinary local path, not one of
// these.
func IsNetworkOrDevicePath(path string) bool {
	path = normalizeExtendedPath(path)
	return strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//")
}

// NetworkPathOutsideRoots reports whether path is a UNC share or device path
// that is not inside any of roots. Windows paths compare case-insensitively,
// and extended-length spellings are normalised first, so a repository on a
// share addressed with different casing, or as \\?\UNC\..., still matches.
func NetworkPathOutsideRoots(path string, roots []string) bool {
	if !IsNetworkOrDevicePath(path) {
		return false
	}
	p := strings.ToLower(filepath.Clean(normalizeExtendedPath(path)))
	for _, root := range roots {
		if root == "" {
			continue
		}
		if WithinRoot(p, strings.ToLower(filepath.Clean(normalizeExtendedPath(root)))) {
			return false
		}
	}
	return true
}

// normalizeExtendedPath rewrites the extended-length forms to their ordinary
// spelling: \\?\C:\x to C:\x and \\?\UNC\server\share to
// \\server\share. Every other path, device paths included, is unchanged.
func normalizeExtendedPath(path string) string {
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `//?/`) {
		return path
	}
	rest := path[4:]
	if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
		return `\\` + rest[4:]
	}
	if len(rest) >= 2 && rest[1] == ':' {
		return rest
	}
	return path
}

// maxLinkHops bounds link expansion. mklink accepts a junction cycle, so
// resolving one would otherwise never end.
const maxLinkHops = 255

// isJunction reports whether info describes a directory junction. ModeIrregular
// alone does not say so: Go also uses it for reparse points that redirect
// nothing, and os.Readlink answers only for symlinks and junctions.
func isJunction(path string, info os.FileInfo) bool {
	if info.Mode()&os.ModeIrregular == 0 {
		return false
	}
	_, err := os.Readlink(path)
	return err == nil
}

func evalLinks(path string) (string, error) {
	if resolved, ok := pathkey.EvalSymlinksPlain(path); ok {
		return resolved, nil
	}
	// filepath.EvalSymlinks fails on a junction partway along a path, so a
	// success leaves only the last component to check.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		info, err := os.Lstat(resolved)
		if err != nil {
			return "", err
		}
		if !isJunction(resolved, info) {
			return resolved, nil
		}
	}
	current := filepath.Clean(path)
	for range maxLinkHops {
		next, expanded, err := expandFirstLink(current)
		if err != nil {
			return "", err
		}
		if !expanded {
			// No link is left, so this only settles the spelling: letter case
			// and 8.3 short names.
			return filepath.EvalSymlinks(current)
		}
		current = next
	}
	return "", fmt.Errorf("%s: too many links", path)
}

// expandFirstLink replaces the first link along a clean path with its target,
// reporting whether it found one. Every component before that link is a plain
// directory, so the link's lexical parent is its real parent.
func expandFirstLink(path string) (string, bool, error) {
	volume := filepath.VolumeName(path)
	components := strings.Split(path[len(volume):], string(filepath.Separator))
	current := volume
	for i, component := range components {
		if component == "" {
			current += string(filepath.Separator)
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return "", false, err
		}
		if !IsLink(current, info) {
			continue
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", false, err
		}
		return filepath.Join(linkDestination(current, target), filepath.Join(components[i+1:]...)), true, nil
	}
	return path, false, nil
}

// linkDestination places a link's target as os.Readlink returns it, which may
// be absolute, rooted on the link's volume, or relative to the link.
func linkDestination(link, target string) string {
	switch {
	case filepath.VolumeName(target) != "":
		return target
	case target != "" && os.IsPathSeparator(target[0]):
		return filepath.VolumeName(link) + target
	default:
		return filepath.Join(filepath.Dir(link), target)
	}
}
