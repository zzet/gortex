package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

// The public side of change records: session(operation:"change"). It parses
// and checks a call, runs one operation of change_session_run.go and hands the
// report to change_session_report.go.

const changeToolName = "change_session"

// changeAction is one action and the arguments it takes. The handler, the
// published schema and its examples all come from this table.
type changeAction struct {
	name     string
	required []string
	optional []string
	summary  string
	example  map[string]any
}

var changeActions = []changeAction{
	{
		name: "begin", required: []string{"intent"}, optional: []string{"repo", "file", "symbols", "proposals"},
		summary: "Before editing: record the working copy and check what the plan affects.",
		example: map[string]any{"action": "begin", "intent": "Require an origin when publishing a ledger entry",
			"proposals": []any{map[string]any{"symbol": "Registry::publish", "signature": "fn publish(&self, entry: Entry, origin: Origin)"}}},
	},
	{
		name: "validate", required: []string{"scope"}, optional: []string{"base_ref", "repo"},
		summary: "Check an existing diff in one call, whoever made it.",
		example: map[string]any{"action": "validate", "scope": "all"},
	},
	{
		name: "refresh", required: []string{"change_id"}, optional: []string{"file", "symbols", "proposals"},
		summary: "Compare a planned change with its baseline without closing it. New targets or proposals replace the old ones.",
		example: map[string]any{"action": "refresh", "change_id": "<change_id>", "symbols": []any{"<symbol id>"}},
	},
	{
		name: "finish", required: []string{"change_id"},
		summary: "After editing: validate what changed since begin, or continue a partial validate.",
		example: map[string]any{"action": "finish", "change_id": "<change_id>"},
	},
	{
		name: "status", optional: []string{"change_id", "cursor"},
		summary: "Read a record's last report or its next page without checking anything. Without change_id: list this session's records.",
		example: map[string]any{"action": "status", "change_id": "<change_id>", "cursor": "<next_cursor>"},
	},
	{
		name: "discard", required: []string{"change_id"},
		summary: "Drop a record. No file is touched.",
		example: map[string]any{"action": "discard", "change_id": "<change_id>"},
	},
}

// changeShapingArgs select how an answer is written, not what it says.
var changeShapingArgs = []string{"compact", "format", "max_bytes", "max_tokens"}

// changeComposedTools are the tools whose checks every report contains.
var changeComposedTools = []string{
	"detect_changes", "explain_change_impact", "get_test_targets", "check_guards", "change_contract", "verify_change",
}

func (s *Server) registerChangeSessionTool() {
	s.addTool(mcp.NewTool(changeToolName,
		mcp.WithDescription("Check a code change: validate an existing Git diff in one call, or begin a planned change before editing and finish it afterwards. "+
			"The report has a verdict, affected code, tests to run and the coverage of every check; nothing is compiled or executed. "+
			"The record belongs to this MCP session and is kept for 30 idle minutes."),
		mcp.WithString("action", mcp.Required(), mcp.Enum(changeActionNames()...),
			mcp.Description("begin | validate | refresh | finish | status | discard")),
		mcp.WithString("change_id", mcp.Description("Record to refresh, finish, read or discard; returned by begin and validate.")),
		mcp.WithString("intent", mcp.Description("begin: what the change is for. Without targets it only suggests candidates.")),
		mcp.WithString("repo", mcp.Description("begin, validate: repository prefix or path. Defaults to the session's repository.")),
		mcp.WithString("file", mcp.Description("begin, refresh: one file whose declarations are the targets. Not together with symbols.")),
		mcp.WithArray("symbols", mcp.Description("begin, refresh: symbol ids or unique names that will change."), mcp.WithStringItems()),
		mcp.WithArray("proposals", mcp.Description("begin, refresh: intended signatures, checked against today's callers and implementors."),
			mcp.Items(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"symbol":    map[string]any{"type": "string"},
					"signature": map[string]any{"type": "string"},
				},
				"required": []string{"symbol", "signature"}, "additionalProperties": false,
			})),
		mcp.WithString("scope", mcp.Enum("all", "unstaged", "staged", "compare"),
			mcp.Description("validate: the diff to check.")),
		mcp.WithString("base_ref", mcp.Description("validate with scope compare: the ref to compare with.")),
		mcp.WithString("cursor", mcp.Description("status: next_cursor of an earlier page of the same report.")),
		withCompactParam(),
	), s.handleChangeSession)
}

