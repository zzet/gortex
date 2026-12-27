package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/testenv"
)

// Drive the real dispatcher and disk store, not a fake bulk-state provider.
// The owner keeps the window open synchronously until every call returns.
func TestDispatcher_BulkWindowSameSession(t *testing.T) {
	testenv.Sandbox(t)
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	for _, exit := range []string{"end", "abort", "failed_end_abort"} {
		t.Run(exit, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "repo")
			require.NoError(t, os.MkdirAll(root, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package probe\n\nfunc BulkTarget() int { return 1049 }\n\nfunc BulkCaller() int { return BulkTarget() }\n"), 0o644))
			path := filepath.Join(dir, "bulk.sqlite")
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			require.True(t, store.BeginCoordinatedBulkLoad(), "must engage before registration writes any graph rows")
			t.Cleanup(func() { _ = store.AbortCoordinatedBulkLoad() })
			cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
			require.NoError(t, err)
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := indexer.New(store, reg, config.Default().Index, zap.NewNop())
			mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, zap.NewNop())
			t.Cleanup(func() { _ = mi.Close(context.Background()) })
			srv := gortexmcp.NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil,
				gortexmcp.MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
			d := newMCPDispatcher(srv, mi, zap.NewNop())
			installRepoLoadTracking(&daemonState{multiIndexer: mi, mcpServer: srv}, d)
			mi.ExpectRepos([]config.RepoEntry{{Path: root}})
			sess := &daemon.Session{ID: "bulk-" + exit, LogicalSessionID: "bulk-" + exit, CWD: root, ToolSpec: "facade-v1"}
			legacy := &daemon.Session{ID: "bulk-legacy-" + exit, LogicalSessionID: "bulk-legacy-" + exit, CWD: root, ToolSpec: "full"}
			bulkReady := make(chan map[string]any, 4)
			d.SessionStarted(legacy, func(frame []byte) error {
				event := bulkWorkspaceReadiness(frame)
				if event["phase"] == "bulk_query_ready" || event["event"] == "bulk_query_reopened" {
					bulkReady <- event
				}
				return nil
			})
			t.Cleanup(func() { d.SessionEnded(legacy) })
			dispatchJSON(t, d, legacy, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"bulk-test","version":"1.0"}}}`)
			d.SessionStarted(sess, func([]byte) error { return nil })
			t.Cleanup(func() { d.SessionEnded(sess) })
			dispatchJSON(t, d, sess, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"bulk-test","version":"1.0"}}}`)
			mi.StartRepoLoad(root)
			tracked, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: root})
			require.NoError(t, err)
			mi.FinishRepoLoad(root, nil)
			id := tracked.RepoPrefix + "/probe.go::BulkTarget"
			caller := tracked.RepoPrefix + "/probe.go::BulkCaller"
			missingID := tracked.RepoPrefix + "/probe.go::BulkTarge"
			dispatchJSON(t, d, legacy, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"subscribe_workspace_readiness","arguments":{}}}`)
			warmupPhase, warmupReady := "parallel_parse", false
			if exit == "failed_end_abort" {
				// Repairs may wake a subscriber after the last warmup event.
				warmupPhase, warmupReady = "enrichment_complete", true
			}
			srv.PublishReadiness(warmupPhase, warmupReady, nil)
			require.NotNil(t, store.GetNode(id), "fixture must contain the actual target")
			require.NotNil(t, store.GetNode(caller), "fixture must contain the actual caller")

			if exit == "end" {
				t.Run("source_scope", func(t *testing.T) {
					sibling := filepath.Join(dir, "sibling")
					require.NoError(t, os.MkdirAll(sibling, 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(sibling, "probe.go"), []byte("package probe\n\nfunc SiblingTarget() {}\n"), 0o644))
					other, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: sibling})
					require.NoError(t, err)
					scopedOutID := other.RepoPrefix + "/probe.go::SiblingTarget"
					require.NotNil(t, store.GetNode(scopedOutID))
					for _, surface := range []struct {
						name string
						sess *daemon.Session
						args func(string) map[string]any
					}{
						{"get_symbol_source", legacy, func(id string) map[string]any { return map[string]any{"id": id} }},
						{"read", sess, func(id string) map[string]any {
							return map[string]any{"operation": "source", "target": map[string]any{"symbol": id}}
						}},
					} {
						t.Run(surface.name, func(t *testing.T) {
							var results []map[string]any
							for _, source := range []string{missingID, scopedOutID} {
								frame, err := json.Marshal(map[string]any{
									"jsonrpc": "2.0", "id": 9, "method": "tools/call",
									"params": map[string]any{"name": surface.name, "arguments": surface.args(source)},
								})
								require.NoError(t, err)
								response := dispatchJSON(t, d, surface.sess, string(frame))
								text := toolResultText(t, response)
								require.Equal(t, true, response["result"].(map[string]any)["isError"], "%s", text)
								var payload struct {
									Code string         `json:"error_code"`
									Data map[string]any `json:"data"`
								}
								require.NoError(t, json.Unmarshal([]byte(text), &payload), "%s", text)
								require.Equal(t, "repo_loading", payload.Code, "%s", text)
								require.Equal(t, "bulk_load", payload.Data["phase"])
								require.Equal(t, true, payload.Data["retryable"])
								results = append(results, response)
							}
							require.Equal(t, results[0], results[1])
						})
					}
				})
			}

			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			defer db.Close()
			var indexes int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='edges_by_to'`).Scan(&indexes))
			require.Zero(t, indexes, "registration must not close the coordinated window")

			worktree := addBulkQueryCheckout(t, store, srv, root, tracked.RepoPrefix)
			linked := &daemon.Session{ID: "bulk-linked-" + exit, LogicalSessionID: "bulk-linked-" + exit, CWD: worktree, ToolSpec: "full"}
			d.SessionStarted(linked, func([]byte) error { return nil })
			t.Cleanup(func() { d.SessionEnded(linked) })
			dispatchJSON(t, d, linked, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"bulk-test","version":"1.0"}}}`)
			calls := []struct {
				name   string
				args   map[string]any
				want   []string
				linked bool
			}{
				{"search_symbols", map[string]any{"query": "BulkTarget", "assist": "off", "format": "json"}, []string{id}, false},
				{"find_usages", map[string]any{"id": id, "format": "json"}, []string{id, caller, "calls"}, false},
				{"get_symbol_source", map[string]any{"id": id, "format": "json"}, []string{"func BulkTarget() int { return 1049 }"}, false},
				{"search", map[string]any{"query": "BulkTarget", "options": map[string]any{"assist": "off"}}, []string{id}, false},
				{"relations", map[string]any{"operation": "usages", "target": map[string]any{"symbol": id}}, []string{caller}, false},
				{"read", map[string]any{"operation": "source", "target": map[string]any{"symbol": id}}, []string{"return 1049"}, false},
				{"search_symbols", map[string]any{"query": "BulkTarget", "assist": "off", "format": "json"}, []string{id}, true},
				{"find_usages", map[string]any{"id": id, "format": "json"}, []string{caller}, true},
				{"get_symbol_source", map[string]any{"id": id, "format": "json"}, []string{"return 1049"}, true},
				{"index_health", map[string]any{}, nil, false},
				{"capabilities", map[string]any{}, nil, false},
				{"tools_search", map[string]any{"query": "search"}, nil, false},
				{"get_symbol_source", map[string]any{"id": missingID}, []string{"symbol not found", id}, false},
				{"read", map[string]any{"operation": "source", "target": map[string]any{"symbol": missingID}}, []string{"symbol not found", id}, false},
			}
			requestID := 2
			for _, phase := range []string{"open", "closed", "fallback", "repaired"} {
				if phase == "fallback" {
					if exit != "failed_end_abort" {
						continue
					}
					require.Eventually(t, func() bool { return !store.BulkQueryIndexesUnavailable() }, 5*time.Second, time.Millisecond)
					var count int
					require.NoError(t, db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='nodes_by_name'`).Scan(&count))
					require.Zero(t, count, "fallback queries must run before the index is repaired")
				}
				if phase == "repaired" {
					if exit == "failed_end_abort" {
						_, err := db.Exec(`DROP TABLE nodes_by_name`)
						require.NoError(t, err)
					}
					var reopened map[string]any
					select {
					case event := <-bulkReady:
						reopened = event
					case <-time.After(45 * time.Second):
						t.Fatal("index restoration must notify the existing subscriber")
					}
					require.False(t, store.BulkQueryIndexesUnavailable())
					late := &daemon.Session{ID: "bulk-late-" + exit, CWD: root, ToolSpec: "full"}
					replayed := make(chan map[string]any, 1)
					d.SessionStarted(late, func(frame []byte) error {
						if replay := bulkWorkspaceReadiness(frame); replay["initial_replay"] == true {
							replayed <- replay
						}
						return nil
					})
					t.Cleanup(func() { d.SessionEnded(late) })
					dispatchJSON(t, d, late, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"bulk-test","version":"1.0"}}}`)
					dispatchJSON(t, d, late, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"subscribe_workspace_readiness","arguments":{}}}`)
					select {
					case replay := <-replayed:
						require.Equal(t, warmupPhase, replay["phase"])
						require.Equal(t, warmupReady, replay["ready"])
						require.Equal(t, replay["phase"], reopened["phase"])
						require.Equal(t, replay["ready"], reopened["ready"])
						require.Equal(t, "bulk_query_reopened", reopened["event"])
						require.NotContains(t, replay, "event")
					case <-time.After(time.Second):
						t.Fatal("late subscriber did not receive warmup state")
					}
				}
				if phase == "closed" {
					switch exit {
					case "end":
						require.NoError(t, store.EndCoordinatedBulkLoad())
					case "abort":
						require.NoError(t, store.AbortCoordinatedBulkLoad())
					case "failed_end_abort":
						// A same-named table blocks rebuilding this dropped index.
						// This connection belongs only to this disposable test store.
						_, err := db.Exec(`CREATE TABLE nodes_by_name (blocked INTEGER)`)
						require.NoError(t, err)
						require.Error(t, store.EndCoordinatedBulkLoad())
						require.NoError(t, store.AbortCoordinatedBulkLoad())
					}
				}
				for _, call := range calls {
					label := phase + "/primary/" + call.name
					if call.linked {
						label = phase + "/linked/" + call.name
					}
					t.Run(label, func(t *testing.T) {
						gatedTool := call.name == "search_symbols" || call.name == "find_usages" || call.name == "search" || call.name == "relations"
						sourceMiss := call.args["id"] == missingID
						if target, ok := call.args["target"].(map[string]any); ok {
							sourceMiss = target["symbol"] == missingID
						}
						requestID++
						frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": "tools/call", "params": map[string]any{"name": call.name, "arguments": call.args}})
						require.NoError(t, err)
						ctx, cancel := context.WithTimeout(context.Background(), time.Second)
						defer cancel()
						start := time.Now()
						session := sess
						switch call.name {
						case "search_symbols", "find_usages", "get_symbol_source", "index_health", "tools_search", "subscribe_workspace_readiness", "unsubscribe_workspace_readiness":
							session = legacy
						}
						if call.linked {
							session = linked
						}
						// HTTP and federation invoke the registered handler without Dispatch.
						if phase != "closed" && (gatedTool || sourceMiss) {
							directCtx := gortexmcp.WithSessionID(ctx, session.ID)
							directCtx = gortexmcp.WithSessionCWD(directCtx, session.CWD)
							directCtx = srv.WithClientSession(directCtx, session.ID)
							srv.EnsureToolPromotedForSession(directCtx, call.name)
							tool := srv.MCPServer().GetTool(call.name)
							require.NotNil(t, tool)
							req := mcp.CallToolRequest{}
							req.Params.Name, req.Params.Arguments = call.name, call.args
							direct, err := tool.Handler(directCtx, req)
							require.NoError(t, err)
							require.NotNil(t, direct)
							encoded, err := json.Marshal(direct)
							require.NoError(t, err)
							if phase == "open" {
								require.True(t, direct.IsError)
								require.Contains(t, string(encoded), "bulk_load")
								require.Contains(t, string(encoded), "repo_loading")
							} else {
								require.Equal(t, sourceMiss, direct.IsError, string(encoded))
								for _, want := range call.want {
									require.Contains(t, string(encoded), want)
								}
							}
						}
						out, err := daemon.DispatchMCPFrame(ctx, session, frame, d)
						elapsed := time.Since(start)
						t.Logf("%s %s: %s", phase, call.name, elapsed)
						require.NoError(t, err)
						require.Less(t, elapsed, time.Second)
						var parsed map[string]any
						require.NoError(t, json.Unmarshal(out, &parsed))
						if gatedTool && (phase == "open" || phase == "closed" && errorCode(parsed) == "repo_loading") {
							require.Equal(t, "repo_loading", errorCode(parsed))
							data := errorData(t, parsed)
							require.Equal(t, true, data["retryable"])
							require.Equal(t, "bulk_load", data["phase"])
							return
						}
						require.NotContains(t, parsed, "error")
						text := toolResultText(t, parsed)
						result := parsed["result"].(map[string]any)
						if sourceMiss {
							require.Equal(t, true, result["isError"], "%s", text)
							if phase == "open" || phase == "closed" && strings.Contains(text, "bulk_load") {
								require.Contains(t, text, "repo_loading")
								require.Contains(t, text, "bulk_load")
								return
							}
						} else {
							require.NotEqual(t, true, result["isError"], "%s", text)
						}
						for _, want := range call.want {
							require.Contains(t, text, want)
						}
					})
				}
			}
		})
	}
}

