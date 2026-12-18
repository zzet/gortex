//go:build !gortex_indexer_sharded || gortex_indexer_shard2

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
		for _, p := range []string{"/etc", "/usr/local/bin", "/usr/bin", "/var/lib", "/opt/homebrew"} {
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
// system tree root, or above one, must not unlock that tree. Paths need not
// exist: the lexical arm decides them.
func TestAgentProtectedTreeReasonTempDirExemption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX system trees")
	}
	setFakeHome(t)
	for _, c := range []struct {
		tmp, path string
		refused   bool
	}{
		{"/var/lib/gortex-tmp", "/var/lib/gortex-tmp/job/repo", false},
		{"/var/lib/gortex-tmp", "/var/lib/other/repo", true},
		{"/var/lib", "/var/lib/x/repo", true},
		{"/var", "/var/lib/x/repo", true},
		{"/", "/etc/x", true},
	} {
		t.Setenv("TMPDIR", c.tmp)
		if got := AgentProtectedTreeReason(c.path); (got != "") != c.refused {
			t.Errorf("TMPDIR=%s %s: refused=%v (%q), want %v", c.tmp, c.path, got != "", got, c.refused)
		}
	}
}

// Ordinary layouts must stay trackable from an agent session: a home that
// lives under a system-looking prefix (root in a container, Fedora Silverblue
// /var/home), and the usual server and container project roots. Paths need
// not exist: the lexical arm decides them.
func TestAgentProtectedTreeReasonLayouts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX layouts")
	}
	elsewhere := t.TempDir()
	cases := []struct {
		home, path string
		refused    bool
	}{
		{"/root", "/root/project", false},
		{"/var/home/u", "/var/home/u/code/x", false},
		{elsewhere, "/usr/src/app", false},
		{elsewhere, "/usr/local/src/x", false},
		{elsewhere, "/var/www/html", false},
		{elsewhere, "/opt/myapp", false},
		{"/var/home/u", "/var/home/u/.ssh", true},
		{"/root", "/root/.config/nvim", true},
		{elsewhere, "/etc", true},
		{elsewhere, "/etc/nginx", true},
		{elsewhere, "/var/lib/x", true},
		{elsewhere, "/opt/homebrew", true},
		{elsewhere, "/usr/bin", true},
		{elsewhere, "/usr/local/bin", true},
		{elsewhere, "/home/linuxbrew/.linuxbrew", true},
		{elsewhere, "/home/linuxbrew/.linuxbrew/bin", true},
		{"/home/u", "/home/u/code/x", false},
		// A home at the filesystem root does not turn every path into a
		// home path.
		{"/", "/etc", true},
	}
	for _, c := range cases {
		t.Setenv("HOME", c.home)
		t.Setenv("TMPDIR", elsewhere)
		pinAccountHome(t, c.home)
		got := AgentProtectedTreeReason(c.path)
		if (got != "") != c.refused {
			t.Errorf("HOME=%s %s: refused=%v (%q), want refused=%v", c.home, c.path, got != "", got, c.refused)
		}
	}
}

// The temp-dir exemption is decided on the resolved path: a symlink in the
// temp dir that points at a system tree is that system tree.
func TestAgentProtectedTreeReasonTempSymlinkToSystemTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX system trees")
	}
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	setFakeHome(t)
	for _, target := range []string{"/etc", "/opt/homebrew"} {
		if _, err := os.Stat(target); err != nil {
			continue
		}
		link := filepath.Join(base, filepath.Base(target))
		require.NoError(t, os.Symlink(target, link))
		require.NotEmpty(t, AgentProtectedTreeReason(link), "temp-dir symlink to %s must be refused", target)
	}
}

// Agent tools keep linked worktrees of the user's repositories under hidden
// directories in home (~/.cursor/worktrees, ~/.codex/worktrees, ...). Such a
// worktree is allowed when it is a registered linked worktree of a repository
// that is not itself in a protected tree; a linked worktree of a repository
// inside a hidden directory is not.
func TestAgentProtectedTreeReasonToolWorktrees(t *testing.T) {
	requireGit(t)
	_, home := setFakeHome(t)
	repo := filepath.Join(home, "code", "repo")
	gitInitRepo(t, repo)
	writeFile(t, filepath.Join(repo, "lib.go"), "package lib\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	toolWorktree := filepath.Join(home, ".cursor", "worktrees", "repo", "abc1")
	require.NoError(t, os.MkdirAll(filepath.Dir(toolWorktree), 0o755))
	runGit(t, repo, "worktree", "add", "-q", "-b", "agent-abc1", toolWorktree)
	require.Empty(t, AgentProtectedTreeReason(toolWorktree), "a tool worktree of an ordinary repository is allowed")
	require.NotEmpty(t, AgentProtectedTreeReason(filepath.Dir(toolWorktree)), "the tool's directory itself stays refused")
	require.NotEmpty(t, AgentProtectedTreeReason(filepath.Join(toolWorktree, "sub")), "only the worktree root is allowed")

	hidden := filepath.Join(home, ".config", "nvim")
	gitInitRepo(t, hidden)
	writeFile(t, filepath.Join(hidden, "init.lua"), "-- x\n")
	runGit(t, hidden, "add", ".")
	runGit(t, hidden, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	hiddenWorktree := filepath.Join(home, ".codex", "worktrees", "nvim-1")
	require.NoError(t, os.MkdirAll(filepath.Dir(hiddenWorktree), 0o755))
	runGit(t, hidden, "worktree", "add", "-q", "-b", "agent-1", hiddenWorktree)
	require.NotEmpty(t, AgentProtectedTreeReason(hiddenWorktree), "a worktree of a repository in a hidden directory stays refused")

	// A forged .git file in a hidden directory naming the ordinary repo's
	// admin dir does not match the admin dir's back-pointer.
	forged := filepath.Join(home, ".ssh")
	require.NoError(t, os.MkdirAll(forged, 0o755))
	admin, err := filepath.Glob(filepath.Join(repo, ".git", "worktrees", "*"))
	require.NoError(t, err)
	require.NotEmpty(t, admin)
	require.NoError(t, os.WriteFile(filepath.Join(forged, ".git"), []byte("gitdir: "+admin[0]+"\n"), 0o644))
	require.NotEmpty(t, AgentProtectedTreeReason(forged), "a forged worktree pointer is not a registered worktree")
}
