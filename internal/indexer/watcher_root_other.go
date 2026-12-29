//go:build !darwin

package indexer

// diskSpelling returns dir: elsewhere the watcher reports paths below the root
// as it was registered.
func diskSpelling(dir string) string { return dir }
