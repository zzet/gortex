package mcp

import (
	"context"
	"encoding/json"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

// The capabilities NewServer declares. The stdio proxy's cold start reports
// the same values, so they are named once here.
const (
	// serverToolsListChanged: tools_search promotes deferred tools and a
	// planning-mode flip re-filters the surface; both send list_changed.
	serverToolsListChanged = true
	// serverResourcesSubscribe: clients may subscribe to bootstrap resources
	// and receive notifications/resources/updated after each re-warm.
	serverResourcesSubscribe = true
	// serverResourcesListChanged: the resource set is static for the
	// server's lifetime.
	serverResourcesListChanged = false
	// serverPromptsListChanged: prompts are registered once at startup,
	// which declares the prompts capability without listChanged.
	serverPromptsListChanged = false
)

// coldStartSessionID names the single session of a ColdStartCatalog.
const coldStartSessionID = "gortex-cold-start"

// ColdStartInstructionsSuffix is appended to the instructions the stdio proxy
// serves while the daemon is unavailable. An initialize-era host keeps these
// instructions for the whole session, so the line must stay true once the
// daemon connects.
const ColdStartInstructionsSuffix = "Gortex started without its daemon. A tool call that fails with -32098 means the daemon is starting or unavailable; retry it, and re-read the tool list on notifications/tools/list_changed."

// ColdStartCatalog answers the metadata requests of one MCP client session
// while no daemon is connected: initialize, server/discover, tools/list,
// resources/list, resources/templates/list and prompts/list. It runs a server
// without a store, as the daemon does while its store opens, so the tool
// definitions, capabilities and supported protocol versions are the ones a
// live server sends. Only the instructions differ: they say the daemon is not
// connected yet.
//
// A catalogue is meant for one goroutine at a time.
type ColdStartCatalog struct {
	srv  *Server
	spec string
	mode string
}

// NewColdStartCatalog builds the catalogue for a session that forwarded spec
// and mode (GORTEX_TOOLS / --tools), on a server whose operator tool policy is
// global.
func NewColdStartCatalog(spec, mode string, global ToolPolicyConfig) *ColdStartCatalog {
	policy := global
	srv := NewServer(nil, nil, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ToolPolicy: &policy})
	// Notifications from the catalogue have nowhere to go: the proxy sends
	// its own once the daemon connects.
	_ = srv.ConnectSession(coldStartSessionID, func([]byte) error { return nil })
	return &ColdStartCatalog{srv: srv, spec: spec, mode: mode}
}

// coldStartMethods are the requests a ColdStartCatalog answers.
var coldStartMethods = map[string]bool{
	"initialize":               true,
	"server/discover":          true,
	"tools/list":               true,
	"resources/list":           true,
	"resources/templates/list": true,
	"prompts/list":             true,
}

// Close stops the catalogue's session and its notification pump, so a
// dropped catalogue can be collected. The catalogue must not be used after.
func (c *ColdStartCatalog) Close() {
	if c == nil || c.srv == nil {
		return
	}
	c.srv.DisconnectSession(coldStartSessionID)
}

// ColdStartMethod reports whether a ColdStartCatalog answers method.
func ColdStartMethod(method string) bool { return coldStartMethods[method] }

// Answer returns the catalogue's reply to one host request, without a
// trailing newline. ok is false for a method the catalogue does not answer.
// The initialize and server/discover results carry the cold-start
// instructions, and every cacheable result of a 2026-07-28 request carries
// ttlMs 0, so the host fetches it again once the daemon is back.
func (c *ColdStartCatalog) Answer(frame []byte) (reply []byte, ok bool) {
	if c == nil || c.srv == nil {
		return nil, false
	}
	var peek struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &peek) != nil || !coldStartMethods[peek.Method] {
		return nil, false
	}
	name, version := peek.Params.ClientInfo.Name, peek.Params.ClientInfo.Version
	if raw, has := peek.Params.Meta[mcpgo.MetaKeyClientInfo]; has && name == "" && version == "" {
		var info struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if json.Unmarshal(raw, &info) == nil {
			name, version = info.Name, info.Version
		}
	}
	modern := false
	if raw, has := peek.Params.Meta[mcpgo.MetaKeyProtocolVersion]; has {
		var protocol string
		modern = json.Unmarshal(raw, &protocol) == nil && mcpgo.IsModernProtocol(protocol)
	}

	ctx := c.context()
	c.srv.NoteSessionToolPolicy(coldStartSessionID, c.spec, c.mode)
	c.srv.NoteSessionClient(coldStartSessionID, name, version)
	response := c.srv.MCPServer().HandleMessage(ctx, json.RawMessage(frame))
	if response == nil {
		return nil, false
	}
	out, err := json.Marshal(response)
	if err != nil {
		return nil, false
	}
	return rewriteColdStartResult(out, peek.Method, modern, c.instructions(ctx)), true
}