func changeActionNames() []string {
	names := make([]string, len(changeActions))
	for i, action := range changeActions {
		names[i] = action.name
	}
	return names
}

// changeArgumentSchemas returns the exact argument object of each action.
// validate has two, because base_ref belongs to one scope only.
func changeArgumentSchemas() []map[string]any {
	var out []map[string]any
	branch := func(a changeAction, required, optional []string, fixed map[string]any) {
		properties := map[string]any{"action": map[string]any{"const": a.name}}
		for _, field := range slices.Concat(required, optional, changeShapingArgs) {
			properties[field] = map[string]any{}
		}
		maps.Copy(properties, fixed)
		schema := map[string]any{"type": "object", "description": a.summary, "properties": properties,
			"required": append([]string{"action"}, required...), "additionalProperties": false}
		if slices.Contains(optional, "symbols") {
			schema["not"] = map[string]any{"required": []string{"file", "symbols"}}
		}
		if slices.Contains(optional, "cursor") {
			schema["dependentRequired"] = map[string]any{"cursor": []string{"change_id"}}
		}
		out = append(out, schema)
	}
	for _, a := range changeActions {
		if a.name != "validate" {
			branch(a, a.required, a.optional, nil)
			continue
		}
		branch(a, []string{"scope"}, []string{"repo"}, map[string]any{"scope": map[string]any{"enum": []string{"all", "unstaged", "staged"}}})
		branch(a, []string{"scope", "base_ref"}, []string{"repo"}, map[string]any{"scope": map[string]any{"const": "compare"}})
	}
	return out
}

// changeExamples returns one complete request per action.
func changeExamples() []map[string]any {
	out := make([]map[string]any, len(changeActions))
	for i, action := range changeActions {
		out[i] = map[string]any{"operation": "change", "arguments": action.example}
	}
	return out
}

// changeCall is a parsed call.
type changeCall struct {
	action  string
	id      string
	intent  string
	repo    string
	scope   string
	baseRef string
	cursor  string
	anchors changeAnchors
}

// unbound says that the call reads no working copy: it only touches the
// session's own list of records.
func (c changeCall) unbound() bool {
	return c.action == "discard" || c.action == "status" && c.id == ""
}

func changeArgError(format string, args ...any) error {
	return &changeError{changeInvalid, fmt.Sprintf(format, args...),
		`see capabilities(domain:"session", operation:"change", detail:"schema")`}
}

// changeArgGiven treats an empty value as an argument that was not given, as
// clients send that fill in every field.
func changeArgGiven(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	}
	return true
}

