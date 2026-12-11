package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue #1769: two repos moved into a shared workspace lost most of their
// files from file and symbol lookup while index health said health_score 100
// and index_complete true. Their nodes still carried the old workspace stamp;
// every count was intact, so nothing in health could see it. Health must name
// such a repo until its re-stamp lands, and go back to its clean values after.
func TestIndexHealthReportsWorkspaceRestamp(t *testing.T) {
	root := writeRepo(t, map[string]string{
		"api/items.go": "package api\n\nfunc RenameItem() {}\n",
		"api/users.go": "package api\n\nfunc RenameUser() {}\n",
	})
	srv := healthServerWithIndexedRepos(t, map[string]string{"alpha": root})

	clean := srv.buildIndexHealthPayload()
	require.NotNil(t, clean)
	require.NotContains(t, clean, "workspace_stamps", "a freshly tracked repo is stamped with its grant")

	// `gortex workspace set <repo> shared` writes the repo's .gortex.yaml, and
	// the daemon loads it (the first step of a reload) but has not started the
	// re-stamp yet.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte("workspace: shared\nproject: shared\n"), 0o644))
	srv.configManager.LoadWorkspaceConfig("alpha", root)

	stale := srv.buildIndexHealthPayload()
	require.NotNil(t, stale)
	rows, ok := stale["workspace_stamps"].([]map[string]any)
	require.True(t, ok, "health must list the repo whose stamps are out of date: %v", stale["workspace_stamps"])
	require.Len(t, rows, 1)
	assert.Equal(t, "alpha", rows[0]["repo"])
	assert.Equal(t, "pending", rows[0]["state"])
	assert.Equal(t, "shared", rows[0]["workspace"])
	assert.Equal(t, false, stale["index_complete"])
	score, _ := stale["health_score"].(float64)
	assert.Less(t, score, 100.0, "health_score must not read 100 while lookups miss the repo's files")
	rec, _ := stale["recommendation"].(string)
	assert.Contains(t, rec, "alpha")
	assert.Contains(t, rec, "gortex daemon reload")

	// `gortex daemon reload` starts the re-stamp, which runs in the background.
	srv.multiIndexer.RefreshRepoConfigs()
	deadline := time.Now().Add(30 * time.Second)
	for len(srv.multiIndexer.WorkspaceStamps()) != 0 {
		require.False(t, time.Now().After(deadline), "the re-stamp did not finish")
		time.Sleep(20 * time.Millisecond)
	}

	after := srv.buildIndexHealthPayload()
	require.NotNil(t, after)
	assert.NotContains(t, after, "workspace_stamps")
	assert.Equal(t, clean["index_complete"], after["index_complete"])
	assert.Equal(t, clean["health_score"], after["health_score"])
}
