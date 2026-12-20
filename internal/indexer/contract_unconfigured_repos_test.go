//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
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
	require.NoError(t, os.WriteFile(filepath.Join(configured.Path, "reply.go"), []byte(`package isolated
import "net/http"
type IsolatedReply struct { N int }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /from-shared", fromShared) }
func fromShared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`), 0o600))
	_, err = mi.TrackRepo(configured)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"api", "shared-types"}, {"isolated"}}, mi.RepoWorkspaceGroups([]string{"shared-types", "isolated", "api"}))
	node := store.GetNode("isolated/reply.go::IsolatedReply")
	require.NotNil(t, node)
	isolatedRoute := store.GetNode("http::GET::/from-shared")
	require.NotNil(t, isolatedRoute)
	isolatedMeta, ok := isolatedRoute.Meta["contract_meta"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "SharedReply", isolatedMeta["response_type"], "configured workspace does not resolve default-workspace types")
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	require.True(t, mi.contractTypeVisibleLocked(foreign, "api"))
	require.False(t, mi.contractTypeVisibleLocked(node, "api"))
	require.False(t, mi.contractTypeVisibleLocked(foreign, "isolated"))
	require.Equal(t, "api", mi.effectiveWorkspaceLocked("api"))
}

func TestContractWorkspaceWarmStartLiveChangeAndRemoval(t *testing.T) {
	ctx := t.Context()
	types := config.RepoEntry{Path: t.TempDir(), Name: "shared-types"}
	api := config.RepoEntry{Path: t.TempDir(), Name: "api"}
	isolated := config.RepoEntry{Path: t.TempDir(), Name: "isolated", Workspace: "isolated"}
	teamTypes := config.RepoEntry{Path: t.TempDir(), Name: "team-types", Workspace: "team"}
	teamAPI := config.RepoEntry{Path: t.TempDir(), Name: "team-api", Workspace: "team"}

	writeFile(t, filepath.Join(types.Path, "reply.go"), `package shared
import "net/http"
type SharedReply struct { ID string }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /type-owner", owner) }
func owner(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)
	writeFile(t, filepath.Join(isolated.Path, "reply.go"), `package isolated
import "net/http"
type IsolatedReply struct { N int }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /iso-owner", owner) }
func owner(w http.ResponseWriter, r *http.Request) { response := IsolatedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)
	apiRoutes := filepath.Join(api.Path, "routes.go")
	writeFile(t, apiRoutes, `package api
import "net/http"
func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /shared", shared)
	mux.HandleFunc("GET /iso", iso)
}
func shared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func iso(w http.ResponseWriter, r *http.Request) { response := IsolatedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)
	writeFile(t, filepath.Join(teamTypes.Path, "reply.go"), `package team
import "net/http"
type TeamReply struct { Code string }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /team-owner", owner) }
func owner(w http.ResponseWriter, r *http.Request) { response := TeamReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)
	teamRoutes := filepath.Join(teamAPI.Path, "routes.go")
	writeFile(t, teamRoutes, `package teamapi
import "net/http"
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /team", team) }
func team(w http.ResponseWriter, r *http.Request) { response := TeamReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	global := &config.GlobalConfig{Repos: []config.RepoEntry{types, api, isolated, teamTypes, teamAPI}}
	global.SetConfigPath(cfgPath)
	require.NoError(t, global.Save())
	manager1, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	store := graph.New()
	mi1 := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager1, zap.NewNop())
	for _, entry := range []config.RepoEntry{types, isolated, api, teamTypes, teamAPI} {
		_, err = mi1.TrackRepoCtx(ctx, entry)
		require.NoError(t, err)
	}
	priorAPI := mi1.FileMtimes("api")
	priorTypes := mi1.FileMtimes("shared-types")
	priorTeamAPI := mi1.FileMtimes("team-api")
	require.NoError(t, mi1.Close(ctx))

	// Modify api and team-api before warm restart so ReconcileRepoCtx re-parses
	// them before their peer repos have registered in the new MultiIndexer.
	future := time.Now().Add(5 * time.Second)
	writeFile(t, apiRoutes, `package api
import "net/http"
func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /shared", shared)
	mux.HandleFunc("GET /iso", iso)
}
func shared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func iso(w http.ResponseWriter, r *http.Request) { response := IsolatedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
// touched
`)
	require.NoError(t, os.Chtimes(apiRoutes, future, future))
	writeFile(t, teamRoutes, `package teamapi
import "net/http"
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /team", team) }
func team(w http.ResponseWriter, r *http.Request) { response := TeamReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
// touched
`)
	require.NoError(t, os.Chtimes(teamRoutes, future, future))

	manager2, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	mi2 := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager2, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi2.Close(context.Background())) })

	// Warm-start api and team-api BEFORE their type-owner peers are reconciled.
	_, err = mi2.ReconcileRepoCtx(ctx, api, priorAPI)
	require.NoError(t, err)
	_, err = mi2.ReconcileRepoCtx(ctx, teamAPI, priorTeamAPI)
	require.NoError(t, err)

	responseMeta := func(id string) map[string]any {
		t.Helper()
		node := store.GetNode(id)
		require.NotNil(t, node, id)
		meta, ok := node.Meta["contract_meta"].(map[string]any)
		require.True(t, ok)
		return meta
	}
	shared := responseMeta("http::GET::/shared")
	require.Equal(t, "shared-types/reply.go::SharedReply", shared["response_type"], "warm-start api resolves unconfigured peer before peer reconciles")
	require.NotEmpty(t, shared["response_shape"])
	iso := responseMeta("http::GET::/iso")
	require.Equal(t, "IsolatedReply", iso["response_type"], "warm-start api stays isolated from configured peer")
	team := responseMeta("http::GET::/team")
	require.Equal(t, "team-types/reply.go::TeamReply", team["response_type"], "warm-start team-api resolves configured workspace peer before peer reconciles")
	require.NotEmpty(t, team["response_shape"])

	// Reconcile shared-types, then move it into an explicit workspace and re-index:
	// the live grant change must immediately isolate it from existing api.
	_, err = mi2.ReconcileRepoCtx(ctx, types, priorTypes)
	require.NoError(t, err)
	foreign := store.GetNode("shared-types/reply.go::SharedReply")
	require.NotNil(t, foreign)
	mi2.mu.RLock()
	require.True(t, mi2.contractTypeVisibleLocked(foreign, "api"))
	mi2.mu.RUnlock()

	writeFile(t, filepath.Join(types.Path, ".gortex.yaml"), "workspace: shared-types\n")
	_, err = mi2.IndexRepo("shared-types")
	require.NoError(t, err)
	mi2.mu.RLock()
	require.False(t, mi2.contractTypeVisibleLocked(foreign, "api"), "live workspace change isolates shared-types from api")
	mi2.mu.RUnlock()
	require.Equal(t, [][]string{{"api"}, {"shared-types"}}, mi2.RepoWorkspaceGroups([]string{"api", "shared-types"}))

	// Track an extra unconfigured peer, then remove it (both via UntrackRepoChecked
	// which preserves config.yaml and via UntrackRepo): removal must not fall back
	// to any warm-start grant or resurrect on subsequent tracking.
	extra := config.RepoEntry{Path: t.TempDir(), Name: "extra-types"}
	writeFile(t, filepath.Join(extra.Path, "reply.go"), "package extra\ntype ExtraReply struct { ID string }\n")
	_, err = mi2.TrackRepoCtx(ctx, extra)
	require.NoError(t, err)
	extraNode := &graph.Node{ID: "extra-types/reply.go::ExtraReply", Name: "ExtraReply", Kind: graph.KindType, RepoPrefix: "extra-types", WorkspaceID: "extra-types"}
	mi2.mu.RLock()
	require.True(t, mi2.contractTypeVisibleLocked(extraNode, "api"))
	mi2.mu.RUnlock()

	_, _, err = mi2.UntrackRepoChecked(ctx, "extra-types")
	require.NoError(t, err)
	mi2.mu.RLock()
	require.False(t, mi2.contractTypeVisibleLocked(extraNode, "api"), "untracked peer is no longer visible")
	mi2.mu.RUnlock()

	// Tracking another repo while extra-types still exists in config.yaml must not
	// resurrect the removed peer's warm grant.
	other := config.RepoEntry{Path: t.TempDir(), Name: "other-api"}
	writeFile(t, filepath.Join(other.Path, "main.go"), "package other\nfunc main() {}\n")
	_, err = mi2.TrackRepoCtx(ctx, other)
	require.NoError(t, err)
	mi2.mu.RLock()
	require.False(t, mi2.contractTypeVisibleLocked(extraNode, "api"), "subsequent track does not resurrect removed peer")
	mi2.mu.RUnlock()

	// Re-tracking extra-types restores live visibility.
	_, err = mi2.TrackRepoCtx(ctx, extra)
	require.NoError(t, err)
	mi2.mu.RLock()
	require.True(t, mi2.contractTypeVisibleLocked(extraNode, "api"), "re-tracked peer becomes visible again")
	mi2.mu.RUnlock()
}

func TestContractJobCaptureAndConvergenceRespectContractWorkspaces(t *testing.T) {
	ctx := t.Context()
	_, store := newSQLiteIndexer(t)
	rootTypes, rootAPI, rootIsolated := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(rootTypes, "reply.go"), `package shared
import "net/http"
type SharedReply struct { ID string `+"`json:\"id\"`"+` }
func List(w http.ResponseWriter, r *http.Request) {}
`)
	writeFile(t, filepath.Join(rootIsolated, "reply.go"), `package isolated
import "net/http"
type IsolatedReply struct { N int `+"`json:\"n\"`"+` }
func routes(mux *http.ServeMux) { mux.HandleFunc("GET /from-shared", fromShared) }
func fromShared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)
	writeFile(t, filepath.Join(rootAPI, "routes.go"), `package api
import "net/http"
func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /shared", shared)
	mux.HandleFunc("GET /iso", iso)
}
func shared(w http.ResponseWriter, r *http.Request) { response := SharedReply{}; WriteJSON(w, 200, response) }
func iso(w http.ResponseWriter, r *http.Request) { response := IsolatedReply{}; WriteJSON(w, 200, response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`)

	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Name: "shared-types", Path: rootTypes},
		{Name: "api", Path: rootAPI},
		{Name: "isolated", Path: rootIsolated, Workspace: "isolated"},
	}}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg.SetConfigPath(cfgPath)
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	registry := newTestRegistry()
	mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: func(context.Context, string, string) {}})
	_, err = mi.IndexAll()
	require.NoError(t, err)

	materializer := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
	options := ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: materializer, MultiIndexer: mi, Registry: registry, Config: config.Default().Index, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }}
	for _, repo := range []string{"api", "isolated", "shared-types"} {
		require.NoError(t, reconcilePrimaryContractBaseline(ctx, options, repo))
	}
	var captures []*graphview.SelectedContractInputs
	for _, repo := range []string{"api", "isolated", "shared-types"} {
		input, capErr := materializer.CaptureContractInputs(ctx, nil, repo, "")
		require.NoError(t, capErr)
		captures = append(captures, input)
	}
	selectedAPI, err := graphview.ComposeSelectedContractInputs("api", "", captures...)
	require.NoError(t, err)
	snap, targets, err := NewContractFollowupCapture(options)(ctx, nil, selectedAPI, "api", "")
	require.NoError(t, err)
	t.Cleanup(func() { snap.Release() })
	require.Equal(t, map[string]string{"api": "", "isolated": "isolated", "shared-types": ""}, snap.RepoContractWorkspaces)

	runTarget := func(repo, layer string) *store_sqlite.Store {
		t.Helper()
		var target ContractFollowupTarget
		found := false
		for _, candidate := range targets {
			if candidate.Key.RepoPrefix == repo {
				target, found = candidate, true
				break
			}
		}
		require.True(t, found, repo)
		_, payload, beginErr := store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "contract-ws-job", LayerID: layer, GenerationKind: "contract_analysis", CreatedAt: 1})
		require.NoError(t, beginErr)
		targetSnap := snap
		targetSnap.Key = target.Key
		targetSnap.Work = target.Work
		targetSnap.Release = func() {}
		report, runErr := RunContractFollowup(ctx, ContractFollowupRequest{Snapshot: targetSnap, RebuildReason: ContractFollowupColdBaseline, Payload: payload, Catalog: target.Catalog, Registry: registry, Config: options.Config, RepoConfigs: snap.RepoConfigs, Leases: materializer.Leases, Yield: options.Yield})
		require.NoError(t, runErr)
		require.True(t, report.Published)
		return payload
	}

	apiPayload := runTarget("api", "job-api")
	sharedNode := apiPayload.GetNode("http::GET::/shared")
	require.NotNil(t, sharedNode)
	sharedMeta, _ := sharedNode.Meta["contract_meta"].(map[string]any)
	require.Equal(t, "shared-types/reply.go::SharedReply", sharedMeta["response_type"], "job resolves across unconfigured repos via RepoContractWorkspaces")
	require.NotEmpty(t, sharedMeta["response_shape"])

	isoNode := apiPayload.GetNode("http::GET::/iso")
	require.NotNil(t, isoNode)
	isoMeta, _ := isoNode.Meta["contract_meta"].(map[string]any)
	require.Equal(t, "IsolatedReply", isoMeta["response_type"], "job isolates default workspace from configured workspace whose slug equals its prefix")

	isolatedPayload := runTarget("isolated", "job-isolated")
	fromSharedNode := isolatedPayload.GetNode("http::GET::/from-shared")
	require.NotNil(t, fromSharedNode)
	fromSharedMeta, _ := fromSharedNode.Meta["contract_meta"].(map[string]any)
	require.Equal(t, "SharedReply", fromSharedMeta["response_type"], "job isolates configured workspace from default workspace")
}
