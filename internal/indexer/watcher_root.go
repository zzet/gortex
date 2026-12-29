package indexer

import (
	"os"
	"path/filepath"
	"strings"
)

// watchRoot is a watched folder in two spellings: the one Gortex registered it
// with, and the one the file watcher uses in its events.
type watchRoot struct {
	registered string
	reported   string
}

// newWatchRoot describes the watched folder root. The index can spell the same
// folder differently; indexRoot, unless empty, then decides, because the paths
// of its files begin with it.
func newWatchRoot(root, indexRoot string) watchRoot {
	r := watchRoot{registered: root, reported: backendWatchPath(root)}
	if indexRoot != "" && indexRoot != root && backendWatchPath(indexRoot) == r.reported {
		r.registered = indexRoot
	}
	return r
}

// below returns the part of an event path that follows the root, with its
// leading separator.
func (r watchRoot) below(path string) (string, bool) {
	// Only a root like / or C:\ ends in a separator.
	reported := strings.TrimSuffix(r.reported, string(filepath.Separator))
	rest, ok := strings.CutPrefix(path, reported)
	return rest, ok && (rest == "" || os.IsPathSeparator(rest[0]))
}

// registeredPath returns an event path in the registered spelling of the root.
// A path outside the root is returned as it is.
func (r watchRoot) registeredPath(path string) string {
	if rest, ok := r.below(path); ok {
		return r.join(rest)
	}
	return path
}

// join returns the path of rest, a part returned by below, in the registered
// spelling of the root.
func (r watchRoot) join(rest string) string {
	if rest == "" {
		return r.registered
	}
	// Two separators in front would be a network path on Windows.
	return filepath.Clean(strings.TrimSuffix(r.registered, string(filepath.Separator)) + rest)
}

// backendWatchPath returns the form of root to register with the file watcher.
//
// The watcher resolves links in a root itself and reports events below the
// resolved path. It drops an event that lies below none of its roots, and
// compares paths byte by byte. On macOS the system reports paths as they are
// spelled on disk, so a root in another letter case or Unicode form would lose
// every event. Registering the spelling on disk makes them match.
func backendWatchPath(root string) string {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return root
	}
	return diskSpelling(resolved)
}
