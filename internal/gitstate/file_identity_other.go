//go:build !darwin && !linux && !windows

package gitstate

import "os"

// OpenFileIdentity refuses grants when this platform cannot bind a persistent file identity.
func OpenFileIdentity(*os.File) string { return "" }

// OpenDirectoryIdentity refuses a directory witness on unsupported platforms.
func OpenDirectoryIdentity(*os.File) string { return "" }
