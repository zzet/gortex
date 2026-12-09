package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSetLSPBuildTrustReportNamesRemovedParents: turning a path off reports
// the covering parent entry it had to remove.
func TestSetLSPBuildTrustReportNamesRemovedParents(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	gc := &GlobalConfig{}
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, parent))
	removed, err := gc.SetLSPBuildTrustReport(LSPBuildTrustModeOff, filepath.Join(parent, "app"))
	require.NoError(t, err)
	assert.Equal(t, []string{parent}, removed)
	removed, err = gc.SetLSPBuildTrustReport(LSPBuildTrustModeProject, parent)
	require.NoError(t, err)
	assert.Empty(t, removed, "a replaced entry is not reported as removed")
}
