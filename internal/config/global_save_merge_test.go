package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestGlobalConfigSave_TwoInstancesPreserveDisjointScalarSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	seed := &GlobalConfig{
		ActiveProject: "initial",
		Daemon: DaemonConfig{
			MemoryLimit: "2GiB",
		},
	}
	seed.SetConfigPath(path)
	require.NoError(t, seed.Save())

	a, err := LoadGlobal(path)
	require.NoError(t, err)
	b, err := LoadGlobal(path)
	require.NoError(t, err)

	// B changes several scalar keys (including a sibling inside daemon:) and saves.
	b.Daemon.HTTPAddr = "127.0.0.1:7411"
	b.Review.Post.AllowPublic = true
	b.MCP.AllowEmbedded = true
	require.NoError(t, b.Save())

	// A (loaded before B's save) changes different scalar keys and saves.
	autoRefresh := false
	a.ActiveProject = "work"
	a.Daemon.MemoryLimit = "4GiB"
	a.Agents.AutoRefresh = &autoRefresh
	require.NoError(t, a.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, "work", reloaded.ActiveProject)
	assert.Equal(t, "4GiB", reloaded.Daemon.MemoryLimit)
	assert.Equal(t, "127.0.0.1:7411", reloaded.Daemon.HTTPAddr)
	assert.True(t, reloaded.Review.Post.AllowPublic)
	assert.True(t, reloaded.MCP.AllowEmbedded)
	assert.False(t, reloaded.Agents.AutoRefreshEnabled())
}

func TestGlobalConfigSave_TwoInstancesPreserveReposScalarsAndLSPBuildTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo0 := t.TempDir()
	repoA := t.TempDir()
	repoB := t.TempDir()
	trustRootB := t.TempDir()

	seed := &GlobalConfig{
		Repos: []RepoEntry{{Path: repo0, Name: "base"}},
	}
	seed.SetConfigPath(path)
	require.NoError(t, seed.Save())

	// Two independent GlobalConfig instances loaded from the same file.
	a, err := LoadGlobal(path)
	require.NoError(t, err)
	b, err := LoadGlobal(path)
	require.NoError(t, err)

	// B updates lsp.build_trust, a scalar setting, and adds repoB, then saves.
	require.NoError(t, b.SetLSPBuildTrust(LSPBuildTrustModeProject, trustRootB))
	b.Daemon.MemoryLimit = "6GiB"
	require.NoError(t, b.AddRepo(RepoEntry{Path: repoB, Name: "repo-b"}))
	require.NoError(t, b.Save())

	// A (still holding its pre-B snapshot) adds repoA and updates a different
	// scalar key, then saves.
	a.ActiveProject = "alpha"
	require.NoError(t, a.AddRepo(RepoEntry{Path: repoA, Name: "repo-a"}))
	require.NoError(t, a.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.NotNil(t, reloaded.FindRepoByPath(repo0), "initial repo must survive")
	assert.NotNil(t, reloaded.FindRepoByPath(repoB), "B's repo addition must survive A's save")
	assert.NotNil(t, reloaded.FindRepoByPath(repoA), "A's repo addition must survive")
	assert.Equal(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(trustRootB), "B's lsp.build_trust must survive A's save")
	assert.Equal(t, "6GiB", reloaded.Daemon.MemoryLimit, "B's scalar setting must survive A's save")
	assert.Equal(t, "alpha", reloaded.ActiveProject, "A's scalar setting must survive")

	// A's in-memory view should also reflect the merged state after Save.
	assert.Equal(t, LSPBuildTrustModeProject, a.LSPBuildTrustMode(trustRootB))
	assert.NotNil(t, a.FindRepoByPath(repoB))
}

