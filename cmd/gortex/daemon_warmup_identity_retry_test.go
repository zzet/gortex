package main

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// slowFamilyInventory is a little over the default two-second identity
// budget: a worktree-family inventory that misses it even with nothing else
// running.
const slowFamilyInventory = 2200 * time.Millisecond

// bareWorktreeFamily builds the layout from #2220: a bare repository at
// repo/.git, its HEAD worktree at repo/main, and linked worktrees beside it.
// It returns the bare root and the HEAD worktree.
func bareWorktreeFamily(t *testing.T, linked int) (bare, head string) {
	t.Helper()
	git := initTestGit(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	seed := filepath.Join(tmp, "seed")
	writeInitTree(t, seed, map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() { B() }\n",
		"pkg/b.go": "package pkg\n\nfunc B() {}\n",
	})
	git("", "init", "-q", "-b", "main", "--", seed)
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "seed")
	bare = filepath.Join(tmp, "repo")
	git("", "clone", "-q", "--bare", "--", seed, filepath.Join(bare, ".git"))
	head = filepath.Join(bare, "main")
	git(bare, "worktree", "add", "-q", head, "main")
	for i := range linked {
		name := fmt.Sprintf("feature-%02d", i)
		git(bare, "worktree", "add", "-q", "-b", name, filepath.Join(bare, name), "main")
	}
	return bare, head
}

// bareFamilyWarmup is one store that successive daemon starts warm up from,
// with the family's bare root configured as the user wrote it: no name.
type bareFamilyWarmup struct {
	g    *store_sqlite.Store
	dir  string
	bare string
}

// run starts a daemon over the store as a fresh process does, with a new
// config manager and multi-indexer, and runs its warmup. stop ends that daemon;
// it also runs at cleanup.
func (f *bareFamilyWarmup) run(t *testing.T) (state *daemonState, stop func()) {
	t.Helper()
	cm, err := config.NewConfigManager(filepath.Join(f.dir, "config.yaml"))
	require.NoError(t, err)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: f.bare}})
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	mi := indexer.NewMultiIndexer(f.g, reg, search.NewNull(), cm, zap.NewNop())
	state = &daemonState{graph: f.g, multiIndexer: mi, configManager: cm}
	watcher, _ := warmupDaemonStateContext(context.Background(), state, zap.NewNop(), func() {}, nil)
	var once sync.Once
	stop = func() {
		once.Do(func() {
			if watcher != nil {
				_ = watcher.Stop()
			}
			require.NoError(t, mi.Close(context.Background()))
		})
	}
	t.Cleanup(stop)
	return state, stop
}

