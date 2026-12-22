//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// An agent session's track of a bare repository root is judged by the agent
// root policy before anything reads the repository: a refused path never has
// its worktrees listed, so the refusal carries none of their paths (#1746).
func TestTrackRepositoryBareRootConfinementRunsBeforeWorktreeListing(t *testing.T) {
	srv, mi := newWorktreeMCPServer(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// A bare-layout repository inside a hidden directory under home, with two
	// worktrees and none on HEAD's branch: mapping it would fail with a list
	// of the worktree paths.
	seed := filepath.Join(base, "seed")
	gitInitWorktreeRepo(t, seed)
	gitInit(t, seed, "branch", "feature")
	gitInit(t, seed, "branch", "other")
	repo := filepath.Join(home, ".hidden", "repo")
	gitInit(t, base, "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	for _, branch := range []string{"feature", "other"} {
		gitInit(t, repo, "worktree", "add", "-q", filepath.Join(repo, "wt-"+branch), branch)
	}

	cwd := filepath.Join(base, "work")
	gitInitWorktreeRepo(t, cwd)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": repo}
	res, err := srv.handleTrackRepository(WithSessionCWD(context.Background(), cwd), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "an agent session tracked a bare root under a hidden directory")
	text := extractTextFromContent(t, res.Content)
	require.False(t, strings.Contains(text, "wt-feature") || strings.Contains(text, "wt-other"),
		"the refusal listed the repository's worktrees, so they were read before the policy ran: %s", text)
	require.Empty(t, mi.AllMetadata())

	// The operator channel maps the same root; with no worktree on HEAD it is
	// refused with the list instead.
	res, err = srv.handleTrackRepository(WithOperatorRole(context.Background()), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, extractTextFromContent(t, res.Content), "wt-feature")
}
