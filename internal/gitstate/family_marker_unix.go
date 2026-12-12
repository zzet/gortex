//go:build unix

package gitstate

import (
	"os"
	"syscall"
)

const markerResolutionSupported = true

// markerCallerUID is the user Git compares ownership against. A test seam.
var markerCallerUID = os.Geteuid

// ownedByCaller reports whether info belongs to the effective user. Git
// refuses a repository owned by someone else unless safe.directory says
// otherwise, which the marker files cannot tell; such a checkout goes to Git.
func ownedByCaller(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == markerCallerUID()
}
