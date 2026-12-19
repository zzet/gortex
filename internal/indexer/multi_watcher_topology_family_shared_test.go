package indexer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/thirdparty/fsnotify"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
)

type topologyWatchFixture struct {
	commonDir    string
	worktreesDir string
	roots        []string
	inventory    *gitstate.FamilyInventory

	inventoryCalls atomic.Int64
	mu             sync.Mutex
	watchers       []*GitWatcher
}

func newTopologyWatchFixture(tb testing.TB, worktrees int) *topologyWatchFixture {
	tb.Helper()
	base := tb.TempDir()
	commonDir := filepath.Join(base, "common.git")
	worktreesDir := filepath.Join(commonDir, "worktrees")
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(commonDir, "refs", "heads"), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		tb.Fatal(err)
	}

	fixture := &topologyWatchFixture{
		commonDir:    commonDir,
		worktreesDir: worktreesDir,
		roots:        make([]string, 0, worktrees),
	}
	records := make([]gitstate.WorktreeRecord, 0, worktrees)
	for i := 0; i < worktrees; i++ {
		name := fmt.Sprintf("worktree-%03d", i)
		root := filepath.Join(base, "roots", name)
		admin := filepath.Join(worktreesDir, name)
		if err := os.MkdirAll(root, 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.MkdirAll(admin, 0o755); err != nil {
			tb.Fatal(err)
		}
		fixture.roots = append(fixture.roots, root)
		records = append(records, gitstate.WorktreeRecord{
			Path:           root,
			AdminName:      name,
			IsMain:         i == 0,
			RootAccessible: true,
		})
	}
	fixture.inventory = &gitstate.FamilyInventory{
		CommonDir: commonDir,
		GitDir:    commonDir,
		Records:   records,
	}
	return fixture
}

func (fixture *topologyWatchFixture) watcher(index int) *GitWatcher {
	root := fixture.roots[index%len(fixture.roots)]
	watcher := &GitWatcher{
		repoPath:          root,
		logger:            zap.NewNop(),
		debounce:          5 * time.Millisecond,
		gitDir:            fixture.commonDir,
		commonDir:         fixture.commonDir,
		worktreesDir:      fixture.worktreesDir,
		topologyRetryBase: 5 * time.Millisecond,
		topologyRetryMax:  20 * time.Millisecond,
		refPaths:          make(map[string]struct{}),
		refAdd:            func(string) error { return nil },
		worktreeRoots:     make(map[string]struct{}),
		inventory: func(context.Context, string) (*gitstate.FamilyInventory, error) {
			fixture.inventoryCalls.Add(1)
			return fixture.inventory, nil
		},
	}
	fixture.mu.Lock()
	fixture.watchers = append(fixture.watchers, watcher)
	fixture.mu.Unlock()
	return watcher
}

func (fixture *topologyWatchFixture) activeStats() (unique, duplicates, registrations int) {
	fixture.mu.Lock()
	watchers := append([]*GitWatcher(nil), fixture.watchers...)
	fixture.mu.Unlock()
	counts := make(map[string]int)
	for _, watcher := range watchers {
		for _, path := range watcherTopologyWatchList(watcher) {
			counts[path]++
		}
	}
	for _, count := range counts {
		unique++
		registrations += count
		if count > 1 {
			duplicates += count - 1
		}
	}
	return unique, duplicates, registrations
}

func watcherTopologyWatchList(watcher *GitWatcher) []string {
	watcher.mu.Lock()
	fsw := watcher.fsw
	refs := clonePathSet(watcher.refPaths)
	watcher.mu.Unlock()
	if fsw == nil {
		return nil
	}
	var topology []string
	for _, path := range fsw.WatchList() {
		path = filepath.Clean(path)
		if _, exactRef := refs[path]; !exactRef {
			topology = append(topology, path)
		}
	}
	return topology
}

func watcherTopologySnapshot(watcher *GitWatcher) (owned bool, paths int) {
	watcher.mu.Lock()
	owned = watcher.topologyOwned
	watcher.mu.Unlock()
	return owned, len(watcherTopologyWatchList(watcher))
}

func makeTopologyWatcherStopSafe(t *testing.T, watcher *GitWatcher) {
	t.Helper()
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatalf("fsnotify.NewWatcher: %v", err)
	}
	watcher.mu.Lock()
	watcher.fsw = fsw
	watcher.done = make(chan struct{})
	watcher.stopped = make(chan struct{})
	watcher.mu.Unlock()
	t.Cleanup(func() { _ = watcher.Stop() })
}

func runGitWatcherTestCommand(t testing.TB, dir string, args ...string) {
	t.Helper()
	_ = runGitWatcherTestOutput(t, dir, args...)
}

func runGitWatcherTestOutput(t testing.TB, dir string, args ...string) string {
	t.Helper()
	commandArgs := append([]string{"-C", dir}, args...)
	command := exec.Command("git", commandArgs...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

func newGitRefWatcherFixture(t *testing.T) *GitWatcher {
	t.Helper()
	root := t.TempDir()
	command := exec.Command("git", "-C", root, "init", "-q")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "packed-refs"), []byte("# pack-refs with: peeled fully-peeled sorted\n"), 0o644); err != nil {
		t.Fatalf("write packed-refs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git", "refs", "heads"), 0o755); err != nil {
		t.Fatalf("create heads directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "refs", "heads", "main"), []byte(strings.Repeat("0", 40)+"\n"), 0o644); err != nil {
		t.Fatalf("write active loose ref: %v", err)
	}
	watcher, err := NewGitWatcher(root, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewGitWatcher: %v", err)
	}
	watcher.setTopologyOwner(false)
	if reason := watcher.topologyDegradedReason(); reason != "" {
		t.Fatalf("pre-start follower demotion degraded watcher: %s", reason)
	}
	watcher.topologyRetryBase = 5 * time.Millisecond
	watcher.topologyRetryMax = 20 * time.Millisecond
	t.Cleanup(func() {
		if err := watcher.Stop(); err != nil {
			t.Errorf("GitWatcher.Stop: %v", err)
		}
	})
	return watcher
}
