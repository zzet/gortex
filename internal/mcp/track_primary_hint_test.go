//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

// The MCP track response names the checkout that becomes a Git family's first
// tracked primary, with the same wording `gortex track` prints (#3466).
func TestTrackPrimaryCheckoutHint(t *testing.T) {
	s, _ := newWorktreeMCPServer(t)
	linked := filepath.Join(t.TempDir(), "feature")
	require.NoError(t, os.MkdirAll(linked, 0o755))
	bare := filepath.Join(t.TempDir(), "bare")
	require.NoError(t, os.MkdirAll(bare, 0o755))

	t.Run("linked worktree names the main checkout", func(t *testing.T) {
		hint := s.primaryCheckoutHint(linked, config.RepoEntry{})
		require.Contains(t, hint, pathkey.CanonicalExistingRoot(linked)+" will become this Git family's tracked primary checkout")
		require.Contains(t, hint, "main checkout:")
	})

	t.Run("a checkout that is its own main checkout says the family is bare", func(t *testing.T) {
		hint := s.primaryCheckoutHint(bare, config.RepoEntry{})
		require.Contains(t, hint, "its repository is bare, so there is no main checkout")
		require.NotContains(t, hint, "main checkout:")
	})

	t.Run("a separate graph stays quiet", func(t *testing.T) {
		require.Empty(t, s.primaryCheckoutHint(linked, config.RepoEntry{AsWorktree: true}))
	})
}
