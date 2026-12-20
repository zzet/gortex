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
