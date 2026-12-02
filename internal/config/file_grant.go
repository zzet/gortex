package config

import (
	"fmt"
	"path/filepath"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/pathguard"
)

// InspectFileGrant supplies the fields an operator places in user config.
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
