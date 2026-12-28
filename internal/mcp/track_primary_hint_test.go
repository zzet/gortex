//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

// The MCP track response names the checkout that becomes a Git family's first
// tracked primary, with the same wording `gortex track` prints (#3466).
func TestTrackPrimaryCheckoutHint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	s, _ := newWorktreeMCPServer(t)

	main := filepath.Join(t.TempDir(), "family")
	gitInitWorktreeRepo(t, main)
	linked := filepath.Join(t.TempDir(), "family-linked")
	gitInit(t, main, "worktree", "add", "-q", "-b", "feature", linked)

	bare := filepath.Join(t.TempDir(), "bare.git")
	gitInit(t, t.TempDir(), "clone", "--bare", "-q", main, bare)
	bareLinked := filepath.Join(t.TempDir(), "bare-linked")
	gitInit(t, bare, "worktree", "add", "-q", "-b", "bare-feature", bareLinked)

	t.Run("ordinary repository stays quiet", func(t *testing.T) {
		require.Empty(t, s.primaryCheckoutHint(main, config.RepoEntry{}))
	})

	t.Run("linked worktree names the main checkout", func(t *testing.T) {
		hint := s.primaryCheckoutHint(linked, config.RepoEntry{})
		require.Contains(t, hint, pathkey.CanonicalExistingRoot(linked)+" will become this Git family's tracked primary checkout")
		require.Contains(t, hint, "main checkout: "+pathkey.CanonicalExistingRoot(main))
	})

	t.Run("linked worktree of a bare repository says the family is bare", func(t *testing.T) {
		hint := s.primaryCheckoutHint(bareLinked, config.RepoEntry{})
		require.Contains(t, hint, pathkey.CanonicalExistingRoot(bareLinked)+" will become this Git family's tracked primary checkout")
		require.Contains(t, hint, "its repository is bare, so there is no main checkout")
		require.NotContains(t, hint, "main checkout:")
	})

	t.Run("a separate graph stays quiet", func(t *testing.T) {
		require.Empty(t, s.primaryCheckoutHint(linked, config.RepoEntry{AsWorktree: true}))
	})
}
