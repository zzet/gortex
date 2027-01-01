//go:build !windows

package pathguard

import (
	"os"

	"github.com/zzet/gortex/internal/pathkey"
)

func isJunction(string, os.FileInfo) bool {
	return false
}

// IsNetworkOrDevicePath reports whether path names a Windows UNC share or
// device namespace; there are none outside Windows.
func IsNetworkOrDevicePath(string) bool {
	return false
}

// NetworkPathOutsideRoots reports whether path is a Windows UNC share or
// device path outside every root; there are none outside Windows.
func NetworkPathOutsideRoots(string, []string) bool {
	return false
}

func evalLinks(path string) (string, error) {
	return pathkey.EvalSymlinks(path)
}
