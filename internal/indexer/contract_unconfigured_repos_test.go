package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// Ordinary indexing uses the same workspace boundary as split analysis.
// On main, the unique foreign SharedReply supplies the shape for /shared.
func TestContractBareResponseDoesNotResolveAcrossUnconfiguredRepos(t *testing.T) {
	types := config.RepoEntry{Path: t.TempDir(), Name: "shared-types"}
	api := config.RepoEntry{Path: t.TempDir(), Name: "api"}
	require.NoError(t, os.WriteFile(filepath.Join(types.Path, "reply.go"), []byte(`package shared
type SharedReply struct { ID string }
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(api.Path, "routes.go"), []byte(`package api
import (
	"net/http"
	. "example.test/shared"
)
type LocalReply struct { Name string }
func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /shared", shared)
	mux.HandleFunc("GET /local", local)
}
func shared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func local(w http.ResponseWriter, r *http.Request) { response := LocalReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`), 0o600))

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	global := &config.GlobalConfig{Repos: []config.RepoEntry{types, api}}
	global.SetConfigPath(cfgPath)
	require.NoError(t, global.Save())
	manager, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	store := graph.New()
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

	// Track the shared type first so both builds see exactly one foreign
	// candidate when the API is indexed. No repo declares a workspace.
	_, err = mi.TrackRepo(types)
	require.NoError(t, err)
	foreign := store.GetNode("shared-types/reply.go::SharedReply")
	require.NotNil(t, foreign)
	require.Equal(t, "shared-types", foreign.WorkspaceID)
	_, err = mi.TrackRepo(api)
	require.NoError(t, err)

	response := func(path string) map[string]any {
		t.Helper()
		node := store.GetNode("http::GET::/" + path)
		require.NotNil(t, node, path)
		require.Equal(t, "api", node.WorkspaceID)
		require.Equal(t, "api/routes.go::"+path, node.Meta["symbol_id"])
		meta, ok := node.Meta["contract_meta"].(map[string]any)
		require.True(t, ok)
		return meta
	}
	local := response("local")
	require.Equal(t, "api/routes.go::LocalReply", local["response_type"], "own-repo type still resolves")
	require.NotEmpty(t, local["response_shape"], "own-repo shape still resolves")
	shared := response("shared")
	require.Equal(t, "SharedReply", shared["response_type"], "another default workspace does not supply the body type")
	require.NotContains(t, shared, "response_shape")
}
