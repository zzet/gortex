//go:build !windows

package pathguard

import (
	"os"
	"path/filepath"
)

func isJunction(string, os.FileInfo) bool {
	return false
}

// IsNetworkOrDevicePath reports whether path names a Windows UNC share or
// device namespace; there are none outside Windows.
func IsNetworkOrDevicePath(string) bool {
	return false
}

func evalLinks(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
