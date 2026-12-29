//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A save must neither wait for a running build nor be lost to it: the build
// may already have read the file.
func TestSaveDuringATextIndexBuild(t *testing.T) {
	dir, idx := toolWriteTestIndexer(t, 3)
	// The build asks whether the indexer is closing before each file, so this
	// lock stops it with trigramMu held and no file read.
	idx.extractionLifecycle.mu.Lock()
	built := make(chan struct{})
	go func() {
		defer close(built)
		idx.prepareTrigramSearcher(true)
	}()
	require.Eventually(t, func() bool {
		idx.trigramDirty.mu.Lock()
		defer idx.trigramDirty.mu.Unlock()
		return idx.trigramDirty.recording
	}, 30*time.Second, time.Millisecond)
	require.False(t, idx.trigramMu.TryLock(), "the build holds the lock")

	saved := make(chan struct{})
	go func() {
		defer close(saved)
		writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc SavedMeanwhile() {}\n")
		idx.noteTrigramDirty("main.go")
		idx.indexGen.Add(1)
	}()
	select {
	case <-saved:
	case <-time.After(30 * time.Second):
		t.Error("the save waited for the build")
	}
	idx.extractionLifecycle.mu.Unlock()
	<-built
	<-saved

	require.Equal(t, 1, idx.trigramDirty.size(), "the build must not swallow a save made since it started")
	requireLiteral(t, idx, "SavedMeanwhile", boundedRoutePatchedIndex, "main.go", 3)
}

func TestTrigramDirtySetKeepsWhatIsNotedDuringAPatch(t *testing.T) {
	var s trigramDirtySet
	require.False(t, s.note([]string{"early.go"}), "nothing records without an index")
	s.record()
	require.True(t, s.note([]string{"a.go", "b.go", ""}))
	require.Nil(t, s.take(1), "too many for this caller")
	require.Equal(t, 2, s.size())

	taken := s.take(2)
	require.Len(t, taken, 2)
	require.True(t, s.note([]string{"a.go"}), "saved again while the patch reads it")
	delete(taken, "a.go")
	s.putBack(taken)
	require.Equal(t, map[string]struct{}{"a.go": {}, "b.go": {}}, s.take(2))

	require.True(t, s.note([]string{"a.go"}))
	s.stop()
	require.Zero(t, s.size())
	require.False(t, s.note([]string{"a.go"}))
}

func TestLookupsAndSavesRunTogether(t *testing.T) {
	const files, saves = 6, 25
	dir, idx := toolWriteTestIndexer(t, 3)
	name := func(f int) string { return fmt.Sprintf("saved%d.go", f) }
	literal := func(f, n int) string { return fmt.Sprintf("Saved%dTime%d", f, n) }
	save := func(f, n int) {
		writeTestFile(t, filepath.Join(dir, name(f)), "package main\n\nfunc "+literal(f, n)+"() {}\n")
		idx.noteTrigramDirty(name(f))
		idx.indexGen.Add(1)
	}
	for f := range files {
		idx.fileMtimes[name(f)] = 1
		save(f, 0)
	}
	var savers, searchers sync.WaitGroup
	done := make(chan struct{})
	for f := range files {
		savers.Go(func() {
			for n := 1; n <= saves; n++ {
				save(f, n)
			}
		})
	}
	for range 3 {
		searchers.Go(func() {
			for f := 0; ; f = (f + 1) % files {
				select {
				case <-done:
					return
				default:
					idx.grepLiteralBounded(t.Context(), literal(f, saves), 10, 0)
				}
			}
		})
	}
	savers.Wait()
	close(done)
	searchers.Wait()
	waitForTrigramRefresh(t, idx)

	require.NotNil(t, idx.prepareTrigramSearcher(true))
	for f := range files {
		requireLiteral(t, idx, literal(f, saves), boundedRouteIndex, name(f), 3)
	}
}
