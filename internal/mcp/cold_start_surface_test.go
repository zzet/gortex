package mcp

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// liveSession drives a store-backed server the way the daemon drives a
// client connection: a connected session, the forwarded tool preference, and
// a client-connection context.
type liveSession struct {
	srv *Server
	id  string
}

func newLiveSession(t *testing.T, srv *Server, id, spec, mode string) liveSession {
	t.Helper()
	require.NoError(t, srv.ConnectSession(id, func([]byte) error { return nil }))
	t.Cleanup(func() { srv.DisconnectSession(id) })
	srv.NoteSessionToolPolicy(id, spec, mode)
	return liveSession{srv: srv, id: id}
}

func (l liveSession) context() context.Context {
	return l.srv.WithClientSession(WithClientConnection(WithSessionID(context.Background(), l.id)), l.id)
}

func (l liveSession) result(t *testing.T, frame string) map[string]json.RawMessage {
	t.Helper()
	reply := l.srv.MCPServer().HandleMessage(l.context(), json.RawMessage(frame))
	require.NotNil(t, reply)
	out, err := json.Marshal(reply)
	require.NoError(t, err)
	return coldStartTestResult(t, out)
}

func coldStartTestResult(t *testing.T, out []byte) map[string]json.RawMessage {
	t.Helper()
	var envelope struct {
		Result map[string]json.RawMessage `json:"result"`
		Error  json.RawMessage            `json:"error"`
	}
	require.NoError(t, json.Unmarshal(out, &envelope), "reply: %s", out)
	require.Empty(t, envelope.Error, "reply: %s", out)
	require.NotNil(t, envelope.Result, "reply: %s", out)
	return envelope.Result
}

func coldStartAnswer(t *testing.T, catalog *ColdStartCatalog, frame string) map[string]json.RawMessage {
	t.Helper()
	out, ok := catalog.Answer([]byte(frame))
	require.True(t, ok, "the catalogue must answer %s", frame)
	return coldStartTestResult(t, out)
}

func clearClientToolEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "")
	t.Setenv("GORTEX_TOOLS_MODE", "")
}

// The cold tools/list is the list a live server sends the same session: the
// compact surface by default, a forwarded preset, and a machine profile's
// preset, with identical schemas.
// coldBudgetSize matches the repository-size clause a live server with a
// graph adds to the exploration budget line (toolBudgetSuffix).
var coldBudgetSize = regexp.MustCompile(`this repo indexes ~[0-9]+ nodes — `)

func TestColdStartSurfaceMatchesLiveServer(t *testing.T) {
	clearClientToolEnv(t)
	shipped := ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}
	cases := []struct {
		name    string
		global  ToolPolicyConfig
		spec    string
		mode    string
		profile string
	}{
		{name: "compact default", global: shipped},
		{name: "forwarded core", global: shipped, spec: "core"},
		{name: "forwarded nav in hide mode", global: shipped, spec: "nav", mode: "hide"},
		{name: "machine profile", global: shipped, profile: "localization"},
		{name: "operator pin", global: ToolPolicyConfig{Preset: "core", Mode: "defer", OperatorPinned: true, ProvenanceKnown: true}},
	}
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubActiveProfilePreset(t, tc.profile)
			live := newLiveSession(t, setupPresetServer(t, tc.global), "sess_live", tc.spec, tc.mode)
			// The cold catalogue has no graph, so its exploration budget
			// line names no repository size; the daemon's list replaces it at
			// handoff. Compare everything else.
			want := json.RawMessage(coldBudgetSize.ReplaceAll(live.result(t, list)["tools"], nil))

			got := coldStartAnswer(t, NewColdStartCatalog(tc.spec, tc.mode, tc.global), list)["tools"]
			require.JSONEq(t, string(want), string(got))

			tools, instructions := ColdStartSurface(tc.spec, tc.mode, tc.global)
			encoded, err := json.Marshal(tools)
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(encoded))
			require.True(t, strings.HasSuffix(instructions, ColdStartInstructionsSuffix))
		})
	}
}