// context is the request context the daemon gives a client connection's
// frames, for the catalogue's one session.
func (c *ColdStartCatalog) context() context.Context {
	ctx := WithClientConnection(WithSessionID(context.Background(), coldStartSessionID))
	return c.srv.WithClientSession(ctx, coldStartSessionID)
}

// instructions are the guidance a live server gives this session's tool
// surface, followed by the cold-start suffix.
func (c *ColdStartCatalog) instructions(ctx context.Context) string {
	return instructionsBase(c.srv.effectiveSessionPolicy(ctx)) + "\n\n" + ColdStartInstructionsSuffix
}

// rewriteColdStartResult puts the cold-start instructions on an initialize or
// server/discover result and ttlMs 0 on the result of a 2026-07-28 request.
// An error response is returned unchanged.
func rewriteColdStartResult(out []byte, method string, modern bool, instructions string) []byte {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(out, &envelope) != nil {
		return out
	}
	rawResult, has := envelope["result"]
	if !has {
		return out
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(rawResult, &result) != nil || result == nil {
		return out
	}
	if method == "initialize" || method == "server/discover" {
		encoded, err := json.Marshal(instructions)
		if err != nil {
			return out
		}
		result["instructions"] = encoded
	}
	if modern || method == "server/discover" {
		result["ttlMs"] = json.RawMessage("0")
	}
	rewritten, err := json.Marshal(result)
	if err != nil {
		return out
	}
	envelope["result"] = rewritten
	updated, err := json.Marshal(envelope)
	if err != nil {
		return out
	}
	return updated
}

// ColdStartSurface returns the tools/list and instructions a new session that
// forwarded spec and mode gets from a server whose operator tool policy is
// global, built the same way as a ColdStartCatalog.
func ColdStartSurface(spec, mode string, global ToolPolicyConfig) (tools []mcpgo.Tool, instructions string) {
	catalog := NewColdStartCatalog(spec, mode, global)
	reply, ok := catalog.Answer([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	instructions = catalog.instructions(catalog.context())
	if !ok {
		return nil, instructions
	}
	var parsed struct {
		Result struct {
			Tools []mcpgo.Tool `json:"tools"`
		} `json:"result"`
	}
	if json.Unmarshal(reply, &parsed) != nil {
		return nil, instructions
	}
	return parsed.Result.Tools, instructions
}

// ColdStartSubscriptions is the part of a subscriptions/listen filter a
// server establishes: the requested notification types its capabilities can
// serve, as mcp-go intersects them. The stdio proxy acknowledges a listen
// with it while the daemon is unavailable.
func ColdStartSubscriptions(want mcpgo.SubscriptionFilter) mcpgo.SubscriptionFilter {
	var allowed mcpgo.SubscriptionFilter
	allowed.ToolsListChanged = want.ToolsListChanged && serverToolsListChanged
	allowed.PromptsListChanged = want.PromptsListChanged && serverPromptsListChanged
	allowed.ResourcesListChanged = want.ResourcesListChanged && serverResourcesListChanged
	if len(want.ResourceSubscriptions) > 0 && serverResourcesSubscribe {
		allowed.ResourceSubscriptions = append([]string(nil), want.ResourceSubscriptions...)
	}
	return allowed
}
