package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
}

// A forced track of a broad root persists an explicit per-root opt-in, so the
// next warmup (which never carries the transient force flag) loads it again
// instead of refusing it on every restart.
func TestTrackBroadRootForcePersistsOptIn(t *testing.T) {
	_, home := setFakeHome(t)
	parent := filepath.Dir(home)
	require.NoError(t, os.WriteFile(filepath.Join(parent, "a.go"), []byte("package a\n"), 0o644))

	_, mi, cm := newWorktreeTestIndexer(t)
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: parent})
	require.Error(t, err, "a home ancestor needs an explicit opt-in")
	require.Nil(t, cm.Global().FindRepoByPath(parent), "a refused track must not persist")

	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: parent, Force: true})
	require.NoError(t, err)
	entry := cm.Global().FindRepoByPath(parent)
	require.NotNil(t, entry)
	require.True(t, entry.AllowBroadRoot, "a forced broad root must persist allow_broad_root")

	// Warmup: a fresh indexer over the saved config, no force flag.
	require.NoError(t, cm.Global().Save())
	cm2, err := config.NewConfigManager(cm.Global().ConfigPath())
	require.NoError(t, err)
	reloaded := cm2.Global().FindRepoByPath(parent)
	require.NotNil(t, reloaded)
	require.True(t, reloaded.AllowBroadRoot, "allow_broad_root must round-trip through the config file")
	mi2 := NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm2, zap.NewNop())
	_, err = mi2.TrackRepoCtx(context.Background(), *reloaded)
	require.NoError(t, err, "warmup must honour the persisted opt-in")
}

// A forced re-track of a root that is already configured without the opt-in
// (for example one written by an older version) records it on that entry.
func TestTrackBroadRootForceUpgradesConfiguredEntry(t *testing.T) {
	_, home := setFakeHome(t)
	parent := filepath.Dir(home)
	_, mi, cm := newWorktreeTestIndexer(t, config.RepoEntry{Path: parent})
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: parent, Force: true})
	require.NoError(t, err)
	entry := cm.Global().FindRepoByPath(parent)
	require.NotNil(t, entry)
	require.True(t, entry.AllowBroadRoot)
	require.Len(t, cm.Global().Repos, 1, "the opt-in updates the existing entry, never appends one")
}

func TestIsGitWorkTreeRoot(t *testing.T) {
	requireGit(t)
	base := t.TempDir()

	repo := filepath.Join(base, "repo")
	gitInitRepo(t, repo)
	require.True(t, IsGitWorkTreeRoot(repo), "a fresh git init is a work-tree root")
	require.False(t, IsGitWorkTreeRoot(filepath.Join(repo, ".git")), "the git dir itself is not a work tree")
	sub := filepath.Join(repo, "pkg")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.False(t, IsGitWorkTreeRoot(sub), "a subdirectory of a work tree is not its root")

	writeFile(t, filepath.Join(repo, "lib.go"), "package lib\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	linked := filepath.Join(base, "linked")
	runGit(t, repo, "worktree", "add", "-q", "-b", "feature", linked)
	require.True(t, IsGitWorkTreeRoot(linked), "a linked worktree (.git file) is a work-tree root")

	// A .git file pointing at a real git dir by a relative path.
	pointer := filepath.Join(base, "pointer")
	require.NoError(t, os.MkdirAll(pointer, 0o755))
	rel, err := filepath.Rel(pointer, filepath.Join(repo, ".git"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pointer, ".git"), []byte("gitdir: "+rel+"\n"), 0o644))
	require.True(t, IsGitWorkTreeRoot(pointer))

	for name, setup := range map[string]func(dir string){
		"no marker": func(string) {},
		"empty .git dir": func(dir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		},
		"garbage .git file": func(dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("garbage\n"), 0o644))
		},
		".git file to a missing dir": func(dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nonexistent/x\n"), 0o644))
		},
		".git file to a non-git dir": func(dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+base+"\n"), 0o644))
		},
		"HEAD without objects and refs": func(dir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		},
		"garbage HEAD": func(dir string) {
			for _, d := range []string{"objects", "refs"} {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", d), 0o755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("hello\n"), 0o644))
		},
	} {
		dir := filepath.Join(t.TempDir(), "case")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		setup(dir)
		require.False(t, IsGitWorkTreeRoot(dir), name)
	}

	// A hand-built git dir with a detached 40-hex HEAD is accepted.
	detached := filepath.Join(t.TempDir(), "detached")
	for _, d := range []string{"objects", "refs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(detached, ".git", d), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(detached, ".git", "HEAD"),
		[]byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644))
	require.True(t, IsGitWorkTreeRoot(detached))
}

