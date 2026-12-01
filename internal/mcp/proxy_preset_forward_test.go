package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// listToolNamesForSession drives a real tools/list through
// MCPServer.HandleMessage for the given session ID — the same path the
// daemon's per-session dispatcher uses — and returns the visible set.
func listToolNamesForSession(t *testing.T, srv *Server, sessionID string) map[string]bool {
	t.Helper()
	ctx := WithSessionID(context.Background(), sessionID)
	listFrame := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	reply := srv.MCPServer().HandleMessage(ctx, listFrame)
	require.NotNil(t, reply)
	out, _ := json.Marshal(reply)
	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	names := make(map[string]bool, len(parsed.Result.Tools))
	for _, e := range parsed.Result.Tools {
		names[e.Name] = true
	}
	return names
}

// TestSessionPresetForward_ProxyPath is the W1 regression: a tool preset
// forwarded by a `gortex mcp` proxy (GORTEX_TOOLS / --tools relayed through
// the daemon handshake and recorded via NoteSessionToolPolicy) is honoured
// authoritatively at tools/list — the daemon serves the shared graph, but
// each session sees exactly the surface it asked for, both narrower AND
// wider than the server's global `core`/defer default. Before this, a
// client preset that widened the surface was silently a no-op because the
// proxy's byte-pump filter can only subtract from the daemon's list.
func TestSessionPresetForward_ProxyPath(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "core", Mode: "defer"})

	// Baseline: a session that forwards nothing gets the server's global
	// core default — a specialised tool stays deferred (absent).
	base := listToolNamesForSession(t, srv, "sess_default")
	require.True(t, base["smart_context"], "core tool must be visible by default")
	require.False(t, base["find_overrides"], "non-core find_overrides is deferred by default")
	require.False(t, base["get_architecture"], "non-core get_architecture is deferred by default")

	// A session forwards `nav`: the surface NARROWS to read-only navigation
	// (edit tools drop) AND WIDENS to include nav-preset tools the daemon
	// held deferred under core (find_overrides). This is the case the proxy
	// filter alone could never satisfy.
	srv.NoteSessionToolPolicy("sess_nav", "nav", "")
	nav := listToolNamesForSession(t, srv, "sess_nav")
	require.True(t, nav["search_symbols"], "nav keeps navigation tools")
	require.True(t, nav["find_overrides"],
		"forwarded nav must WIDEN the surface to a tool the daemon deferred under core")
	require.False(t, nav["edit_file"], "forwarded nav must NARROW out editing tools")

	// A session forwards `full`: the whole catalogue is materialised for it,
	// including tools deferred under the server's core default.
	srv.NoteSessionToolPolicy("sess_full", "full", "")
	full := listToolNamesForSession(t, srv, "sess_full")
	require.True(t, full["get_architecture"],
		"forwarded full must widen to the deferred catalogue")
	require.True(t, full["edit_file"], "full includes editing tools")
	require.Greater(t, len(full), len(base),
		"full surface must be strictly larger than the core default")

	// Sessions are isolated: the default session's surface is unchanged by
	// another session forwarding a wider preset.
	baseAfter := listToolNamesForSession(t, srv, "sess_default")
	require.False(t, baseAfter["get_architecture"],
		"one session forwarding full must not leak into another session's surface")
}

// TestSessionPresetForward_ExplicitList checks an explicit allow-list spec
// (no preset — exactly these tools) forwarded by a client scopes the
// session down to precisely that set plus the always-kept discovery tools.
func TestSessionPresetForward_ExplicitList(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "core", Mode: "defer"})
	srv.NoteSessionToolPolicy("sess_x", "search_symbols,edit_file", "")
	names := listToolNamesForSession(t, srv, "sess_x")
	require.True(t, names["search_symbols"])
	require.True(t, names["edit_file"])
	require.True(t, names[LazyToolsSearchName], "discovery tool is always kept")
	require.False(t, names["smart_context"], "a tool outside the explicit list is hidden")
	require.False(t, names["analyze"], "a tool outside the explicit list is hidden")
}

