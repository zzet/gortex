//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/excludes"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// pauseSourceSearchCompile starts a source-search compile of patterns and
// returns while it is still running: the notice about the include list, which
// is logged during compilation, blocks until finish is called.
func pauseSourceSearchCompile(t *testing.T, idx *Indexer, patterns []string) (finish func()) {
	t.Helper()
	idx.logger = nil
	idx.SetIgnorePatterns(idx.config.Exclude, []string{"*.go"})
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	core, _ := observer.New(zap.InfoLevel)
	idx.logger = zap.New(core, zap.Hooks(func(zapcore.Entry) error {
		if paused.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return nil
	}))
	go func() {
		defer close(done)
		idx.sourceSearchMatcher(patterns)
	}()
	finish = sync.OnceFunc(func() {
		close(release)
		<-done
	})
	t.Cleanup(finish)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the compile logged no include notice")
	}
	return finish
}

func requireReturns(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what + " waited for another search's exclude compile")
	}
}

func TestSourceSearchDoesNotWaitForAnotherExcludeCompile(t *testing.T) {
	idx := newAdmissionTestIndexer(t, t.TempDir())
	pauseSourceSearchCompile(t, idx, []string{"vendor/"})
	var m *excludes.Matcher
	requireReturns(t, "a search with other patterns", func() {
		m = idx.sourceSearchMatcher([]string{"dist/"})
	})
	require.True(t, m.MatchRel("dist/a.go"))
	require.False(t, m.MatchRel("vendor/a.go"))
}

func TestSourceSearchMatcherChangedDuringCompile(t *testing.T) {
	idx := newAdmissionTestIndexer(t, t.TempDir())
	patterns := []string{"vendor/"}
	finish := pauseSourceSearchCompile(t, idx, patterns)
	requireReturns(t, "an include change", func() {
		idx.SetIgnorePatterns(idx.config.Exclude, []string{"vendor/keep.go"})
	})
	var newer *excludes.Matcher
	requireReturns(t, "a search after the include change", func() {
		newer = idx.sourceSearchMatcher(patterns)
	})
	require.True(t, newer.IncludesRel("vendor/keep.go"))
	finish() // the older compile finishes after the newer one was stored
	m := idx.sourceSearchMatcher(patterns)
	require.True(t, m.IncludesRel("vendor/keep.go"),
		"a compile that began before the change must not be reused after it")
	require.Same(t, newer, m, "the late compile must not replace the newer entry")
	require.Same(t, m, idx.sourceSearchMatcher(patterns),
		"the newer matcher must stay cached")
}

func TestSourceSearchMatcherConcurrentUse(t *testing.T) {
	idx := newAdmissionTestIndexer(t, t.TempDir())
	first, second := []string{"vendor/"}, []string{"dist/"}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			patterns, excluded, open := first, "vendor/a.go", "dist/a.go"
			if i%2 == 1 {
				patterns, excluded, open = second, open, excluded
			}
			m := idx.sourceSearchMatcher(patterns)
			if !m.MatchRel(excluded) || m.MatchRel(open) {
				t.Errorf("search %d got the matcher of other patterns", i)
			}
		})
	}
	wg.Go(func() { idx.SetIgnorePatterns(first, []string{"vendor/keep.go"}) })
	wg.Wait()
	m := idx.sourceSearchMatcher(first)
	require.True(t, m.IncludesRel("vendor/keep.go"))
	require.Same(t, m, idx.sourceSearchMatcher(first))
}
