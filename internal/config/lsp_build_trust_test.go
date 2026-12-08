package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLSPBuildTrustTrusts(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sub := filepath.Join(root, "pkg")
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	var none LSPBuildTrust
	assert.False(t, none.Trusts(root, "sourcekit-lsp", "swift"), "nothing is trusted by default")

	global := LSPBuildTrust{Global: []string{"swift"}}
	assert.True(t, global.Trusts(other, "sourcekit-lsp", "swift"))
	assert.False(t, global.Trusts(other, "zls", "zig"))
	assert.True(t, LSPBuildTrust{Global: []string{"ALL"}}.Trusts("", "zls"))

	project := LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: root}}}
	assert.True(t, project.Trusts(root, "zls"))
	assert.True(t, project.Trusts(sub, "zls"), "a project entry covers its subdirectories")
	assert.False(t, project.Trusts(other, "zls"))
	assert.False(t, project.Trusts(root+"-sibling", "zls"), "a name prefix is not a parent")

	narrow := LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: root, Servers: []string{"kotlin-language-server"}}}}
	assert.True(t, narrow.Trusts(root, "kotlin-language-server", "kotlin"))
	assert.False(t, narrow.Trusts(root, "sourcekit-lsp", "swift"))
}

func TestSetLSPBuildTrustRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("repos: []\n"), 0o600))
	gc, err := LoadGlobal(path)
	require.NoError(t, err)
	root := t.TempDir()

	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, root))
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, root), "setting it twice keeps one entry")
	require.NoError(t, gc.Save())
	gc, err = LoadGlobal(path)
	require.NoError(t, err)
	require.Len(t, gc.LSP.BuildTrust.Projects, 1)
	assert.Equal(t, LSPBuildTrustModeProject, gc.LSPBuildTrustMode(root))

	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeGlobal, root))
	assert.Equal(t, LSPBuildTrustModeGlobal, gc.LSPBuildTrustMode(t.TempDir()))
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeOff, root))
	assert.Equal(t, LSPBuildTrustModeOff, gc.LSPBuildTrustMode(root))
	assert.Empty(t, gc.LSP.BuildTrust.Projects)
	require.Error(t, gc.SetLSPBuildTrust("maybe", root))
	require.Error(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, ""))
}

// TestSetLSPBuildTrustLeavesExactlyTheModeAsked: after a change the setting
// for the path is what the user picked — "project" does not leave a global
// list trusting every other repository, and "off" does not leave a parent's
// entry trusting the path.
func TestSetLSPBuildTrustLeavesExactlyTheModeAsked(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	child := filepath.Join(parent, "app")
	require.NoError(t, os.MkdirAll(child, 0o755))
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	gc := &GlobalConfig{}

	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeGlobal, child))
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, child))
	assert.Equal(t, LSPBuildTrustModeProject, gc.LSPBuildTrustMode(child))
	assert.Equal(t, LSPBuildTrustModeOff, gc.LSPBuildTrustMode(other), "picking one project clears the global setting")

	gc = &GlobalConfig{}
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, parent))
	require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeOff, child))
	assert.Equal(t, LSPBuildTrustModeOff, gc.LSPBuildTrustMode(child), "a parent entry must not keep the path trusted")
}

// TestLSPBuildTrustModeNamesNarrowLists: a list of servers is reported as that
// list, not as every server.
func TestLSPBuildTrustModeNamesNarrowLists(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	gc := &GlobalConfig{LSP: GlobalLSPConfig{BuildTrust: LSPBuildTrust{Global: []string{"swift"}}}}
	assert.Equal(t, "global: swift", gc.LSPBuildTrustMode(root))
	gc = &GlobalConfig{LSP: GlobalLSPConfig{BuildTrust: LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: root, Servers: []string{"kotlin"}}}}}}
	assert.Equal(t, "project: kotlin", gc.LSPBuildTrustMode(root))
	gc = &GlobalConfig{LSP: GlobalLSPConfig{BuildTrust: LSPBuildTrust{Global: []string{"all"}}}}
	assert.Equal(t, LSPBuildTrustModeGlobal, gc.LSPBuildTrustMode(root))
}
