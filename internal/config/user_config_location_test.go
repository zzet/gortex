package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUserConfigInsideRoot pins which config locations count as inside a
// repository: directly, through a symbolic link, under another spelling of
// the same directory, or under the working directory — but not under the
// account's home directory or its ancestors.
func TestUserConfigInsideRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "home", ".gortex")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".cfg", "gortex"), 0o755))
	require.NoError(t, os.MkdirAll(outside, 0o755))
	inRepo := filepath.Join(repo, ".cfg", "gortex", "config.yaml")
	require.NoError(t, os.WriteFile(inRepo, []byte("mcp:\n  allow_embedded: true\n"), 0o600))

	prevHome := AccountHomeDir
	AccountHomeDir = func() string { return filepath.Join(base, "home") }
	t.Cleanup(func() { AccountHomeDir = prevHome })

	assert.Equal(t, repo, UserConfigInsideRoot(inRepo, repo), "directly under the root")
	assert.Empty(t, UserConfigInsideRoot(filepath.Join(outside, "config.yaml"), repo), "outside the root")
	assert.Empty(t, UserConfigInsideRoot(inRepo, filepath.Join(base, "other")), "under another directory")

	link := filepath.Join(base, "xdg")
	if err := os.Symlink(filepath.Join(repo, ".cfg"), link); err != nil {
		t.Logf("symbolic links unavailable: %v", err)
	} else {
		assert.Equal(t, repo, UserConfigInsideRoot(filepath.Join(link, "gortex", "config.yaml"), repo),
			"reached through a symbolic link")
	}

	if upper := strings.ToUpper(repo); upper != repo {
		if fi, err := os.Stat(upper); err == nil {
			if di, err := os.Stat(repo); err == nil && os.SameFile(fi, di) {
				assert.Equal(t, upper, UserConfigInsideRoot(inRepo, upper),
					"the same directory spelled in another case")
			}
		}
	}

	t.Chdir(repo)
	assert.NotEmpty(t, UserConfigInsideRoot(inRepo), "under the working directory")

	t.Chdir(base)
	assert.Empty(t, UserConfigInsideRoot(filepath.Join(outside, "config.yaml")),
		"the working directory is an ancestor of the home directory")
}

// TestUserConfigInsideServedRootIgnoresHome: the home directory exemption
// covers only the working directory. A served or tracked root that contains
// the config counts even when it is, or lies under, what the account lookup
// reports as home — which, without an account database entry, comes from
// $HOME.
func TestUserConfigInsideServedRootIgnoresHome(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	inRepo := filepath.Join(repo, ".gortex", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(inRepo), 0o755))
	require.NoError(t, os.WriteFile(inRepo, []byte("mcp:\n  allow_embedded: true\n"), 0o600))

	prevHome := AccountHomeDir
	AccountHomeDir = func() string { return repo }
	t.Cleanup(func() { AccountHomeDir = prevHome })

	assert.Equal(t, repo, UserConfigInsideRoot(inRepo, repo), "a served root that is home")
	assert.Equal(t, filepath.Dir(repo), UserConfigInsideRoot(inRepo, filepath.Dir(repo)), "a served root above home")

	t.Chdir(repo)
	assert.Empty(t, UserConfigInsideRoot(inRepo), "the working directory at home is not counted")
	assert.Equal(t, repo, UserConfigInsideRoot(inRepo, repo), "the served root still is")
}
