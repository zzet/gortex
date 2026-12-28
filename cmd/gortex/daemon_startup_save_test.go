package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// A file saved after the start has compared the repository with the disk, but
// before its watcher is running, must still reach the graph without a second
// save (#2933).
func TestFileSavedBeforeWatcherStartReachesGraph(t *testing.T) {
	lateStartEnv(t)
	for _, point := range []string{"test_projection_resume", "watcher_start"} {
		t.Run(point, func(t *testing.T) {
			repo := writeCallRepository(t, "first")
			s := newLateStart(t, openWarmupWorkStore(t), lateStartConfig(t, repo))
			file := filepath.Join(repo, "main.go")
			saved := false
			s.at(point, func() {
				body, err := os.ReadFile(file)
				require.NoError(t, err)
				body = append(body, []byte("\nfunc savedDuringStart() {}\n")...)
				require.NoError(t, os.WriteFile(file, body, 0o644))
				// No watcher exists yet, so there is no stream to wait for.
				// A new FSEvents stream can still report a save made just
				// before it: seen without a wait, not from 50 ms on. The
				// other backends report only what follows their start. Too
				// short a wait hides a regression, it never fails the test.
				if runtime.GOOS == "darwin" {
					time.Sleep(300 * time.Millisecond)
				}
				saved = true
			})
			var mw *indexer.MultiWatcher
			mw, s.warmup = warmupDaemonStateContext(context.Background(), s.state, s.logger, func() {}, nil)
			require.NotNil(t, mw, "the watchers did not start")
			t.Cleanup(func() { require.NoError(t, mw.Stop()) })
			require.True(t, saved, "the start never reached the point of the save")

			has := func() bool {
				for _, node := range s.store.AllNodes() {
					if node.Name == "savedDuringStart" {
						return true
					}
				}
				return false
			}
			require.Eventually(t, has, 15*time.Second, 50*time.Millisecond,
				"a function saved before the watcher started is missing from the graph")
		})
	}
}
