//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/thirdparty/fswatcher"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func TestMultiWatcherRefreshesGitignoreBeforeNewSourceAdmission(t *testing.T) {
	for _, scope := range []string{"tracked_root", "ancestor", "new_intermediate"} {
		t.Run(scope, func(t *testing.T) {
			root := t.TempDir()
			// The ignore-chain authority uses the actual .git boundary on disk;
			// like the existing config chain tests, no Git process is needed.
			require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
			tracked := root
			ignoreDir := root
			initialIgnoreDir := root
			if scope != "tracked_root" {
				tracked = filepath.Join(root, "projects", "app")
				require.NoError(t, os.MkdirAll(tracked, 0o755))
			}
			if scope == "new_intermediate" {
				ignoreDir = filepath.Dir(tracked)
				initialIgnoreDir = "" // This chain member appears after tracking.
			}
			mi, w, reconciled := newGitignoreRefreshWatcher(t, tracked, initialIgnoreDir, "# initially allowed\n")
			path := filepath.Join(tracked, "ignored.go")
			filter := &watcherExcludeFilter{w: w}
			require.True(t, filter.ShouldInclude(path), "precondition: initial policy admits this source path")

			// Commit-style ordering: ignore policy lands before the new untracked
			// file. An ancestor edit need not emit any event inside tracked.
			require.NoError(t, os.WriteFile(filepath.Join(ignoreDir, ".gitignore"), []byte("ignored.go\n"), 0o644))
			writeFile(t, path, "package app\n\nfunc MustStayIgnored() {}\n")
			awaitBackendExclusion(t, filter, path, "raw backend admission must observe the new policy")
			require.True(t, w.isExcluded(path), "semantic admission must agree with the backend")
			ticket, err := w.EnqueueFileMutation(context.Background(), path)
			require.NoError(t, err)
			require.Nil(t, ticket, "ignored source must not acquire a mutation generation")
			awaitGitignoreReconcile(t, reconciled)
			require.Empty(t, mi.graph.FindNodesByName("MustStayIgnored"))
			require.NotEmpty(t, mi.graph.FindNodesByName("Kept"))
		})
	}
}

// Ignore changes affect existing graph membership even if no source file is
// subsequently touched. The real coalesced reconcile must both withdraw and
// rediscover under the new policy; a predicate-only fix cannot pass this.
func TestMultiWatcherRefreshesGitignoreMembershipWithoutSourceEdits(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	tracked := filepath.Join(root, "projects", "app")
	require.NoError(t, os.MkdirAll(tracked, 0o755))
	dropped := filepath.Join(tracked, "drop.go")
	restored := filepath.Join(tracked, "restored.go")
	writeFile(t, dropped, "package app\n\nfunc Dropped() {}\n")
	writeFile(t, restored, "package app\n\nfunc Restored() {}\n")
	mi, w, reconciled := newGitignoreRefreshWatcher(t, tracked, root, "restored.go\n")
	filter := &watcherExcludeFilter{w: w}
	require.True(t, filter.ShouldInclude(dropped))
	require.False(t, filter.ShouldInclude(restored), "precondition: ancestor policy excludes the file")
	require.NotEmpty(t, mi.graph.FindNodesByName("Dropped"))
	require.Empty(t, mi.graph.FindNodesByName("Restored"))

	// Only the ancestor's policy changes. Neither source receives a watcher
	// event; any ordinary admission check inside tracked must notice the new
	// chain snapshot and coalesce one real policy reconcile.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("drop.go\n"), 0o644))
	awaitBackendExclusion(t, filter, dropped, "new policy must reach backend admission")
	require.True(t, filter.ShouldInclude(restored), "the stale backend must not hide re-included source")
	require.True(t, w.isExcluded(dropped))
	require.False(t, w.isExcluded(restored))
	awaitGitignoreReconcile(t, reconciled)
	require.Empty(t, mi.graph.FindNodesByName("Dropped"), "newly excluded existing payload must leave")
	require.NotEmpty(t, mi.graph.FindNodesByName("Restored"), "unignore must rediscover untouched disk source")
	require.NotEmpty(t, mi.graph.FindNodesByName("Kept"))

	// The real point producer must use the refreshed policy as well. This
	// also covers a path subsequently saved after it is re-included.
	writeFile(t, restored, "package app\n\nfunc RestoredNow() {}\n")
	require.NoError(t, w.patchGraphAfterReceiptCheck(restored, ChangeModified))
	require.NotEmpty(t, mi.graph.FindNodesByName("RestoredNow"))
	require.Empty(t, mi.graph.FindNodesByName("Restored"))
}

