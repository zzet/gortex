//go:build !linux && !darwin && !windows

package platform

import "errors"

func renameExclusive(_, _ string) error { return errors.ErrUnsupported }
