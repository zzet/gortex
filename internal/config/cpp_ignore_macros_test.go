package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCppIgnoreMacrosDecodesFromRepoConfig(t *testing.T) {
	assert.Empty(t, Default().Index.CppIgnoreMacros)

	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	repoDir := t.TempDir()
	wsContent := "index:\n  cpp_ignore_macros: [MYLIB_VISIBLE, \"*_DEPRECATED\"]\n"
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0o600))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	cfg := cm.GetRepoConfig("my-repo")
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"MYLIB_VISIBLE", "*_DEPRECATED"}, cfg.Index.CppIgnoreMacros)
}

// The index configuration is serialized into stored identities; an unset
// list must leave that serialization as it was before the key existed.
func TestCppIgnoreMacrosUnsetKeepsSerializedIndexConfig(t *testing.T) {
	raw, err := json.Marshal(Default().Index)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "CppIgnoreMacros")

	cfg := Default().Index
	cfg.CppIgnoreMacros = []string{"MYLIB_VISIBLE"}
	raw, err = json.Marshal(cfg)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"CppIgnoreMacros":["MYLIB_VISIBLE"]`)
}