// The cold initialize answers like a live server: the negotiated version,
// the same capabilities and server identity, and the live server's
// guidance for the session's surface followed by the cold-start suffix. The
// listen filter the proxy establishes is the one those capabilities allow.
func TestColdStartInitializeMatchesDaemonCapabilities(t *testing.T) {
	clearClientToolEnv(t)
	stubActiveProfilePreset(t, "")
	global := ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-host","version":"1.0"}}}`
	for _, spec := range []string{"", "core"} {
		t.Run("spec="+spec, func(t *testing.T) {
			live := newLiveSession(t, setupPresetServer(t, global), "sess_live", spec, "")
			want := live.result(t, initialize)
			got := coldStartAnswer(t, NewColdStartCatalog(spec, "", global), initialize)

			for _, field := range []string{"protocolVersion", "capabilities", "serverInfo"} {
				require.JSONEq(t, string(want[field]), string(got[field]), field)
			}
			var instructions string
			require.NoError(t, json.Unmarshal(got["instructions"], &instructions))
			base := instructionsBase(live.srv.effectiveSessionPolicy(live.context()))
			require.Equal(t, base+"\n\n"+ColdStartInstructionsSuffix, instructions)

			var capabilities mcpgo.ServerCapabilities
			require.NoError(t, json.Unmarshal(want["capabilities"], &capabilities))
			everything := mcpgo.SubscriptionFilter{
				ToolsListChanged:      true,
				PromptsListChanged:    true,
				ResourcesListChanged:  true,
				ResourceSubscriptions: []string{"gortex://stats"},
			}
			allowed := ColdStartSubscriptions(everything)
			require.Equal(t, capabilities.Tools != nil && capabilities.Tools.ListChanged, allowed.ToolsListChanged)
			require.Equal(t, capabilities.Prompts != nil && capabilities.Prompts.ListChanged, allowed.PromptsListChanged)
			require.Equal(t, capabilities.Resources != nil && capabilities.Resources.ListChanged, allowed.ResourcesListChanged)
			require.Equal(t, capabilities.Resources != nil && capabilities.Resources.Subscribe, len(allowed.ResourceSubscriptions) == 1)
		})
	}
}

// modernTestMeta is the _meta every 2026-07-28 request carries.
const modernTestMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"test-host","version":"1.0"}}`

// A 2026-07-28 host that discovers the server before the daemon connects
// gets what a live server sends: the same supported versions and
// capabilities, the session's guidance plus the cold-start line, and ttlMs 0
// so it discovers again once the daemon is back. Its cold tools/list is
// marked stale the same way.
func TestColdStartDiscoverMatchesDaemon(t *testing.T) {
	clearClientToolEnv(t)
	stubActiveProfilePreset(t, "")
	global := ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}
	discover := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + modernTestMeta + `}}`

	live := newLiveSession(t, setupPresetServer(t, global), "sess_live", "", "")
	want := live.result(t, discover)
	catalog := NewColdStartCatalog("", "", global)
	got := coldStartAnswer(t, catalog, discover)

	for _, field := range []string{"supportedVersions", "capabilities"} {
		require.JSONEq(t, string(want[field]), string(got[field]), field)
	}
	var instructions string
	require.NoError(t, json.Unmarshal(got["instructions"], &instructions))
	base := instructionsBase(live.srv.effectiveSessionPolicy(live.context()))
	require.Equal(t, base+"\n\n"+ColdStartInstructionsSuffix, instructions)
	require.JSONEq(t, "0", string(got["ttlMs"]))

	list := coldStartAnswer(t, catalog, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{`+modernTestMeta+`}}`)
	require.JSONEq(t, "0", string(list["ttlMs"]))
	require.NotEmpty(t, list["tools"])
}
