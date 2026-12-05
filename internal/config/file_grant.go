package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/pathguard"
)

func InspectFileGrant(path string) (FileGrant, error) {
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || pathguard.IsNetworkOrDevicePath(path) {
		return FileGrant{}, fmt.Errorf("file grant requires a clean absolute local path")
	}
	target, err := pathguard.EvalLinks(path)
	if err != nil {
		return FileGrant{}, err
	}
	if pathguard.IsNetworkOrDevicePath(target) {
		return FileGrant{}, fmt.Errorf("file grant requires a local target")
	}
	id, err := gitstate.RegularFileIdentity(target)
	if err != nil {
		return FileGrant{}, err
	}
	return FileGrant{Path: path, Target: target, Identity: id}, nil
}

// Current reports whether the original grant still identifies the selected regular file.
func (g FileGrant) Current() (bool, error) {
	current, err := InspectFileGrant(g.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, gitstate.ErrNotRegularFile) {
		return false, nil
	}
	return current == g, err
}
