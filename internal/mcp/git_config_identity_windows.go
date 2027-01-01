//go:build windows

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// VOLUME_NAME_GUID canonicalizes paths through a mounted volume even when a
// drive alias, junction, short name or case variant names the same file.
const finalPathVolumeGUID = 0x1

// userConfigCanonicalTarget resolves the config directory and each candidate
// to their kernel-normalized volume paths. decided is true when the check
// completed and the caller must not fall back to identity walking; matched is
// the candidate spelling inside the config directory.
func userConfigCanonicalTarget(cands []string, dir string) (matched string, decided bool) {
	root, err := finalVolumePath(dir)
	if err != nil {
		return "", false
	}
	root = strings.TrimRight(root, `\`)
	for _, c := range cands {
		if !filepath.IsAbs(c) {
			return "", false
		}
		path, err := finalVolumePathForWrite(c)
		if err != nil {
			return "", false
		}
		match, decided := volumePathWithin(root, path)
		if !decided {
			return "", false
		}
		if match {
			return c, true
		}
	}
	return "", true
}

func finalVolumePathForWrite(path string) (string, error) {
	cur := filepath.Clean(path)
	var missing []string
	for {
		final, err := finalVolumePath(cur)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				final = strings.TrimRight(final, `\`) + `\` + missing[i]
			}
			return final, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

// Follow junctions and links, but never block editors from replacing the
// named file while we query its normalized path.
func openVolumePath(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func finalVolumePath(path string) (string, error) {
	h, err := openVolumePath(path)
	if err != nil {
		return "", err
	}
	name, err := volumePathByHandle(h)
	closeErr := windows.CloseHandle(h)
	if err != nil {
		return "", err
	}
	return name, closeErr
}

func volumePathByHandle(h windows.Handle) (string, error) {
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), finalPathVolumeGUID)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

// A folded-only component can name a different directory on case-sensitive
// NTFS. Leave that decision to the caller's file-identity walk.
func volumePathWithin(root, path string) (match, decided bool) {
	for part := range strings.SplitSeq(root, `\`) {
		var name string
		name, path, _ = strings.Cut(path, `\`)
		if name != part {
			if strings.EqualFold(name, part) {
				return false, false
			}
			return false, true
		}
	}
	return true, true
}