// The backend filter hides an event under a policy it checked just before the
// change, and nothing happens afterwards. The scheduled check alone must find
// the change and bring the file in.
func TestMultiWatcherFindsPolicyChangeAfterLastEventOfBurst(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	tracked := filepath.Join(root, "projects", "app")
	require.NoError(t, os.MkdirAll(tracked, 0o755))
	mi, w, reconciled := newGitignoreRefreshWatcher(t, tracked, root, "restored.go\n")
	filter := &watcherExcludeFilter{w: w}
	restored := filepath.Join(tracked, "restored.go")
	require.False(t, filter.ShouldInclude(restored), "precondition: ancestor policy excludes the file")

	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("# open now\n"), 0o644))
	writeFile(t, restored, "package app\n\nfunc Restored() {}\n")
	filter.ShouldInclude(restored) // The file's only event; hidden while the old check is reused.
	awaitGitignoreReconcile(t, reconciled)
	require.NotEmpty(t, mi.graph.FindNodesByName("Restored"))
	require.True(t, filter.ShouldInclude(restored))
}

// Fake time makes the reuse window exact: one check per window however many
// events arrive, a change in the window found at its end, and no check left
// scheduled once the tree is quiet.
func TestWatcherExcludePolicyChangeDuringBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		var mu sync.Mutex
		policy, checks := []string{"gen/"}, 0
		reconciles := make(chan struct{}, 8)
		w := &Watcher{
			indexer: &Indexer{rootPath: root},
			currentExcludePatterns: func() []string {
				mu.Lock()
				defer mu.Unlock()
				checks++
				return policy
			},
			currentIncludePatterns: func() []string { return nil },
			reconcileFn:            func() { reconciles <- struct{}{} },
		}
		w.excludePolicyPatterns = policy
		w.excludePolicyMatcher = excludes.New(policy)
		filter := &watcherExcludeFilter{w: w}
		hidden := filepath.Join(root, "gen", "a.go")
		burst := func(want bool) {
			t.Helper()
			for range 1000 {
				require.Equal(t, want, filter.ShouldInclude(hidden))
			}
		}
		checked := func() int {
			mu.Lock()
			defer mu.Unlock()
			return checks
		}

		burst(false)
		require.Equal(t, 1, checked(), "a burst reuses one check")

		mu.Lock()
		policy = []string{"other/"}
		mu.Unlock()
		burst(false)
		require.Empty(t, reconciles)

		time.Sleep(excludePolicyReuse)
		synctest.Wait()
		require.Equal(t, 2, checked())
		require.Len(t, reconciles, 1, "the scheduled check finds the change without another event")
		burst(true)
		require.False(t, filter.ShouldInclude(filepath.Join(root, "other", "a.go")))

		time.Sleep(time.Hour)
		synctest.Wait()
		require.Len(t, reconciles, 1, "an unchanged policy does not reconcile again")
		require.Equal(t, 4, checked(), "a quiet tree is not checked")
	})
}

// Stop cancels the scheduled policy check instead of waiting for it, and
// nothing reads the policy after Stop returned.
func TestWatcherStopCancelsExcludePolicyCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		policy := []string{"gen/"}
		var checks atomic.Int64
		w := &Watcher{
			indexer: &Indexer{rootPath: root},
			currentExcludePatterns: func() []string {
				checks.Add(1)
				return policy
			},
			currentIncludePatterns: func() []string { return nil },
			degradedNoFsnotify:     true,
			done:                   make(chan struct{}),
		}
		w.excludePolicyPatterns = policy
		w.excludePolicyMatcher = excludes.New(policy)
		filter := &watcherExcludeFilter{w: w}
		filter.ShouldInclude(filepath.Join(root, "a.go"))

		start := time.Now()
		require.NoError(t, w.Stop())
		require.Zero(t, time.Since(start), "Stop must not wait for the reuse window")
		filter.ShouldInclude(filepath.Join(root, "a.go")) // The backend's last event.
		time.Sleep(time.Hour)
		synctest.Wait()
		require.EqualValues(t, 1, checks.Load())
	})
}

