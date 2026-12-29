//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/text/unicode/norm"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// respelledRoots makes a folder and returns other spellings of its path.
func respelledRoots(t *testing.T) map[string]string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	name := norm.NFC.String("R\u00e9po")
	dir := filepath.Join(parent, name)
	require.NoError(t, os.Mkdir(dir, 0o755))
	roots := map[string]string{"as on disk": dir}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(dir, link); err == nil {
		roots["symlink"] = link
	}
	if runtime.GOOS == "darwin" {
		for label, other := range map[string]string{
			"other letter case":  norm.NFC.String("r\u00e9PO"),
			"other unicode form": norm.NFD.String(name),
		} {
			// Some volumes tell the spellings apart.
			if _, err := os.Stat(filepath.Join(parent, other)); err == nil {
				roots[label] = filepath.Join(parent, other)
			}
		}
	}
	return roots
}

func TestWatcherReportsSavesBelowRespelledRoot(t *testing.T) {
	for label, root := range respelledRoots(t) {
		t.Run(label, func(t *testing.T) {
			hidden := filepath.Join(root, ".tools", "gen.go")
			require.NoError(t, os.MkdirAll(filepath.Dir(hidden), 0o755))
			writeTestFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc Before() {}\n")
			writeTestFile(t, hidden, "package tools\n\nfunc HiddenBefore() {}\n")
			g := graph.New()
			idx := newTestIndexer(g)
			_, err := idx.Index(root)
			require.NoError(t, err)
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			require.NoError(t, w.Start([]string{root}))
			defer func() { require.NoError(t, w.Stop()) }()

			writeTestFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc AfterSave() {}\n")
			writeTestFile(t, hidden, "package tools\n\nfunc HiddenAfterSave() {}\n")
			require.Eventually(t, func() bool {
				return len(g.FindNodesByName("AfterSave")) == 1 && len(g.FindNodesByName("HiddenAfterSave")) == 1
			}, 10*time.Second, 20*time.Millisecond)
			require.Empty(t, g.FindNodesByName("Before"))
			require.Empty(t, g.FindNodesByName("HiddenBefore"))
		})
	}
}

func TestCheckoutWatchReportsPathsBelowRespelledRoot(t *testing.T) {
	for label, root := range respelledRoots(t) {
		t.Run(label, func(t *testing.T) {
			changes := make(chan []string, 64)
			w, err := startCheckoutWatchContext(context.Background(), root, nil, zap.NewNop(), func(paths []string) { changes <- paths })
			require.NoError(t, err)
			defer w.close()

			for _, name := range []string{"main.go", ".hidden.go"} {
				path := filepath.Join(root, name)
				writeTestFile(t, path, "package main\n")
				deadline := time.After(10 * time.Second)
				for seen := false; !seen; {
					select {
					case paths := <-changes:
						seen = slices.Contains(paths, path)
					case <-deadline:
						t.Fatalf("no report of %s", path)
					}
				}
			}
		})
	}
}

func TestWatchRootMapsEventPaths(t *testing.T) {
	sep := string(filepath.Separator)
	root := watchRoot{registered: sep + filepath.Join("home", "link"), reported: sep + filepath.Join("data", "repo")}
	for path, want := range map[string]string{
		sep + filepath.Join("data", "repo"):              root.registered,
		sep + filepath.Join("data", "repo", "a", "b.go"): filepath.Join(root.registered, "a", "b.go"),
		sep + filepath.Join("data", "repo2", "b.go"):     sep + filepath.Join("data", "repo2", "b.go"),
	} {
		require.Equal(t, want, root.registeredPath(path))
	}
	volume := watchRoot{registered: sep, reported: sep}
	require.Equal(t, sep+"b.go", volume.registeredPath(sep+"b.go"))
}

// An overflow names the folder in which changes were lost, if the system knows
// it. Only a loss in an excluded folder needs no rescan.
func TestWatcherOverflowInExcludedFolderNeedsNoReconcile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755))
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(root)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	overflow := func(path string) fswatcher.WatchEvent {
		return fswatcher.WatchEvent{Path: path, Types: []fswatcher.EventType{fswatcher.EventOverflow}}
	}
	require.True(t, w.overflowIsExcluded(filepath.Join(root, ".git", "objects")))
	for _, path := range []string{"", root, filepath.Dir(root), filepath.Join(root, "pkg")} {
		require.False(t, w.overflowIsExcluded(path), path)
	}

	var calls atomic.Int32
	w.reconcileFn = func() { calls.Add(1) }
	w.handleEvent(overflow(filepath.Join(root, ".git", "objects")))
	w.asyncWork.Wait()
	require.Zero(t, calls.Load())
	w.handleEvent(overflow(filepath.Join(root, "pkg")))
	w.asyncWork.Wait()
	require.EqualValues(t, 1, calls.Load())
}

// Changes lost while the watcher starts call for a rescan. They must not make
// the start fail.
func TestWatcherOverflowDuringStartupReconciles(t *testing.T) {
	root := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(root)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	var calls atomic.Int32
	w.reconcileFn = func() { calls.Add(1) }
	fake := newStartupBarrierFakeWatcher()
	w.fsw = fake
	fake.events <- fswatcher.WatchEvent{Path: root, Types: []fswatcher.EventType{fswatcher.EventOverflow}}
	initial, err := w.drainInitialReplay(20 * time.Millisecond)
	require.NoError(t, err)
	w.initialReplayProbeWritten = func(marker string) {
		fake.events <- fswatcher.WatchEvent{Types: []fswatcher.EventType{fswatcher.EventOverflow}}
		fake.events <- fswatcher.WatchEvent{Path: marker, Types: []fswatcher.EventType{fswatcher.EventCreate}}
	}
	require.NoError(t, w.reconcileInitialReplayThroughMarkers([]string{root}, time.Second, initial))
	w.asyncWork.Wait()
	require.Positive(t, calls.Load())
}
