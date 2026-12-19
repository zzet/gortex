//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// The tracked-root set is the file-path confinement boundary for every tool,
// so an agent session may only extend it by a git repository root: never
// $HOME, an ancestor of it, or a non-repository directory such as a dotfile
// or config tree. The operator CLI keeps the wider policy.
func TestTrackRepositoryAgentSessionRootPolicy(t *testing.T) {
	srv, mi := newWorktreeMCPServer(t)

	base := t.TempDir()
	// A home ancestor that is itself a git work-tree root, so only the
	// home-ancestry rule can refuse it.
	users := filepath.Join(base, "users")
	gitInitWorktreeRepo(t, users)
	home := filepath.Join(users, "me")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dotfiles := filepath.Join(base, "dotconfig")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dotfiles, "settings.go"),
		[]byte("package settings\n"), 0o644))

	repo := filepath.Join(base, "repo")
	gitInitWorktreeRepo(t, repo)

	agent := WithSessionCWD(context.Background(), repo)
	track := func(ctx context.Context, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = args
		res, err := srv.handleTrackRepository(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, res)
		return res
	}

	t.Run("home ancestor refused", func(t *testing.T) {
		res := track(agent, map[string]any{"path": users})
		require.True(t, res.IsError, "an agent session tracked an ancestor of $HOME: %s",
			extractTextFromContent(t, res.Content))
		require.Contains(t, extractTextFromContent(t, res.Content), "home directory")
	})

	t.Run("non-git directory refused", func(t *testing.T) {
		res := track(agent, map[string]any{"path": dotfiles})
		text := extractTextFromContent(t, res.Content)
		require.True(t, res.IsError, "an agent session tracked a non-repository directory: %s", text)
		require.Contains(t, text, "git repository root")
		require.Contains(t, text, "gortex track")
	})

	t.Run("subdirectory of a repository refused", func(t *testing.T) {
		sub := filepath.Join(repo, "pkg")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		res := track(agent, map[string]any{"path": sub})
		require.True(t, res.IsError, "an agent session tracked a directory that is not a work-tree root: %s",
			extractTextFromContent(t, res.Content))
	})

	// A stray .git marker does not make a directory a work tree, and a hidden
	// directory under home is refused even when it is a real repository.
	t.Run("dot directories under home refused", func(t *testing.T) {
		emptyMarker := filepath.Join(home, ".config")
		require.NoError(t, os.MkdirAll(filepath.Join(emptyMarker, ".git"), 0o755))
		garbageMarker := filepath.Join(home, ".ssh")
		require.NoError(t, os.MkdirAll(garbageMarker, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(garbageMarker, ".git"), []byte("garbage\n"), 0o644))
		realRepo := filepath.Join(home, ".config", "nvim")
		gitInitWorktreeRepo(t, realRepo)
		for _, p := range []string{emptyMarker, garbageMarker, realRepo} {
			res := track(agent, map[string]any{"path": p})
			require.True(t, res.IsError, "an agent session tracked %s: %s", p, extractTextFromContent(t, res.Content))
		}
	})

	t.Run("stray git marker refused", func(t *testing.T) {
		stray := filepath.Join(base, "stray")
		require.NoError(t, os.MkdirAll(filepath.Join(stray, ".git"), 0o755))
		res := track(agent, map[string]any{"path": stray})
		require.True(t, res.IsError, "an agent session tracked a directory with an empty .git: %s",
			extractTextFromContent(t, res.Content))
	})

	t.Run("force refused", func(t *testing.T) {
		res := track(agent, map[string]any{"path": repo, "force": true})
		require.True(t, res.IsError, "an agent session used force: %s", extractTextFromContent(t, res.Content))
		require.Contains(t, extractTextFromContent(t, res.Content), "force is not available")
		// No cwd (HTTP without the header, a raw socket client with no
		// declared role) is an agent session too.
		res = track(context.Background(), map[string]any{"path": repo, "force": true})
		require.True(t, res.IsError, "a session without a cwd used force: %s", extractTextFromContent(t, res.Content))
		require.Contains(t, extractTextFromContent(t, res.Content), "force is not available")
		res = track(context.Background(), map[string]any{"path": dotfiles})
		require.True(t, res.IsError, "a session without a cwd tracked a non-repository directory")
	})

	require.Empty(t, mi.AllMetadata(), "no refused call may register a repository")

	t.Run("git repository root accepted", func(t *testing.T) {
		res := track(agent, map[string]any{"path": repo})
		require.False(t, res.IsError, "an agent session could not track a git repository root: %s",
			extractTextFromContent(t, res.Content))
		require.Len(t, mi.AllMetadata(), 1)
	})

	// A root the operator already tracks adds nothing to the boundary, so an
	// agent re-tracking it (the repair for a failed configured load) is not
	// refused for lacking .git. The operator channel has no git-root rule.
	t.Run("operator-tracked non-git root re-track allowed", func(t *testing.T) {
		res := track(WithOperatorRole(context.Background()), map[string]any{"path": dotfiles})
		require.False(t, res.IsError, "the operator channel must keep tracking non-git roots: %s",
			extractTextFromContent(t, res.Content))
		res = track(agent, map[string]any{"path": dotfiles})
		require.False(t, res.IsError, "re-tracking an already tracked root was refused: %s",
			extractTextFromContent(t, res.Content))
		require.Len(t, mi.AllMetadata(), 2)
	})

	t.Run("git repository under home accepted", func(t *testing.T) {
		project := filepath.Join(home, "code", "project")
		gitInitWorktreeRepo(t, project)
		res := track(agent, map[string]any{"path": project})
		require.False(t, res.IsError, "an agent session could not track a repository under home: %s",
			extractTextFromContent(t, res.Content))
	})
}