func TestGlobalConfigSave_TwoInstancesMergeLSPBuildTrustEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	root0 := t.TempDir()
	rootA := t.TempDir()
	rootB := t.TempDir()

	t.Run("disjoint project roots merge", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "config.yaml")
		seed := &GlobalConfig{}
		seed.SetConfigPath(p)
		require.NoError(t, seed.SetLSPBuildTrust(LSPBuildTrustModeProject, root0))
		require.NoError(t, seed.Save())

		a, err := LoadGlobal(p)
		require.NoError(t, err)
		b, err := LoadGlobal(p)
		require.NoError(t, err)

		require.NoError(t, b.SetLSPBuildTrust(LSPBuildTrustModeProject, rootB))
		require.NoError(t, b.Save())

		require.NoError(t, a.SetLSPBuildTrust(LSPBuildTrustModeProject, rootA))
		require.NoError(t, a.Save())

		reloaded, err := LoadGlobal(p)
		require.NoError(t, err)
		assert.Equal(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(root0))
		assert.Equal(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(rootA))
		assert.Equal(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(rootB))
	})

	t.Run("global trust survives concurrent repo save on fresh file", func(t *testing.T) {
		// Both A and B load before config.yaml exists on disk.
		a, err := LoadGlobal(path)
		require.NoError(t, err)
		b, err := LoadGlobal(path)
		require.NoError(t, err)

		require.NoError(t, b.SetLSPBuildTrust(LSPBuildTrustModeGlobal, ""))
		require.NoError(t, b.Save())

		require.NoError(t, a.AddRepo(RepoEntry{Path: rootA, Name: "repo-a"}))
		require.NoError(t, a.Save())

		reloaded, err := LoadGlobal(path)
		require.NoError(t, err)
		assert.Equal(t, LSPBuildTrustModeGlobal, reloaded.LSPBuildTrustMode(rootA))
		assert.NotNil(t, reloaded.FindRepoByPath(rootA))
	})
}

func TestGlobalConfigSave_RespectsDeletesWhilePreservingConcurrentAdds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repo1 := t.TempDir()
	repo2 := t.TempDir()
	repo3 := t.TempDir()

	seed := &GlobalConfig{
		Repos:         []RepoEntry{{Path: repo1, Name: "r1"}, {Path: repo2, Name: "r2"}},
		Exclude:       []string{"dist/"},
		ActiveProject: "old",
	}
	seed.SetConfigPath(path)
	require.NoError(t, seed.Save())

	a, err := LoadGlobal(path)
	require.NoError(t, err)
	b, err := LoadGlobal(path)
	require.NoError(t, err)

	// B adds repo3, appends exclude "vendor/", and trusts swift globally.
	require.NoError(t, b.AddRepo(RepoEntry{Path: repo3, Name: "r3"}))
	b.Exclude = append(b.Exclude, "vendor/")
	b.LSP.BuildTrust.Global = []string{"swift"}
	require.NoError(t, b.Save())

	// A clears active_project, removes repo1 via RemoveRepoAndSaveIfPresent, and
	// appends exclude "build/" on a subsequent Save.
	removed, err := a.RemoveRepoAndSaveIfPresent(repo1)
	require.NoError(t, err)
	require.True(t, removed)

	a.ActiveProject = ""
	a.Exclude = append(a.Exclude, "build/")
	require.NoError(t, a.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Nil(t, reloaded.FindRepoByPath(repo1), "A's deletion of repo1 must persist")
	assert.NotNil(t, reloaded.FindRepoByPath(repo2), "untouched repo2 must survive")
	assert.NotNil(t, reloaded.FindRepoByPath(repo3), "B's concurrent addition of repo3 must survive")
	assert.Equal(t, "", reloaded.ActiveProject, "A's explicit clear of active_project must persist")
	assert.Equal(t, []string{"swift"}, reloaded.LSP.BuildTrust.Global, "B's lsp.build_trust must survive")
	assert.ElementsMatch(t, []string{"dist/", "vendor/", "build/"}, reloaded.Exclude)

	// Symmetric case: B deletes repo2 while A (loaded earlier) adds another repo.
	a2, err := LoadGlobal(path)
	require.NoError(t, err)
	b2, err := LoadGlobal(path)
	require.NoError(t, err)

	require.NoError(t, b2.RemoveRepo(repo2))
	require.NoError(t, b2.Save())

	repo4 := t.TempDir()
	require.NoError(t, a2.AddRepo(RepoEntry{Path: repo4, Name: "r4"}))
	require.NoError(t, a2.Save())

	reloaded2, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Nil(t, reloaded2.FindRepoByPath(repo2), "B's deletion of repo2 must not be resurrected by A")
	assert.NotNil(t, reloaded2.FindRepoByPath(repo3))
	assert.NotNil(t, reloaded2.FindRepoByPath(repo4))
}

