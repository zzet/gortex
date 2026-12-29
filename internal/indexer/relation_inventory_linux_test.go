//go:build linux && (!gortex_indexer_sharded || gortex_indexer_shard2)

package indexer

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

func TestRelationDirectoryRegistrationGap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		types []fswatcher.EventType
	}{
		{"moved-in", []fswatcher.EventType{fswatcher.EventRename, fswatcher.EventCreate}},
		{"access-restored", []fswatcher.EventType{fswatcher.EventChmod}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := canonicalTempRoot(t)
			w := newBarrierTestWatcher(t, root, config.WatchConfig{})
			w.degradedNoFsnotify = true
			t.Cleanup(func() { require.NoError(t, w.Stop()); w.indexer.Close() })
			child := filepath.Join(root, "child")
			require.NoError(t, os.Mkdir(child, 0755))
			source := filepath.Join(child, "added.go")
			require.NoError(t, os.WriteFile(source, []byte("package child\nfunc Added() {}\n"), 0644))
			scans := make(chan map[string]struct{}, 1)
			w.scanFn = func(dirs map[string]struct{}) { scans <- dirs }
			w.handleEvent(fswatcher.WatchEvent{Path: child, Types: tc.types})
			select {
			case dirs := <-scans:
				require.Contains(t, dirs, child)
			case <-time.After(2 * time.Second):
				t.Fatal("directory with existing sources was not rescanned")
			}
			require.True(t, w.relations.coverageLost.Load(), "one scan does not establish a missing directory watch")
		})
	}
}

func TestRelationInventoryDetectsMissingEvents(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	require.NoError(t, os.Mkdir(child, 0755))
	path := filepath.Join(child, "caller.go")
	require.NoError(t, os.WriteFile(path, []byte("package child\nfunc A() {}\n"), 0644))
	capture := func() *relationInventory {
		i := &relationInventory{directories: make(map[string]struct{})}
		for _, p := range []string{child, path} {
			info, err := os.Lstat(p)
			require.NoError(t, err)
			i.record(p, filepath.Base(p), fs.FileInfoToDirEntry(info))
		}
		return i
	}
	past := time.Unix(1600000000, 0)
	require.NoError(t, os.Chtimes(child, past, past))
	before := capture()
	require.True(t, before.unchanged(t.Context()))
	require.NoError(t, os.WriteFile(filepath.Join(child, "new.go"), []byte("package child\nfunc New() { A() }\n"), 0644))
	require.False(t, before.unchanged(t.Context()), "a silently skipped child directory changed")
	before = capture()
	require.True(t, before.unchanged(t.Context()))
	require.NoError(t, os.Link(path, filepath.Join(root, "outside.go")))
	require.False(t, before.unchanged(t.Context()), "a new outside alias must invalidate a prior proof")
	require.False(t, capture().unchanged(t.Context()), "an existing alias must not get a reusable proof")
}
