//go:build !unix

package gitstate

import "os"

// Windows paths have spellings only Git settles (drive letters, 8.3 short
// names, UNC forms), so a checkout there is always resolved by Git.
const markerResolutionSupported = false

func ownedByCaller(os.FileInfo) bool { return false }

// markerCallerUID mirrors the Unix test seam; ownership is not checked here.
var markerCallerUID = func() int { return -1 }