// A devcontainer or CI job often sets HOME inside the checked-out workspace.
// The operator can track that workspace without force because it is a real
// git work-tree root. An agent session can track it only when it is the
// session's own work tree — the directory the harness started it in.
func TestTrackRepositoryWorkspaceContainingHome(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := filepath.Join(t.TempDir(), "workspace")
	gitInitWorktreeRepo(t, workspace)
	home := filepath.Join(workspace, ".home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	other := filepath.Join(t.TempDir(), "other")
	gitInitWorktreeRepo(t, other)

	call := func(ctx context.Context) *mcplib.CallToolResult {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": workspace}
		res, err := srv.handleTrackRepository(ctx, req)
		require.NoError(t, err)
		return res
	}
	res := call(WithSessionCWD(context.Background(), other))
	require.True(t, res.IsError, "an agent session elsewhere tracked a workspace containing HOME: %s",
		extractTextFromContent(t, res.Content))
	sub := filepath.Join(workspace, "src")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	res = call(WithSessionCWD(context.Background(), sub))
	require.False(t, res.IsError, "an agent session could not track its own workspace: %s",
		extractTextFromContent(t, res.Content))
	res = call(WithOperatorRole(context.Background()))
	require.False(t, res.IsError, "the operator could not track a git workspace containing HOME: %s",
		extractTextFromContent(t, res.Content))
}

// The session's own work tree is exempt from the hidden-directory rule (an
// agent started inside ~/.config/nvim can track it), but never when it is
// the home directory itself.
func TestTrackRepositoryOwnWorkTreeExemption(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	home := filepath.Join(t.TempDir(), "me")
	gitInitWorktreeRepo(t, home) // a dotfiles repository at $HOME
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	nvim := filepath.Join(home, ".config", "nvim")
	gitInitWorktreeRepo(t, nvim)
	lua := filepath.Join(nvim, "lua")
	require.NoError(t, os.MkdirAll(lua, 0o755))
	project := filepath.Join(home, "code", "project")
	gitInitWorktreeRepo(t, project)

	track := func(cwd, path string) *mcplib.CallToolResult {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": path}
		res, err := srv.handleTrackRepository(WithSessionCWD(context.Background(), cwd), req)
		require.NoError(t, err)
		return res
	}
	res := track(project, nvim)
	require.True(t, res.IsError, "~/.config/nvim was tracked from a session elsewhere: %s", extractTextFromContent(t, res.Content))
	res = track(home, home)
	require.True(t, res.IsError, "$HOME was tracked from a session whose own work tree is $HOME: %s", extractTextFromContent(t, res.Content))
	res = track(lua, nvim)
	require.False(t, res.IsError, "an agent started inside ~/.config/nvim could not track it: %s", extractTextFromContent(t, res.Content))
}

// The guard roots are resolved at request time. A tracked root later replaced
// by a symlink to the home directory (or the filesystem root) must not turn
// the file-access boundary into that whole tree: such a resolved root is
// dropped, and an ordinary root is kept.
func TestGuardRepoRootsDropsRootResolvingToHome(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	base := t.TempDir()
	home := filepath.Join(base, "home", "me")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	kept := filepath.Join(base, "kept")
	gitInitWorktreeRepo(t, kept)
	swapped := filepath.Join(base, "swapped")
	gitInitWorktreeRepo(t, swapped)
	for _, p := range []string{kept, swapped} {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": p}
		res, err := srv.handleTrackRepository(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s", extractTextFromContent(t, res.Content))
	}

	require.NoError(t, os.Rename(swapped, swapped+".moved"))
	if err := os.Symlink(home, swapped); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	realHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	realKept, err := filepath.EvalSymlinks(kept)
	require.NoError(t, err)
	roots := srv.guardRepoRoots(context.Background())
	require.Contains(t, roots, realKept, "an ordinary tracked root stays in the boundary")
	for _, r := range roots {
		require.NotEqual(t, realHome, r, "a root resolving to $HOME must be dropped from the boundary: %v", roots)
		require.NotEqual(t, string(filepath.Separator), r, "a root resolving to / must be dropped: %v", roots)
	}
}

// When the only tracked root is the one swapped for a link to $HOME, the
// boundary stays enforced: dropping it must not leave "no known roots", which
// would mean nothing is enforced at all.
func TestGuardRepoRootsSwappedOnlyRootStillEnforced(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	base := t.TempDir()
	home := filepath.Join(base, "home", "me")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	secret := filepath.Join(home, ".gitconfig")
	require.NoError(t, os.WriteFile(secret, []byte("[core]\n"), 0o600))

	swapped := filepath.Join(base, "swapped")
	gitInitWorktreeRepo(t, swapped)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": swapped}
	res, err := srv.handleTrackRepository(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s", extractTextFromContent(t, res.Content))

	require.NoError(t, os.Rename(swapped, swapped+".moved"))
	if err := os.Symlink(home, swapped); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	realSecret, err := filepath.EvalSymlinks(secret)
	require.NoError(t, err)
	err = srv.guardResolvedPathWithinRepo(context.Background(), filepath.Join(swapped, ".gitconfig"), realSecret)
	require.ErrorIs(t, err, errPathEscape, "a file under $HOME reached through a swapped root must be refused")
}

// A root the operator deliberately tracked at $HOME (gortex track --force) is
// spelled that way, not reached through a swapped link, and stays in the
// boundary.
func TestGuardRepoRootsKeepsDeliberateBroadRoot(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	home := filepath.Join(t.TempDir(), "me")
	require.NoError(t, os.MkdirAll(home, 0o755))
	realHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	t.Setenv("HOME", realHome)
	t.Setenv("USERPROFILE", realHome)
	require.NoError(t, os.WriteFile(filepath.Join(realHome, "notes.go"), []byte("package notes\n"), 0o644))

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": realHome, "force": true}
	res, err := srv.handleTrackRepository(WithOperatorRole(context.Background()), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s", extractTextFromContent(t, res.Content))
	require.Contains(t, srv.guardRepoRoots(context.Background()), realHome)
}

// The same holds when home is reached through a symlink (Fedora Silverblue
// /home -> /var/home, an automount, a relocated home): the configured spelling
// differs from the resolved one, but the operator opted in, so the root stays
// and files inside it are served.
func TestGuardRepoRootsKeepsDeliberateBroadRootBehindSymlink(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	base := t.TempDir()
	realHome := filepath.Join(base, "var", "home", "u")
	require.NoError(t, os.MkdirAll(realHome, 0o755))
	if err := os.Symlink(filepath.Join(base, "var", "home"), filepath.Join(base, "home")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	home := filepath.Join(base, "home", "u")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	notes := filepath.Join(realHome, "notes.go")
	require.NoError(t, os.WriteFile(notes, []byte("package notes\n"), 0o644))

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": home, "force": true}
	res, err := srv.handleTrackRepository(WithOperatorRole(context.Background()), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s", extractTextFromContent(t, res.Content))

	resolvedHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	require.Contains(t, srv.guardRepoRoots(context.Background()), resolvedHome,
		"a force-tracked home behind a symlink must stay in the boundary")
	resolvedNotes, err := filepath.EvalSymlinks(notes)
	require.NoError(t, err)
	require.NoError(t, srv.guardResolvedPathWithinRepo(context.Background(), filepath.Join(home, "notes.go"), resolvedNotes))
}
