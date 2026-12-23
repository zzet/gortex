package indexer

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func toolAdmissionFixture(t *testing.T) (string, *Watcher) {
	t.Helper()
	dir, _, watcher := inertTestWatcher(t, "main.go", "package main\nfunc Main() {}\n")
	// This fixture has no native watch loop. Stop still owns and joins every
	// point/storm callback, but must not wait for a loop that was never started.
	watcher.degradedNoFsnotify = true
	watcher.config.DebounceMs = 30_000
	stop := sync.OnceFunc(func() { require.NoError(t, watcher.Stop()) })
	t.Cleanup(stop)
	return dir, watcher
}
