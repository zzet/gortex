//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// TestTrackUntrackRepositoryDrivesTheCheckoutLifecycle proves the MCP
// surface goes through the shared lifecycle rather than its own copy of the
// sequence: a track records the checkout under the MCP intent source, and an
// untrack revokes it and takes the identity with it.
func TestTrackUntrackRepositoryDrivesTheCheckoutLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	ctx := context.Background()
	srv, mi, catalog, dir := newCatalogMCPServer(t)

	repo := filepath.Join(dir, "tracked-repo")
	gitInitWorktreeRepo(t, repo)

	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": repo})
	require.Equal(t, "tracked", status)
	require.NotNil(t, mi.GetMetadata(prefix))

	binding, ok, err := catalog.GetDedicatedGraph(ctx, indexer.GraphIDFor(prefix))
	require.NoError(t, err)
	require.True(t, ok, "the track recorded a dedicated-graph binding")
	require.NotEmpty(t, binding.OwnerCheckoutID)

	intents, err := catalog.ListTrackingIntents(ctx, binding.OwnerCheckoutID)
	require.NoError(t, err)
	require.Len(t, intents, 1)
	assert.Equal(t, store_sqlite.IntentSourceMCPTrack, intents[0].SourceKind,
		"the tool call is what is recorded as having asked")

	// The lone tracked repository owns its family's primary corpus, so the
	// untrack plan removes rows — which is previewed and not run.
	var payload struct {
		Status          string   `json:"status"`
		Plan            string   `json:"plan"`
		Prefix          string   `json:"prefix"`
		ConfirmRequired bool     `json:"confirm_required"`
		Revoked         []string `json:"revoked_intents"`
	}
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": repo}
	res, err := srv.handleUntrackRepository(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "untrack_repository failed: %+v", res.Content)
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &payload))
	assert.Equal(t, "preview", payload.Status)
	assert.Equal(t, "primary_closure", payload.Plan)
	assert.True(t, payload.ConfirmRequired)
	require.NotNil(t, mi.GetMetadata(prefix), "a preview writes nothing")

	req.Params.Arguments = map[string]any{"path": repo, "confirm": true}
	res, err = srv.handleUntrackRepository(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "untrack_repository failed: %+v", res.Content)
	payload.Status, payload.Plan = "", ""
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &payload))
	assert.Equal(t, "untracked", payload.Status)
	assert.Equal(t, prefix, payload.Prefix)
	assert.Equal(t, []string{string(store_sqlite.IntentSourceMCPTrack)}, payload.Revoked)

	assert.Nil(t, mi.GetMetadata(prefix), "the repo leaves the corpus")
	checkouts, err := catalog.ListCheckouts(ctx, binding.FamilyID)
	require.NoError(t, err)
	assert.Empty(t, checkouts, "the forget saga removed the identity")

	saved, err := config.LoadGlobal(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	for _, entry := range saved.Repos {
		assert.NotEqual(t, repo, entry.Path, "the untrack is persisted")
	}
	_, err = os.Stat(repo)
	require.NoError(t, err, "untracking never touches the working tree")
}

func TestTrackRepositoryRetriesConfigWriteFailure(t *testing.T) {
	srv, _, _, dir := newCatalogMCPServer(t)
	repo := filepath.Join(dir, "tracked-repo")
	gitInitWorktreeRepo(t, repo)
	configPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, os.Mkdir(configPath, 0o755))
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": repo}
	res, err := srv.handleTrackRepository(t.Context(), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, extractTextFromContent(t, res.Content), "global config")

	require.NoError(t, os.Remove(configPath))
	res, err = srv.handleTrackRepository(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "retry failed: %+v", res.Content)
	saved, err := config.LoadGlobal(configPath)
	require.NoError(t, err)
	require.NotNil(t, saved.FindRepoByPath(repo))
}
