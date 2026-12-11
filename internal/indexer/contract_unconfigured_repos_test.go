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

func TestContractBareResponseResolvesAcrossUnconfiguredRepos(t *testing.T) {
	types := config.RepoEntry{Path: t.TempDir(), Name: "shared-types"}
	api := config.RepoEntry{Path: t.TempDir(), Name: "api"}
	require.NoError(t, os.WriteFile(filepath.Join(types.Path, "reply.go"), []byte(`package shared
import "net/http"
type SharedReply struct { ID string }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /type-owner", owner) }
func owner(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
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
	// candidate when the API is indexed. Its own route also snapshots the
	// type shape; ordinary indexing reads source only from its own repo.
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
	require.Equal(t, "shared-types/reply.go::SharedReply", shared["response_type"])
	require.NotEmpty(t, shared["response_shape"])
	require.Equal(t, [][]string{{"api", "shared-types"}}, mi.RepoWorkspaceGroups([]string{"shared-types", "api"}))

	// A configured slug can equal its repo prefix. It still isolates both
	// directions without changing the session slugs of the default repos.
	configured := config.RepoEntry{Path: t.TempDir(), Name: "isolated", Workspace: "isolated"}
	require.NoError(t, os.WriteFile(filepath.Join(configured.Path, "reply.go"), []byte("package isolated\ntype IsolatedReply struct { N int }\n"), 0o600))
	_, err = mi.TrackRepo(configured)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"api", "shared-types"}, {"isolated"}}, mi.RepoWorkspaceGroups([]string{"shared-types", "isolated", "api"}))
	node := store.GetNode("isolated/reply.go::IsolatedReply")
	require.NotNil(t, node)
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	require.True(t, mi.contractTypeVisibleLocked(foreign, "api"))
	require.False(t, mi.contractTypeVisibleLocked(node, "api"))
	require.False(t, mi.contractTypeVisibleLocked(foreign, "isolated"))
	require.Equal(t, "api", mi.effectiveWorkspaceLocked("api"))
}