func bulkWorkspaceReadiness(frame []byte) map[string]any {
	var event struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if json.Unmarshal(frame, &event) != nil || event.Method != "notifications/workspace_readiness" {
		return nil
	}
	return event.Params
}

// Mirror checkoutCWDSetup's catalog-registered automatic checkout. This tests
// family routing to the primary, not publication of a new committed base.
func addBulkQueryCheckout(t *testing.T, store *store_sqlite.Store, srv *gortexmcp.Server, root, prefix string) string {
	t.Helper()
	worktree := filepath.Join(filepath.Dir(root), "worktree")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	linkCheckoutFolder(t, worktree, filepath.Join(root, ".git", "worktrees", "linked"))
	source, err := os.ReadFile(filepath.Join(root, "probe.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "probe.go"), source, 0o644))
	ctx := context.Background()
	catalog := store.Catalog()
	const family = "bulk-query-family"
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: family, CommonDirIdentity: filepath.Join(root, ".git"), State: reconcile.FamilyStateReady, CreatedAt: 100, LastSeen: 100,
	}))
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: "bulk-primary", Incarnation: "primary", FamilyID: family, RootPath: root, GitDir: filepath.Join(root, ".git"), AdminName: "primary",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated, LastSeen: 101,
	}))
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: "bulk-linked", Incarnation: "linked", FamilyID: family, RootPath: worktree, GitDir: filepath.Join(root, ".git", "worktrees", "linked"), AdminName: "linked",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic, LastSeen: 101,
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: indexer.GraphIDFor(prefix), OwnerCheckoutID: "bulk-primary", RepoPrefix: prefix, FamilyID: family, IsPrimaryBase: true, State: reconcile.GraphStateReady,
	}))
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: catalog})
	return worktree
}