func TestGlobalConfigSave_PreservesUnknownKeysAndSiblingDeletes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := []byte("daemon:\n  memory_limit: 2GiB\nfuture_section:\n  enabled: true\n")
	require.NoError(t, os.WriteFile(path, initial, 0o600))

	a, err := LoadGlobal(path)
	require.NoError(t, err)
	b, err := LoadGlobal(path)
	require.NoError(t, err)

	// B adds daemon.http_addr.
	b.Daemon.HTTPAddr = "127.0.0.1:7411"
	require.NoError(t, b.Save())

	// A clears daemon.memory_limit (leaving A.Daemon empty / omitted on marshal).
	a.Daemon.MemoryLimit = ""
	require.NoError(t, a.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, "", reloaded.Daemon.MemoryLimit, "A's cleared memory_limit must be removed")
	assert.Equal(t, "127.0.0.1:7411", reloaded.Daemon.HTTPAddr, "B's sibling daemon.http_addr must survive A emptying Daemon")

	rawBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal(rawBytes, &raw))
	assert.Equal(t, map[string]any{"enabled": true}, raw["future_section"], "unknown keys must survive Save")
}

func TestGlobalConfigSave_ConcurrentIndependentInstancesAndFileLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const workers = 8
	repos := make([]string, workers)
	for i := range repos {
		repos[i] = t.TempDir()
	}

	// Pre-load all 8 independent instances from the same initial state so every
	// goroutine races with a genuinely stale snapshot.
	instances := make([]*GlobalConfig, workers)
	for i := range workers {
		gc, err := LoadGlobal(path)
		require.NoError(t, err)
		require.NoError(t, gc.AddRepo(RepoEntry{Path: repos[i], Name: fmt.Sprintf("repo-%d", i)}))
		gc.Exclude = append(gc.Exclude, fmt.Sprintf("tmp-%d/", i))
		instances[i] = gc
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs <- instances[idx].Save()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	for i, r := range repos {
		assert.NotNil(t, reloaded.FindRepoByPath(r), "repo %d must survive concurrent independent saves", i)
	}
	assert.Len(t, reloaded.Exclude, workers)

	// Verify Save waits on the cross-process lock file (config.yaml.lock).
	extLock := flock.New(filepath.Clean(path) + ".lock")
	locked, err := extLock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = extLock.Unlock() })

	gc, err := LoadGlobal(path)
	require.NoError(t, err)
	gc.ActiveProject = "locked-test"

	saveDone := make(chan error, 1)
	go func() {
		saveDone <- gc.Save()
	}()

	select {
	case err := <-saveDone:
		_ = extLock.Unlock()
		t.Fatalf("Save completed while cross-process lock was held (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	require.NoError(t, extLock.Unlock())
	select {
	case err := <-saveDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Save did not complete after cross-process lock was released")
	}

	final, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, "locked-test", final.ActiveProject)
}

// A long-lived instance (the daemon's) that loaded a trusted root must not
// bring the trust back after the user removed it from another process.
func TestGlobalConfigSave_StaleInstanceDoesNotRestoreRemovedTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	root := t.TempDir()
	repo := t.TempDir()
	seed, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, seed.SetLSPBuildTrust(LSPBuildTrustModeProject, root))
	seed.LSP.BuildTrust.Global = []string{LSPBuildTrustAll}
	require.NoError(t, seed.Save())

	daemon, err := LoadGlobal(path)
	require.NoError(t, err)
	cli, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, cli.SetLSPBuildTrust(LSPBuildTrustModeOff, root))
	require.NoError(t, cli.Save())

	require.NoError(t, daemon.AddRepo(RepoEntry{Path: repo, Name: "repo"}))
	require.NoError(t, daemon.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, LSPBuildTrustModeOff, reloaded.LSPBuildTrustMode(root))
	assert.NotNil(t, reloaded.FindRepoByPath(repo))
	assert.Equal(t, LSPBuildTrustModeOff, daemon.LSPBuildTrustMode(root), "the saving instance follows the merged file")
}