// Agent sessions get the strict root rule: every ancestor of home is refused,
// including one that is a real git work-tree root.
func TestAgentUnsafeRootReason(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	gitInitRepo(t, workspace)
	home := filepath.Join(workspace, ".home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	require.Empty(t, UnsafeIndexRootReason(workspace), "operator policy allows the git workspace")
	require.NotEmpty(t, AgentUnsafeRootReason(workspace), "agent policy refuses every home ancestor")
	require.NotEmpty(t, AgentUnsafeRootReason(home))
	require.NotEmpty(t, AgentUnsafeRootReason(base))
	require.Empty(t, AgentUnsafeRootReason(filepath.Join(home, "code")))
}

// Agent sessions may not track a hidden directory directly under home, or
// anything inside one, nor a system or tool tree — compared by identity, so a
// symlinked spelling is refused too. Ordinary directories, including ones
// under the OS temp dir, are not.
func TestAgentProtectedTreeReason(t *testing.T) {
	_, home := setFakeHome(t)
	for _, rel := range []string{".config", ".config/nvim", ".ssh", ".oh-my-zsh/custom", ".password-store"} {
		p := filepath.Join(home, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.NotEmpty(t, AgentProtectedTreeReason(p), "~/%s must be refused", rel)
	}
	for _, rel := range []string{"code/repo", "code/.hidden-inside-project", "work"} {
		p := filepath.Join(home, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.Empty(t, AgentProtectedTreeReason(p), "~/%s must be allowed", rel)
	}
	require.Empty(t, AgentProtectedTreeReason(t.TempDir()), "the OS temp dir is not a protected tree")

	link := filepath.Join(t.TempDir(), "keys")
	if err := os.Symlink(filepath.Join(home, ".ssh"), link); err == nil {
		require.NotEmpty(t, AgentProtectedTreeReason(link), "a symlink to ~/.ssh must be refused")
	}

	if runtime.GOOS != "windows" {
		for _, p := range []string{"/etc", "/usr/local", "/usr/bin", "/var/lib", "/opt/homebrew"} {
			if _, err := os.Stat(p); err != nil {
				continue
			}
			require.NotEmpty(t, AgentProtectedTreeReason(p), "%s must be refused", p)
		}
	}
	if runtime.GOOS == "darwin" {
		require.NotEmpty(t, AgentProtectedTreeReason("/private/etc"))
		require.NotEmpty(t, AgentProtectedTreeReason("/Library"))
		if _, err := os.Stat("/System/Volumes/Data/private/etc"); err == nil {
			require.NotEmpty(t, AgentProtectedTreeReason("/System/Volumes/Data/private/etc"), "data-volume spelling of /etc")
		}
	}
}

// The OS temp dir is exempt from the system-tree rule even when it lies under
// one (macOS's TMPDIR is under /var/folders), but a TMPDIR that is itself a
// system tree root must not unlock that tree.
func TestAgentProtectedTreeReasonTempDirExemption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX system trees")
	}
	if info, err := os.Stat("/var/tmp"); err != nil || !info.IsDir() {
		t.Skip("/var/tmp unavailable")
	}
	dir, err := os.MkdirTemp("/var/tmp", "gortex-agent-tree-*")
	if err != nil {
		t.Skipf("/var/tmp not writable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	elsewhere := t.TempDir()

	t.Setenv("TMPDIR", "/var/tmp")
	require.Empty(t, AgentProtectedTreeReason(dir), "a directory under the OS temp dir is not a system tree")
	t.Setenv("TMPDIR", "/var")
	require.NotEmpty(t, AgentProtectedTreeReason(dir), "a TMPDIR of /var must not exempt /var")
	t.Setenv("TMPDIR", elsewhere)
	require.NotEmpty(t, AgentProtectedTreeReason(dir), "outside the temp dir, /var/tmp is a system tree")
}
