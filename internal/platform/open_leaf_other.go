//go:build !unix && !windows

package platform

import (
	"errors"
	"os"
)

// OpenRootLeaf fails closed without a no-follow open primitive.
func OpenRootLeaf(*os.Root, string) (*os.File, error) {
	return nil, errors.ErrUnsupported
}

// HasSingleLink fails closed without a handle-based link count.
func HasSingleLink(*os.File) bool { return false }