// A configured bare root whose worktree family is large can miss the default
// two-second identity budget even in the serial retry, when it runs alone:
// naming its prefix inventories the whole family, one Git process per linked
// worktree (#2220 review). The serial retry must get a budget that covers it,
// on the warm reconcile path and the cold track path alike. The hook makes
// every inventory of the bare root take a little over two seconds.
func TestWarmupSerialRetryOutlastsDefaultIdentityBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seeded bool
		path   string
	}{
		{name: "warm reconcile", seeded: true, path: "reconcile"},
		{name: "cold track", seeded: false, path: "track"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bare, head := bareWorktreeFamily(t, 12)
			dir := t.TempDir()
			g, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, g.Close()) })
			f := &bareFamilyWarmup{g: g, dir: dir, bare: bare}

			if tc.seeded {
				// A previous daemon indexed the HEAD worktree, so the next
				// start reconciles against its persisted mtimes.
				prev, stop := f.run(t)
				load, ok := prev.multiIndexer.RepoLoadFor(bare)
				require.True(t, ok)
				require.Equal(t, indexer.RepoLoadReady, load.State, "seed warmup: %s", load.Reason)
				stop()
			}

			var slow atomic.Bool
			var inventories atomic.Int32
			t.Cleanup(indexer.SetTrackNamingHookForTest(func(ctx context.Context, root string) {
				if !slow.Load() || !sameDirForTest(root, bare) {
					return
				}
				inventories.Add(1)
				timer := time.NewTimer(slowFamilyInventory)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done(): // Git is killed at the discovery deadline
				}
			}))
			type attempt struct {
				path string
				err  error
			}
			var mu sync.Mutex
			var attempts []attempt
			stubLoads(t, func(ctx context.Context, entry config.RepoEntry, _ int, real func(context.Context) (string, error)) (string, error) {
				path, err := real(ctx)
				if sameDirForTest(entry.Path, head) {
					mu.Lock()
					attempts = append(attempts, attempt{path: path, err: err})
					mu.Unlock()
				}
				return path, err
			})

			slow.Store(true)
			state, _ := f.run(t)
			slow.Store(false)

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, attempts, 2, "the HEAD worktree loads in the parallel burst and once more in the serial retry")
			assert.Equal(t, tc.path, attempts[0].path)
			assert.ErrorIs(t, attempts[0].err, indexer.ErrRepoIdentityPending, "the burst attempt misses the default identity budget")
			assert.NoError(t, attempts[1].err, "the serial retry must outlast the slow inventory")
			assert.GreaterOrEqual(t, inventories.Load(), int32(2), "each attempt inventoried the family")
			load, ok := state.multiIndexer.RepoLoadFor(bare)
			require.True(t, ok)
			assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
			meta := state.multiIndexer.GetMetadata("repo")
			require.NotNil(t, meta, "the bare root's prefix is registered")
			assert.True(t, sameDirForTest(meta.RootPath, head), "registered at the HEAD worktree, got %s", meta.RootPath)
		})
	}
}

// The serial retry pass has a total deadline. With three deferred roots whose
// retry each takes longer than it, only the first is retried; the other two end
// failed with their identity-pending refusal and the pass-deadline note, at
// about the deadline rather than after three retries. A repository the
// parallel burst loaded is already ready while the pass runs.
func TestWarmupRetryPassStopsAtItsDeadline(t *testing.T) {
	const retryTime = 500 * time.Millisecond
	prev := warmupRetryPassTimeout
	warmupRetryPassTimeout = 300 * time.Millisecond
	t.Cleanup(func() { warmupRetryPassTimeout = prev })

	f := newWarmupWALRetryFixture(t, "a", "b", "c", "ok")
	var mu sync.Mutex
	var retried []string
	var passStart time.Time
	var healthyDuringPass indexer.RepoLoad
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		if entry.Path == f.repos["ok"] {
			return real(ctx)
		}
		if call == 1 {
			return "reconcile", identityPending(entry)
		}
		mu.Lock()
		if passStart.IsZero() {
			passStart = time.Now()
		}
		retried = append(retried, entry.Path)
		healthyDuringPass, _ = f.mi.RepoLoadFor(f.repos["ok"])
		mu.Unlock()
		time.Sleep(retryTime) // a stuck root, within its own bounds
		return "reconcile", identityPending(entry)
	})

	runWarmup(t, context.Background(), f)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, retried, 1, "the pass starts no retry after its deadline")
	assert.Equal(t, indexer.RepoLoadReady, healthyDuringPass.State,
		"a repository the parallel burst loaded is ready before the pass ends")
	for _, name := range []string{"a", "b", "c"} {
		load, ok := f.mi.RepoLoadFor(f.repos[name])
		require.True(t, ok)
		assert.Equal(t, indexer.RepoLoadFailed, load.State, "%s: %s", name, load.Reason)
		assert.Contains(t, load.Reason, indexer.ErrRepoIdentityPending.Error(), name)
		if f.repos[name] == retried[0] {
			assert.NotContains(t, load.Reason, errWarmupRetryPassExpired.Error(), "the retried root fails with its own refusal")
			continue
		}
		assert.Contains(t, load.Reason, errWarmupRetryPassExpired.Error(), name)
		assert.Less(t, load.Since.Sub(passStart), 2*retryTime,
			"%s ends at about the deadline plus the retry in flight, not after three retries", name)
	}
	load, ok := f.mi.RepoLoadFor(f.repos["ok"])
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
}