// TestSessionPresetForward_KeepsOperatorDeny: a forwarded spec chooses the
// session's preset but cannot drop the operator's deny entries — a denied
// tool is neither published nor callable in that session, in defer mode too.
func TestSessionPresetForward_KeepsOperatorDeny(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "core", Mode: "defer", Deny: []string{"write_file", "get_architecture"}})
	srv.NoteSessionToolPolicy("sess_full", "full", "")
	full := listToolNamesForSession(t, srv, "sess_full")
	require.True(t, full["find_overrides"], "the forwarded preset still widens the surface")
	require.False(t, full["write_file"], "an operator-denied tool is not published")
	require.False(t, full["get_architecture"], "an operator-denied deferred tool is not widened in")

	ctx := WithSessionID(context.Background(), "sess_full")
	require.NotNil(t, srv.checkToolGate(ctx, "write_file"), "an operator-denied tool is not callable")
	require.NotNil(t, srv.checkToolGate(ctx, "get_architecture"))
	require.Nil(t, srv.checkToolGate(ctx, "find_overrides"))

	res, err := srv.handleToolsSearch(ctx, makeReq(LazyToolsSearchName, map[string]any{"query": "select:get_architecture"}))
	require.NoError(t, err)
	for _, e := range decodeStructured(t, res).Tools {
		require.NotEqual(t, "get_architecture", e.Name, "tools_search does not offer a denied tool")
	}
}

// TestSessionPresetForward_OperatorCeiling: under an operator readonly or
// hide pin, a forwarded `full` spec can only narrow the surface; the operator
// channel (the Gortex CLI) is not capped.
func TestSessionPresetForward_OperatorCeiling(t *testing.T) {
	for name, cfg := range map[string]ToolPolicyConfig{
		"readonly": {Preset: "readonly", Mode: "defer", OperatorPinned: true},
		"hide":     {Preset: "nav", Mode: "hide", OperatorPinned: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := setupPresetServer(t, cfg)
			srv.NoteSessionToolPolicy("sess_agent", "full", "")
			agent := listToolNamesForSession(t, srv, "sess_agent")
			require.True(t, agent["search_symbols"], "the operator surface stays available")
			require.False(t, agent["edit_file"], "a forwarded full spec cannot widen past the operator pin")
			ctx := WithSessionID(context.Background(), "sess_agent")
			require.NotNil(t, srv.checkToolGate(ctx, "edit_file"))
			require.Nil(t, srv.checkToolGate(ctx, "search_symbols"))

			srv.NoteSessionToolPolicy("sess_cli", "full", "")
			cli := WithOperatorRole(WithSessionID(context.Background(), "sess_cli"))
			require.Nil(t, srv.checkToolGate(cli, "edit_file"), "the operator channel is not capped")
		})
	}
}

// facadeCallText dispatches one compact-surface tools/call for the session.
func facadeCallText(t *testing.T, srv *Server, ctx context.Context, name string, args map[string]any) string {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	require.NoError(t, err)
	out, err := json.Marshal(srv.MCPServer().HandleMessage(ctx, frame))
	require.NoError(t, err)
	return string(out)
}

// TestCompactSurfaceHonoursToolDeny: a deny entry for a legacy tool reaches
// the compact-surface operation that dispatches to it, for a forwarded
// facade-v1 spec and for the default client surface alike.
func TestCompactSurfaceHonoursToolDeny(t *testing.T) {
	deny := []string{"index_health", "save_note", "search_text"}
	for name, cfg := range map[string]ToolPolicyConfig{
		"operator pin":   {Preset: "core", Mode: "defer", Deny: deny, OperatorPinned: true, ProvenanceKnown: true},
		"repo deny only": {Preset: "core", Mode: "defer", Deny: deny, ProvenanceKnown: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := setupPresetServer(t, cfg)
			dir := srv.indexer.RootPath()
			srv.NoteSessionToolPolicy("facade", FacadeSurfaceVersion, "")
			sessions := []string{"facade"}
			if !cfg.OperatorPinned {
				sessions = append(sessions, "default-client")
			}
			for _, id := range sessions {
				ctx := WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), id), dir))
				for _, c := range []struct {
					tool string
					args map[string]any
				}{
					{"workspace", map[string]any{"operation": "index"}},
					{"remember", map[string]any{"operation": "note", "body": "x"}},
					{"search", map[string]any{"operation": "text", "query": "Main"}},
				} {
					require.Contains(t, facadeCallText(t, srv, ctx, c.tool, c.args), "the tool policy blocks", "%s: %s.%s", id, c.tool, c.args["operation"])
				}
				require.NotContains(t, facadeCallText(t, srv, ctx, "search", map[string]any{"operation": "symbols", "query": "Main"}), "the tool policy blocks", id)
				caps := facadeCallText(t, srv, ctx, "capabilities", map[string]any{"domain": "search"})
				require.Contains(t, caps, "blocked_by", "%s: capabilities marks the denied operation", id)
			}
		})
	}
}

