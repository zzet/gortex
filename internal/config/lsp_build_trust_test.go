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

// TestLSPBuildTrustFoldedRoots verifies folded root matching against the real
// filesystem: on a case-insensitive volume a differently-cased spelling of the
// same directory is trusted, on a case-sensitive volume it is not (even when a
// second directory exists at the folded spelling), and any stat error trusts
// nothing while exact matches keep working.
func TestLSPBuildTrustFoldedRoots(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	upperRoot := filepath.Join(base, "Code", "App")
	require.NoError(t, os.MkdirAll(upperRoot, 0o755))
	lowerRoot := filepath.Join(base, "code", "app")
	lowerSub := filepath.Join(lowerRoot, "pkg")
	lowerSibling := filepath.Join(base, "code", "app-sibling")

	upperInfo, err := os.Stat(upperRoot)
	require.NoError(t, err)
	lowerInfo, lowerErr := os.Stat(lowerRoot)
	caseInsensitiveFS := lowerErr == nil && os.SameFile(upperInfo, lowerInfo)

	project := LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: upperRoot}}}
	if caseInsensitiveFS {
		assert.True(t, project.Trusts(lowerRoot, "zls"), "other case spelling of the same directory is trusted on a case-insensitive volume")
		assert.True(t, project.Trusts(lowerSub, "zls"), "subdirectory under other case spelling is trusted when ancestor at root depth is the same directory")
		assert.False(t, project.Trusts(lowerSibling, "zls"), "component boundary is still enforced")

		gc := &GlobalConfig{}
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, upperRoot))
		assert.Equal(t, LSPBuildTrustModeProject, gc.LSPBuildTrustMode(lowerRoot))
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, lowerRoot))
		assert.Len(t, gc.LSP.BuildTrust.Projects, 1, "re-setting the same directory with different case replaces the entry")
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeOff, upperRoot))
		assert.Equal(t, LSPBuildTrustModeOff, gc.LSPBuildTrustMode(lowerRoot))
		assert.Empty(t, gc.LSP.BuildTrust.Projects)
	} else {
		assert.False(t, project.Trusts(lowerRoot, "zls"), "missing differently-cased path is not trusted on a case-sensitive volume")
		assert.False(t, project.Trusts(lowerSub, "zls"))

		require.NoError(t, os.MkdirAll(lowerRoot, 0o755))
		distinctInfo, err := os.Stat(lowerRoot)
		require.NoError(t, err)
		require.False(t, os.SameFile(upperInfo, distinctInfo))

		assert.False(t, project.Trusts(lowerRoot, "zls"), "distinct directory with differently-cased name must not be trusted on a case-sensitive volume")
		assert.False(t, project.Trusts(lowerSub, "zls"))

		gc := &GlobalConfig{}
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, upperRoot))
		assert.Equal(t, LSPBuildTrustModeOff, gc.LSPBuildTrustMode(lowerRoot))
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeProject, lowerRoot))
		assert.Len(t, gc.LSP.BuildTrust.Projects, 2, "distinct directories keep separate trust entries")
		require.NoError(t, gc.SetLSPBuildTrust(LSPBuildTrustModeOff, lowerRoot))
		assert.Equal(t, LSPBuildTrustModeProject, gc.LSPBuildTrustMode(upperRoot))
	}

	// Non-existent paths: exact matches continue to work, but folded matches
	// trust nothing when stat fails (even on case-insensitive volumes).
	missingUpper := filepath.Join(base, "Missing", "App")
	missingLower := filepath.Join(base, "missing", "app")
	missingProject := LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: missingUpper}}}
	assert.True(t, missingProject.Trusts(missingUpper, "zls"), "exact matches do not depend on stat")
	assert.True(t, missingProject.Trusts(filepath.Join(missingUpper, "pkg"), "zls"))
	assert.False(t, missingProject.Trusts(missingLower, "zls"), "stat error must trust nothing for folded spelling")
	assert.False(t, missingProject.Trusts(filepath.Join(missingLower, "pkg"), "zls"))

	// Unicode NFC/NFD spellings follow the same os.SameFile check.
	nfcRoot := filepath.Join(base, "caf\u00e9")
	nfdRoot := filepath.Join(base, "cafe\u0301")
	require.NoError(t, os.MkdirAll(nfcRoot, 0o755))
	nfcInfo, err := os.Stat(nfcRoot)
	require.NoError(t, err)
	nfdInfo, nfdErr := os.Stat(nfdRoot)
	unicodeFoldSame := nfdErr == nil && os.SameFile(nfcInfo, nfdInfo)

	unicodeProject := LSPBuildTrust{Projects: []LSPBuildTrustProject{{Root: nfcRoot}}}
	if unicodeFoldSame {
		assert.True(t, unicodeProject.Trusts(nfdRoot, "zls"))
		assert.True(t, unicodeProject.Trusts(filepath.Join(nfdRoot, "pkg"), "zls"))
	} else {
		assert.False(t, unicodeProject.Trusts(nfdRoot, "zls"))
		require.NoError(t, os.MkdirAll(nfdRoot, 0o755))
		assert.False(t, unicodeProject.Trusts(nfdRoot, "zls"), "distinct NFC and NFD directories must not share trust")
	}
}
