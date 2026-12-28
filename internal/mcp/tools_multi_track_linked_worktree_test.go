//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// linkedWorktreeFixture tracks a canonical checkout plus an unrelated
// placeholder repo, and adds a linked worktree of the canonical checkout
// that is not tracked yet.
func linkedWorktreeFixture(t *testing.T) (srv *Server, canon, wt string, tracked int) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	canon = filepath.Join(t.TempDir(), "oas-orm")
	gitInitWorktreeRepo(t, canon)
	placeholder := filepath.Join(t.TempDir(), "placeholder")
	require.NoError(t, os.MkdirAll(placeholder, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(placeholder, "p.go"),
		[]byte("package p\n\nfunc P() {}\n"), 0o644))
	srv, mi := newWorktreeMCPServer(t,
		config.RepoEntry{Path: canon},
		config.RepoEntry{Path: placeholder},
	)
	wt = filepath.Join(t.TempDir(), "oas-orm-feature")
	gitInit(t, canon, "worktree", "add", "-q", "-b", "feature/login", wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "feature.go"),
		[]byte("package lib\n\nfunc Feature() {}\n"), 0o644))
	return srv, canon, wt, len(mi.AllMetadata())
}

func callTrackRepository(t *testing.T, srv *Server, ctx context.Context, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = args
	res, err := srv.handleTrackRepository(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// A linked worktree of a tracked family is served automatically over that
// family, so track_repository refuses to build a dedicated graph for it unless
// as_worktree is passed, the same rule `gortex track` applies (#935). Agent
// sessions and the operator channel follow the same rule.
func TestTrackRepositoryRefusesLinkedWorktreeOfTrackedFamily(t *testing.T) {
	for name, ctx := range map[string]func(wt string) context.Context{
		"agent session": func(wt string) context.Context {
			return WithSessionCWD(context.Background(), wt)
		},
		"operator": func(string) context.Context {
			return WithOperatorRole(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, wt, before := linkedWorktreeFixture(t)
			res := callTrackRepository(t, srv, ctx(wt), map[string]any{"path": wt})
			require.True(t, res.IsError, "a linked worktree of a tracked family was tracked without as_worktree")
			text := extractTextFromContent(t, res.Content)
			require.Contains(t, text, "is a linked worktree of")
			require.Contains(t, text, "served automatically over that checkout")
			require.Contains(t, text, "as_worktree")
			require.Len(t, srv.multiIndexer.AllMetadata(), before, "the refused track still registered a corpus")
			for _, repo := range srv.multiIndexer.ConfiguredRepoRoots() {
				require.NotContains(t, repo, "oas-orm-feature", "the refused track was persisted to the config")
			}
		})
	}
}

// as_worktree is the explicit request for a separate graph and still works.
func TestTrackRepositoryLinkedWorktreeWithAsWorktree(t *testing.T) {
	srv, _, wt, before := linkedWorktreeFixture(t)
	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": wt, "as_worktree": true})
	require.Equal(t, "tracked", status)
	require.Equal(t, "oas-orm-feature@feature-login", prefix)
	require.Len(t, srv.multiIndexer.AllMetadata(), before+1)
}

// The guard covers only a linked worktree whose family is already tracked: the
// main checkout of a family, a linked worktree whose family is not tracked,
// and an unrelated repository are tracked as before.
func TestTrackRepositoryLinkedWorktreeGuardScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}

	t.Run("main checkout of a family whose linked worktree is tracked", func(t *testing.T) {
		main := filepath.Join(t.TempDir(), "family")
		gitInitWorktreeRepo(t, main)
		linked := filepath.Join(t.TempDir(), "family-linked")
		gitInit(t, main, "worktree", "add", "-q", "-b", "linked", linked)
		srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: linked, AsWorktree: true})
		res := callTrackRepository(t, srv, context.Background(), map[string]any{"path": main})
		require.False(t, res.IsError, "the main checkout was refused: %s", extractTextFromContent(t, res.Content))
	})

	t.Run("linked worktree of an untracked family", func(t *testing.T) {
		main := filepath.Join(t.TempDir(), "solo")
		gitInitWorktreeRepo(t, main)
		linked := filepath.Join(t.TempDir(), "solo-linked")
		gitInit(t, main, "worktree", "add", "-q", "-b", "linked", linked)
		srv, _ := newWorktreeMCPServer(t)
		res := callTrackRepository(t, srv, context.Background(), map[string]any{"path": linked})
		require.False(t, res.IsError, "a worktree of an untracked family was refused: %s", extractTextFromContent(t, res.Content))
	})

	t.Run("unrelated repository", func(t *testing.T) {
		srv, _, _, _ := linkedWorktreeFixture(t)
		other := filepath.Join(t.TempDir(), "other")
		gitInitWorktreeRepo(t, other)
		res := callTrackRepository(t, srv, context.Background(), map[string]any{"path": other})
		require.False(t, res.IsError, "an unrelated repository was refused: %s", extractTextFromContent(t, res.Content))
	})
}