// parseChangeCall refuses every argument the action does not take, so that no
// selector is silently ignored.
func parseChangeCall(args map[string]any) (changeCall, error) {
	name, _ := args["action"].(string)
	c := changeCall{action: strings.ToLower(strings.TrimSpace(name))}
	i := slices.IndexFunc(changeActions, func(a changeAction) bool { return a.name == c.action })
	if i < 0 {
		return c, changeArgError("action must be one of %s", strings.Join(changeActionNames(), ", "))
	}
	action := changeActions[i]
	for _, field := range sortedFacadeMapKeys(args) {
		if field == "action" || slices.Contains(changeShapingArgs, field) || !changeArgGiven(args[field]) {
			continue
		}
		if !slices.Contains(action.required, field) && !slices.Contains(action.optional, field) {
			return c, changeArgError("%s does not take %q", c.action, field)
		}
	}
	for _, field := range action.required {
		if !changeArgGiven(args[field]) {
			return c, changeArgError("%s needs %s", c.action, field)
		}
	}
	for field, into := range map[string]*string{"change_id": &c.id, "intent": &c.intent, "repo": &c.repo, "scope": &c.scope,
		"base_ref": &c.baseRef, "cursor": &c.cursor, "file": &c.anchors.File} {
		if !changeArgGiven(args[field]) {
			continue
		}
		text, ok := args[field].(string)
		if !ok {
			return c, changeArgError("%s must be a string", field)
		}
		*into = strings.TrimSpace(text)
	}
	if c.cursor != "" && c.id == "" {
		return c, changeArgError("a cursor needs the change_id it was returned with")
	}
	if format, _ := args["format"].(string); format != "" && format != "json" {
		return c, changeArgError("the report is JSON, or text with compact:true, not %q", format)
	}
	if changeArgGiven(args["symbols"]) {
		if text, scalar := args["symbols"].(string); scalar && !strings.HasPrefix(strings.TrimSpace(text), "[") {
			c.anchors.Symbols = []string{strings.TrimSpace(text)}
		} else if ids, ok := parseBatchSymbolIDs(args["symbols"]); ok {
			c.anchors.Symbols = ids
		} else {
			return c, changeArgError("symbols must be a list of symbol ids or names")
		}
	}
	if changeArgGiven(args["proposals"]) {
		raw, err := json.Marshal(args["proposals"])
		if err != nil {
			return c, err
		}
		var proposals []map[string]string
		if json.Unmarshal(raw, &proposals) != nil {
			return c, changeArgError("proposals must be a list of {symbol, signature}")
		}
		for _, p := range proposals {
			for field := range p {
				if field != "symbol" && field != "signature" {
					return c, changeArgError("a proposal has no field %q", field)
				}
			}
			c.anchors.Proposals = append(c.anchors.Proposals, changeProposalInput{Symbol: p["symbol"], Signature: p["signature"]})
		}
	}
	return c, nil
}

// changeToolBlocked reports whether the session's tool policy blocks a tool,
// by the rule the compact surface applies to its own operations.
func (s *Server) changeToolBlocked(ctx context.Context, tool string) bool {
	return s.facadeOperationBlocked(ctx, facadeOperationSpec{Legacy: tool})
}

func (s *Server) handleChangeSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	call, err := parseChangeCall(req.GetArguments())
	if err != nil {
		return changeErrorResult(ctx, call.id, err)
	}
	if !call.unbound() {
		// A report must not show through this operation what its own tools
		// would refuse to show.
		for _, tool := range changeComposedTools {
			if s.changeToolBlocked(ctx, tool) {
				return NewStructuredErrorResult(StructuredError{
					ErrorCode: ErrCodeToolBlockedByMode,
					Message:   fmt.Sprintf("a change report contains the checks of %q, which the tool policy blocks in this session", tool),
					Data:      map[string]any{"tool": changeToolName, "action": call.action, "blocked_tool": tool},
				}), nil
			}
		}
	}
	out := changeOutput{owner: SessionIDFromContext(ctx), budget: effectiveBudget(req), compact: isCompact(req) && !explicitJSONRequested(req)}
	if out.budget > 0 {
		out.budget = max(1, out.budget-changeRiderReserve(ctx, out.compact))
	}
	var report *changeReport
	switch call.action {
	case "begin":
		report, err = s.changeBegin(ctx, call.intent, call.repo, call.anchors)
	case "validate":
		report, err = s.changeValidate(ctx, call.repo, call.scope, call.baseRef)
	case "refresh":
		report, err = s.changeRefresh(ctx, call.id, call.anchors)
	case "finish":
		report, err = s.changeFinish(ctx, call.id)
	case "status":
		if call.id == "" {
			records, listErr := s.changeList(ctx)
			if listErr != nil {
				return changeErrorResult(ctx, "", listErr)
			}
			return out.list(records)
		}
		report, err = s.changeStatus(ctx, call.id)
	case "discard":
		if err := s.changeDiscard(ctx, call.id); err != nil {
			return changeErrorResult(ctx, call.id, err)
		}
		return out.discarded(call.id)
	}
	if err != nil {
		return changeErrorResult(ctx, call.id, err)
	}
	return out.page(report, call.cursor)
}

