package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestContractsIgnoreLoadsFromRepoConfig: contracts.ignore is read from a
// repository's .gortex.yaml by the workspace parser and is a known key.
func TestContractsIgnoreLoadsFromRepoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("contracts:\n  ignore:\n    - \"http::GET::/v1/orders\"\n    - \"env::OPTIONAL_*\"\n"), 0o644))
	assert.Empty(t, UnknownWorkspaceKeys(path))
	cfg, err := ParseWorkspaceFile(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"http::GET::/v1/orders", "env::OPTIONAL_*"}, cfg.Contracts.Ignore)
	assert.Empty(t, Default().Contracts.Ignore)
}
