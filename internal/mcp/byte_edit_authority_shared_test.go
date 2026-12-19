package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitstate"
)

func byteEditFixtureHeadProof(t *testing.T, f *realCheckoutMutationFixture, forceUnavailable bool) bool {
	t.Helper()
	if forceUnavailable {
		// Git keeps its configured files ref store; only the optional stat proof
		// declines this unsupported layout.
		require.NoError(t, os.Mkdir(filepath.Join(f.primary, ".git", "reftable"), 0o755))
	}
	sampler, err := gitstate.NewDirtySampler(f.worktree, "", "")
	require.NoError(t, err)
	usable := sampler.CaptureHeadEvidence().Usable()
	if forceUnavailable {
		require.False(t, usable)
	}
	return usable
}