// changeErrorResult turns a refusal into a structured error. A cancelled call
// stays an error of the call.
func changeErrorResult(ctx context.Context, id string, err error) (*mcp.CallToolResult, error) {
	var refusal *changeError
	if !errors.As(err, &refusal) {
		if ctx.Err() != nil {
			return nil, err
		}
		if errors.Is(err, analysis.ErrNotInWorkTree) {
			return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeNotGitRepository,
				Message: "a change record compares a Git working copy, and Git found none here"}), nil
		}
		return mcp.NewToolResultError(err.Error()), nil
	}
	data := map[string]any{"recovery": refusal.Recovery}
	if id != "" {
		data["change_id"] = id
	}
	return NewStructuredErrorResult(StructuredError{ErrorCode: ErrorCode(refusal.Reason), Message: refusal.Message,
		Retriable: refusal.Reason == changeBusy, Data: data}), nil
}

// changeRequestCall reads a request before dispatch, through either surface.
func (s *Server) changeRequestCall(req mcp.CallToolRequest) (changeCall, error) {
	return parseChangeCall(s.normalizeFacadeFitRequest(req).GetArguments())
}

// changeView is how a change_session request selects what it reads.
type changeView struct {
	selector graphview.Selector
	// root, when set, is the directory an automatic selection starts from in
	// place of the session's own.
	root string
	// unbound says that the request reads no working copy and needs no view.
	unbound bool
}

// from returns the context to select the view with. Only the selection may use
// it: what the session may read still follows from the session's directory.
func (v changeView) from(ctx context.Context) context.Context {
	if v.root == "" || SessionCWDFromContext(ctx) == "" {
		return ctx
	}
	return WithSessionCWD(ctx, v.root)
}

// changeRequestView decides which view a change_session request reads. A call
// that names a record and no view reads the record's own checkout, wherever
// the session is now; this does not change the routing of any other call.
// Invalid arguments are left to the handler.
func (s *Server) changeRequestView(ctx context.Context, req mcp.CallToolRequest, selector graphview.Selector) (changeView, error) {
	view := changeView{selector: selector}
	call, err := s.changeRequestCall(req)
	if err != nil {
		view.unbound = true
		return view, nil
	}
	if call.unbound() {
		view.unbound = true
		if selector.Kind != graphview.SelectorAuto {
			return view, changeArgError("%s reads no working copy and takes no view", call.action)
		}
		return view, nil
	}
	if call.id == "" {
		return view, nil
	}
	owner, err := changeOwner(ctx)
	if err != nil {
		view.unbound = true
		return view, nil
	}
	binding, known := s.changes.binding(owner, call.id)
	switch {
	case !known:
		view.unbound = true
	case binding.CheckoutID != "":
		if selector.Kind == graphview.SelectorAuto {
			view.selector = graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: binding.CheckoutID}
		}
	case selector.Kind == graphview.SelectorAuto || s.selectsCheckoutAt(ctx, selector, binding.Root):
		// The record was made in a checkout that is read from the indexed
		// graph, not through a view of its own. Select it the same way again.
		view.selector, view.root = graphview.Selector{Kind: graphview.SelectorAuto}, binding.Root
	}
	return view, nil
}

// selectsCheckoutAt reports whether a selector names the checkout at root.
func (s *Server) selectsCheckoutAt(ctx context.Context, selector graphview.Selector, root string) bool {
	if selector.Kind != graphview.SelectorWorktree || s.materializer == nil || s.materializer.Catalog == nil {
		return false
	}
	checkout, err := s.registeredWorktreeSelector(ctx, selector)
	return err == nil && pathkey.SamePathIdentity(checkout.RootPath, root)
}

// binding returns the working copy a record belongs to. It does not extend the
// record's lifetime.
func (cs *changeStore) binding(owner, id string) (changeBinding, bool) {
	for _, record := range cs.list(owner) {
		if record.ID != id {
			continue
		}
		var state struct {
			Binding changeBinding `json:"binding"`
		}
		err := json.Unmarshal(record.state, &state)
		return state.Binding, err == nil
	}
	return changeBinding{}, false
}