// A worktree that was tracked with as_worktree is itself tracked, so a later
// track of it without the flag creates no new graph and is not refused: it
// answers as a re-track did before the guard.
func TestTrackRepositoryRetracksATrackedLinkedWorktree(t *testing.T) {
	srv, _, wt, before := linkedWorktreeFixture(t)
	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": wt, "as_worktree": true})
	require.Equal(t, "tracked", status)
	require.Len(t, srv.multiIndexer.AllMetadata(), before+1)

	require.NotEmpty(t, prefix)

	res := callTrackRepository(t, srv, context.Background(), map[string]any{"path": wt})
	require.False(t, res.IsError, "a re-track of a tracked worktree was refused: %s", extractTextFromContent(t, res.Content))
	require.Equal(t, "repository already tracked", extractTextFromContent(t, res.Content))
	require.Len(t, srv.multiIndexer.AllMetadata(), before+1, "a re-track registered another corpus")
}

// When the checkout's view can be explained, the refusal ends with the same
// explain-view line `gortex track` prints.
func TestTrackRepositoryRefusalShowsTheView(t *testing.T) {
	f := newCheckoutAdminFixture(t)
	res := callTrackRepository(t, f.srv, context.Background(), map[string]any{"path": f.worktree})
	require.True(t, res.IsError, "a linked worktree of a tracked family was tracked without as_worktree")
	text := extractTextFromContent(t, res.Content)
	require.Contains(t, text, "is a linked worktree of")
	require.Contains(t, text, "\nexplain-view: checkout_state=")
	require.Contains(t, text, "effective_mode=automatic")
}

// A family represented only by a configured root that has not been loaded yet
// still counts: a linked worktree of it is refused like one of a loaded root.
func TestTrackRepositoryRefusesLinkedWorktreeOfConfiguredUnloadedFamily(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	canon := filepath.Join(t.TempDir(), "pending")
	gitInitWorktreeRepo(t, canon)
	wt := filepath.Join(t.TempDir(), "pending-feature")
	gitInit(t, canon, "worktree", "add", "-q", "-b", "feature", wt)
	srv, mi := newWorktreeMCPServer(t)

	// Declare the canonical checkout in the config without loading it.
	gc := srv.configManager.Global()
	gc.Repos = append(gc.Repos, config.RepoEntry{Path: canon})
	require.NoError(t, gc.Save())
	require.NoError(t, srv.configManager.Reload())
	require.Contains(t, mi.ConfiguredRepoRoots(), canon)
	require.Empty(t, mi.AllMetadata(), "the configured root was loaded")

	res := callTrackRepository(t, srv, context.Background(), map[string]any{"path": wt})
	require.True(t, res.IsError, "a linked worktree of a configured family was tracked without as_worktree")
	require.Contains(t, extractTextFromContent(t, res.Content), "is a linked worktree of")
	require.Empty(t, mi.AllMetadata(), "the refused track still registered a corpus")
}