// An empty server list on a project entry trusts every server, so merging two
// narrowed lists must never produce an empty one.
func TestGlobalConfigSave_ConcurrentServerNarrowingNeverTrustsEveryServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	root := t.TempDir()
	seed, err := LoadGlobal(path)
	require.NoError(t, err)
	seed.LSP.BuildTrust.Projects = []LSPBuildTrustProject{{Root: root, Servers: []string{"gopls", "pyright"}}}
	require.NoError(t, seed.Save())

	a, err := LoadGlobal(path)
	require.NoError(t, err)
	b, err := LoadGlobal(path)
	require.NoError(t, err)
	b.LSP.BuildTrust.Projects[0].Servers = []string{"pyright"}
	require.NoError(t, b.Save())
	a.LSP.BuildTrust.Projects[0].Servers = []string{"gopls"}
	require.NoError(t, a.Save())

	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	require.Len(t, reloaded.LSP.BuildTrust.Projects, 1)
	assert.NotEmpty(t, reloaded.LSP.BuildTrust.Projects[0].Servers)
	assert.NotEqual(t, LSPBuildTrustModeProject, reloaded.LSPBuildTrustMode(root))
}

// Repos merged in from disk must invalidate lookups cached while the save ran.
func TestGlobalConfigSave_MergedReposInvalidateCachedLookups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	repoA := t.TempDir()
	repoB := t.TempDir()
	seed, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, seed.AddRepo(RepoEntry{Path: repoA, Name: "repo-a"}))
	require.NoError(t, seed.Save())

	cm, err := NewConfigManager(path)
	require.NoError(t, err)
	other, err := LoadGlobal(path)
	require.NoError(t, err)
	require.NoError(t, other.AddRepo(RepoEntry{Path: repoB, Name: "repo-b"}))
	require.NoError(t, other.Save())

	originalWriter := globalConfigWriteFile
	globalConfigWriteFile = func(p string, data []byte, perm os.FileMode) error {
		_ = cm.RepoTrackSnapshot() // a lock-free reader caches the pre-merge view
		return originalWriter(p, data, perm)
	}
	t.Cleanup(func() { globalConfigWriteFile = originalWriter })
	require.NoError(t, cm.Global().Save())
	globalConfigWriteFile = originalWriter

	assert.NotEmpty(t, cm.RepoTrackSnapshot().RootCandidates(repoB))
}

// A daemon must not hang on a lock another process never releases.
func TestGlobalConfigSave_LockTimeoutReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	gc, err := LoadGlobal(path)
	require.NoError(t, err)
	held := flock.New(path + ".lock")
	locked, err := held.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = held.Unlock() })

	originalTimeout := globalConfigLockTimeout
	globalConfigLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { globalConfigLockTimeout = originalTimeout })

	gc.ActiveProject = "blocked"
	require.ErrorContains(t, gc.Save(), "locking global config")
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "nothing is written without the lock")
}

// TestGlobalConfigSaveHelperProcess is the other process of
// TestGlobalConfigSave_OtherProcessSaveAndCrashWithLockHeld.
func TestGlobalConfigSaveHelperProcess(t *testing.T) {
	path := os.Getenv("GORTEX_TEST_GLOBAL_CONFIG_HELPER")
	if path == "" {
		t.Skip("helper process only")
	}
	gc, err := LoadGlobal(path)
	require.NoError(t, err)
	gc.Daemon.HTTPAddr = "127.0.0.1:7411"
	require.NoError(t, gc.Save())
	// Take the lock and exit without releasing it, as a crash would.
	require.NoError(t, flock.New(path+".lock").Lock())
	os.Exit(0)
}

func TestGlobalConfigSave_OtherProcessSaveAndCrashWithLockHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	seed, err := LoadGlobal(path)
	require.NoError(t, err)
	seed.Daemon.MemoryLimit = "2GiB"
	require.NoError(t, seed.Save())
	a, err := LoadGlobal(path)
	require.NoError(t, err)

	cmd := exec.Command(os.Args[0], "-test.run=^TestGlobalConfigSaveHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_GLOBAL_CONFIG_HELPER="+path)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	a.ActiveProject = "work"
	require.NoError(t, a.Save(), "the OS releases a dead process's lock")
	reloaded, err := LoadGlobal(path)
	require.NoError(t, err)
	assert.Equal(t, "work", reloaded.ActiveProject)
	assert.Equal(t, "127.0.0.1:7411", reloaded.Daemon.HTTPAddr, "the other process's save survives")
	assert.Equal(t, "2GiB", reloaded.Daemon.MemoryLimit)
}
