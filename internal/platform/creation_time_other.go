//go:build !windows

package platform

import "os"

// MatchCreationTime has nothing to do: a rename never changes a creation time here.
func MatchCreationTime(*os.File, os.FileInfo) error { return nil }