// TestRestrictiveServerPolicyIsACeiling: a restrictive server policy caps
// the default client surface, operation by operation, pinned or not.
func TestRestrictiveServerPolicyIsACeiling(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "readonly", Mode: "hide", ProvenanceKnown: true})
	ctx := WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), "client"), srv.indexer.RootPath()))
	for _, op := range []string{"write", "file", "symbol"} {
		spec, ok := srv.facades.operation("edit", op)
		require.True(t, ok, op)
		require.True(t, srv.facadeOperationBlocked(ctx, spec), "edit.%s is outside the readonly ceiling", op)
	}
	require.NotContains(t, facadeCallText(t, srv, ctx, "search", map[string]any{"operation": "text", "query": "Main"}), "the tool policy blocks")
}

// TestHookRoleSurface: a hook session gets the fixed, read-mostly hook tool
// allowlist whatever it forwards — not capped by the operator's surface
// ceiling, still subject to configured denies — and only the analyze kinds
// the hooks use.
func TestHookRoleSurface(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "edit", Mode: "hide", OperatorPinned: true, Deny: []string{"graph_stats"}})
	srv.NoteSessionToolPolicy("hook", "full", "defer")
	ctx := WithHookRole(WithSessionCWD(WithSessionID(context.Background(), "hook"), srv.indexer.RootPath()))
	require.Nil(t, srv.checkToolGate(ctx, "contracts"), "a hook tool outside the operator's edit surface stays callable")
	require.Nil(t, srv.checkToolGate(ctx, "analyze"))
	require.NotNil(t, srv.checkToolGate(ctx, "graph_stats"), "a configured deny still applies to hooks")
	require.NotNil(t, srv.checkToolGate(ctx, "write_file"), "a hook session cannot call tools outside its allowlist")
	require.NotNil(t, srv.checkToolGate(ctx, "edit_file"))
	require.NotNil(t, srv.checkToolGate(ctx, LazyToolsSearchName), "a hook session has no discovery tools")

	req := func(kind string) mcplib.CallToolRequest {
		r := mcplib.CallToolRequest{}
		r.Params.Name = "analyze"
		r.Params.Arguments = map[string]any{"kind": kind}
		return r
	}
	require.Nil(t, hookAnalyzeRefusal(ctx, req("hotspots")))
	require.NotNil(t, hookAnalyzeRefusal(ctx, req("temporal_verify")), "a hook session runs only the hooks' analyze kinds")
	require.Nil(t, hookAnalyzeRefusal(context.Background(), req("temporal_verify")), "other sessions are not affected")
}

// TestRepositoryNarrowingAppliesToItsOwnSessions: a repository's own
// .gortex.yaml narrows (readonly) and denies only for sessions working in
// that repository; a session in another repository, or one with no
// repository, is unaffected, whichever directory the daemon started in.
func TestRepositoryNarrowingAppliesToItsOwnSessions(t *testing.T) {
	repoA := setupMiniRepo(t, "alpha")
	repoB := setupMiniRepo(t, "beta")
	require.NoError(t, os.WriteFile(filepath.Join(repoA, ".gortex.yaml"), []byte("mcp:\n  tools:\n    preset: readonly\n    deny: [search_text]\n"), 0o644))
	t.Chdir(repoA) // the daemon starting inside A must not narrow B

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoA, Name: "alpha"}, {Path: repoB, Name: "beta"}}}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	conf, err := config.Load("")
	require.NoError(t, err)
	policy := ToolPolicyConfig{Preset: conf.MCP.Tools.Preset, Mode: conf.MCP.Tools.Mode, Deny: conf.MCP.Tools.Deny, OperatorPinned: conf.MCP.Tools.Explicit, ProvenanceKnown: true}
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi, ToolPolicy: &policy})

	session := func(id, cwd string) context.Context {
		srv.NoteSessionToolPolicy(id, "full", "")
		return WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), id), cwd))
	}
	inA, inB, nowhere := session("in-a", repoA), session("in-b", repoB), session("nowhere", t.TempDir())
	for _, name := range []string{"write_file", "edit_file", "search_text"} {
		require.NotNil(t, srv.checkToolGate(inA, name), "%s: repository A narrows its own sessions", name)
		require.Nil(t, srv.checkToolGate(inB, name), "%s: repository A's config must not reach B", name)
		require.Nil(t, srv.checkToolGate(nowhere, name), "%s: a session in no repository is not narrowed", name)
	}
	require.Nil(t, srv.checkToolGate(inA, "search_symbols"))
	require.Nil(t, srv.checkToolGate(WithOperatorRole(inA), "write_file"), "the operator channel is exempt")

	spec, ok := srv.facades.operation("edit", "write")
	require.True(t, ok)
	clientA := WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), "client-a"), repoA))
	clientB := WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), "client-b"), repoB))
	require.True(t, srv.facadeOperationBlocked(clientA, spec), "the compact surface in A is narrowed")
	require.False(t, srv.facadeOperationBlocked(clientB, spec), "the compact surface in B is not")
}
