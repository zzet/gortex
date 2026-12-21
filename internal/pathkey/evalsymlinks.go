package pathkey

import "path/filepath"

// EvalSymlinks returns exactly what filepath.EvalSymlinks returns.
//
// filepath.EvalSymlinks costs one Lstat per path component. When the
// platform can prove in one atomic resolution that every component of a
// clean absolute path exists and none is a symbolic link, the answer is the
// path itself, as filepath.EvalSymlinks would spell it. Every other case,
// including any error from the fast proof, takes the ordinary walk, so
// errors and link targets are unchanged. Nothing is cached: each call
// samples the filesystem again.
func EvalSymlinks(path string) (string, error) {
	if NoSymlinks(path) {
		return path, nil
	}
	return filepath.EvalSymlinks(path)
}

// NoSymlinks reports whether the clean absolute path exists and resolves
// without following any symbolic link, proven in a single kernel resolution.
// False means "not proven", never "has a link": callers must then take their
// ordinary component walk. It is always false where no such primitive exists.
func NoSymlinks(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && noSymlinks(path)
}