// Callers of the original constructor retain their explicit static policy,
// even when the MultiIndexer happens to have a ConfigManager available.
func TestMultiWatcherPreservesCallerSuppliedExcludePolicy(t *testing.T) {
	root := t.TempDir()
	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("app", root)
	mi := NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	idx := newTestIndexer(mi.graph)
	idx.SetRootPath(root)
	idx.SetRepoPrefix("app")
	mi.repos["app"] = &RepoMetadata{RepoPrefix: "app", RootPath: root}
	mi.indexers["app"] = idx
	mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"app": {Exclude: []string{"custom.go"}}}, zap.NewNop())
	require.NoError(t, err)
	w := mw.watchers["app"]
	w.degradedNoFsnotify = true
	t.Cleanup(func() { require.NoError(t, w.Stop()) })
	filter := &watcherExcludeFilter{w: w}
	custom := filepath.Join(root, "custom.go")
	ordinary := filepath.Join(root, "ordinary.go")
	require.False(t, filter.ShouldInclude(custom))
	require.True(t, filter.ShouldInclude(ordinary))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ordinary.go\n"), 0o644))
	require.False(t, filter.ShouldInclude(custom), "explicit custom exclusion must not be discarded")
	require.True(t, filter.ShouldInclude(ordinary), "this caller did not opt into ConfigManager's live policy")
	require.True(t, w.isExcluded(custom))
	require.False(t, w.isExcluded(ordinary))
}

// Refresh must preserve the include override while applying the parent rule,
// and an unchanged ConfigManager snapshot must retain the compiled matcher.
func TestMultiWatcherRefreshPreservesNegationIncludesAndWarnings(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	writeFile(t, filepath.Join(root, ".gortex.yaml"), "include:\n  - vendor/keep.go\n")
	writeExcludeFixture(t, filepath.Join(root, "vendor/keep.go"), "package app\nfunc Included() {}\n")
	writeExcludeFixture(t, filepath.Join(root, "dir/keep.go"), "package app\nfunc Negated() {}\n")
	mi, w, reconciled := newGitignoreRefreshWatcher(t, root, root, "# initially open\n")
	idx := mi.GetIndexer("app")
	core, logs := observer.New(zap.WarnLevel)
	idx.logger = zap.New(core)
	filter := &watcherExcludeFilter{w: w}
	included := filepath.Join(root, "vendor/keep.go")
	negated := filepath.Join(root, "dir/keep.go")
	require.True(t, filter.ShouldInclude(included))
	require.NotEmpty(t, mi.graph.FindNodesByName("Included"))
	require.NotEmpty(t, mi.graph.FindNodesByName("Negated"))

	for _, rules := range []string{"dir/\n!/dir/keep.go\n", "dir/\n!/dir/keep.go\n# second refresh\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte(rules), 0o644))
		t.Run(fmt.Sprintf("refresh_%d", len(rules)), func(t *testing.T) {
			awaitBackendExclusion(t, filter, negated, "negation cannot reopen an excluded parent")
			require.True(t, filter.ShouldInclude(included), "refresh must rebuild includes too")
			require.False(t, w.isExcluded(included))
			awaitGitignoreReconcile(t, reconciled)
			require.NotEmpty(t, mi.graph.FindNodesByName("Included"))
			require.Empty(t, mi.graph.FindNodesByName("Negated"))
			require.True(t, idx.excludeMatcher().IncludesRel("vendor/keep.go"))
		})
	}
	require.Len(t, logs.FilterMessage("indexer: re-include is blocked by an excluded parent; reopen each parent folder (for example: !/agent/, /agent/*, !/agent/skills/)").All(), 1,
		"warning must be keyed by repo and pattern across refreshes")
	matcher := w.currentExcludeMatcher()
	indexMatcher := idx.excludeMatcher()
	require.Same(t, matcher, w.currentExcludeMatcher(), "no-change snapshot must reuse the matcher")
	_, err := mi.IncrementalReindexRepo("app", nil)
	require.NoError(t, err)
	require.Same(t, indexMatcher, idx.excludeMatcher())
	select {
	case err := <-reconciled:
		t.Fatalf("unchanged policy scheduled another reconcile: %v", err)
	default:
	}

	// Includes override only the flat list, never a per-folder ignore file.
	writeFile(t, filepath.Join(root, "vendor/.gortexignore"), "keep.go\n")
	w.forgetDirIgnores(filepath.Join(root, "vendor/.gortexignore"), []fswatcher.EventType{fswatcher.EventMod})
	require.True(t, filter.ShouldInclude(included), "backend defers per-folder rules")
	require.True(t, w.isExcluded(included))
}
