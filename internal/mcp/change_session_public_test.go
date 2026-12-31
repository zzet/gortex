//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// changeClient calls session(operation:"change") the way a client does: as a
// tools/call frame through the registered facade.
type changeClient struct {
	t   *testing.T
	s   *Server
	ctx context.Context
	seq int
}

func newChangeClient(t *testing.T, s *Server, ctx context.Context) *changeClient {
	t.Helper()
	frame := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"integration-harness","version":"1.0"}}}`)
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, frame))
	return &changeClient{t: t, s: s, ctx: ctx, seq: 1}
}

func (c *changeClient) callIn(ctx context.Context, name string, arguments map[string]any) *mcplib.CallToolResult {
	c.t.Helper()
	c.seq++
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.seq, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": arguments}})
	require.NoError(c.t, err)
	raw, err := json.Marshal(c.s.MCPServer().HandleMessage(ctx, frame))
	require.NoError(c.t, err)
	var envelope struct {
		Error  any                    `json:"error"`
		Result *mcplib.CallToolResult `json:"result"`
	}
	require.NoError(c.t, json.Unmarshal(raw, &envelope))
	require.Nil(c.t, envelope.Error, "%s", raw)
	require.NotNil(c.t, envelope.Result)
	return envelope.Result
}

func (c *changeClient) call(name string, arguments map[string]any) *mcplib.CallToolResult {
	c.t.Helper()
	return c.callIn(c.ctx, name, arguments)
}

func (c *changeClient) change(arguments map[string]any) *mcplib.CallToolResult {
	c.t.Helper()
	return c.call("session", map[string]any{"operation": "change", "arguments": arguments})
}

// changePageJSON is a page as a client reads it.
type changePageJSON struct {
	ID       string `json:"change_id"`
	Revision int    `json:"revision"`
	Saved    bool   `json:"saved"`
	Closed   bool   `json:"closed"`
	Verdict  string `json:"verdict"`
	Complete bool   `json:"complete"`
	Mode     string `json:"mode"`
	Findings struct {
		Total  int            `json:"total"`
		Errors int            `json:"errors"`
		First  []changeReason `json:"first"`
	} `json:"findings"`
	Counts   map[string]int `json:"counts"`
	Coverage []struct {
		Check string `json:"check"`
		State string `json:"state"`
		Items int    `json:"items"`
	} `json:"coverage"`
	CompilerAndTests string                       `json:"compiler_and_tests"`
	NextAction       string                       `json:"next_action"`
	Evidence         map[string][]json.RawMessage `json:"evidence"`
	HasMore          bool                         `json:"has_more"`
	NextCursor       string                       `json:"next_cursor"`
}

func (p changePageJSON) has(section, text string) bool {
	return slices.ContainsFunc(p.Evidence[section], func(row json.RawMessage) bool { return strings.Contains(string(row), text) })
}

func (c *changeClient) report(arguments map[string]any) changePageJSON {
	c.t.Helper()
	return decodeChangePage(c.t, c.change(arguments))
}

func decodeChangePage(t *testing.T, result *mcplib.CallToolResult) changePageJSON {
	t.Helper()
	text := toolResultText(result)
	require.False(t, result.IsError, text)
	var page changePageJSON
	require.NoError(t, json.Unmarshal([]byte(text), &page), text)
	return page
}

func (c *changeClient) refused(result *mcplib.CallToolResult, code string) map[string]any {
	c.t.Helper()
	text := toolResultText(result)
	require.True(c.t, result.IsError, text)
	var refusal struct {
		Code string         `json:"error_code"`
		Data map[string]any `json:"data"`
	}
	require.NoError(c.t, json.Unmarshal([]byte(text), &refusal), text)
	require.Equal(c.t, code, refusal.Code, text)
	return refusal.Data
}

// all reads every page of a saved report within a byte budget.
func (c *changeClient) all(id string, budget int) (first changePageJSON, evidence map[string][]json.RawMessage, pages int) {
	c.t.Helper()
	evidence = map[string][]json.RawMessage{}
	arguments := map[string]any{"action": "status", "change_id": id, "max_bytes": budget}
	for {
		result := c.change(arguments)
		page := decodeChangePage(c.t, result)
		if budget > 0 {
			require.LessOrEqual(c.t, len(toolResultText(result)), budget)
		}
		if pages++; pages == 1 {
			first = page
		}
		for section, rows := range page.Evidence {
			evidence[section] = append(evidence[section], rows...)
		}
		if !page.HasMore {
			require.Empty(c.t, page.NextCursor)
			return first, evidence, pages
		}
		arguments["cursor"] = page.NextCursor
	}
}

func TestChangeToolValidatesAnExternalEditInOneCall(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a + 1 }\n")
	f.publish("target.go")
	c := newChangeClient(t, f.s, f.ctx)

	page := c.report(map[string]any{"action": "validate", "scope": "all"})
	require.Equal(t, "diff", page.Mode)
	require.True(t, page.Complete, "%+v", page)
	require.True(t, page.Closed)
	require.Equal(t, 1, page.Counts["files"])
	require.True(t, page.has("changed_symbols", "Target"))
	require.True(t, page.has("observed_dependents", "User"))
	require.Equal(t, "not_run", page.CompilerAndTests)
	require.Contains(t, page.NextAction, "external checks")

	again := c.report(map[string]any{"action": "finish", "change_id": page.ID})
	require.True(t, again.Saved)
	require.Equal(t, page.Revision, again.Revision)
}

func TestChangeToolBeginAndFinishAroundEdits(t *testing.T) {
	const wider = "package p\n\nfunc Target(a int, b string) int { return a }\n"
	for name, edit := range map[string]func(*testing.T, *changeFixture, *changeClient){
		"external": func(_ *testing.T, f *changeFixture, _ *changeClient) {
			f.write("target.go", wider)
			f.publish("target.go")
		},
		"gortex": func(t *testing.T, f *changeFixture, c *changeClient) {
			result := c.call("edit", map[string]any{"operation": "file", "target": map[string]any{"file": "target.go"},
				"match": "func Target(a int) int", "replacement": "func Target(a int, b string) int"})
			require.False(t, result.IsError, toolResultText(result))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChangeFixture(t)
			c := newChangeClient(t, f.s, f.ctx)
			begun := c.report(map[string]any{"action": "begin", "intent": "give Target a label",
				"proposals": []any{map[string]any{"symbol": "Target", "signature": "func Target(a int, b string) int"}}})
			require.Equal(t, "planned", begun.Mode)
			require.False(t, begun.Closed)
			require.Equal(t, "warn", begun.Verdict)
			require.True(t, begun.has("proposal_sites", `"state":"conflict"`), "%+v", begun)
			require.Contains(t, begun.NextAction, "finish")

			edit(t, f, c)
			var done changePageJSON
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				done = c.report(map[string]any{"action": "finish", "change_id": begun.ID})
				if done.Closed || time.Now().After(deadline) {
					break
				}
			}
			require.True(t, done.Closed, "%+v", done)
			require.True(t, done.has("proposals", `"outcome":"matches"`), "%+v", done)
			require.True(t, done.has("proposal_sites", `"state":"untouched"`), "%+v", done)
			require.Equal(t, "warn", done.Verdict)
			require.Equal(t, "not_run", done.CompilerAndTests)
		})
	}
}

func TestChangeToolChangesNoOtherSessionState(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	started := c.call("session", map[string]any{"operation": "workflow", "arguments": map[string]any{"action": "start"}})
	require.False(t, started.IsError, toolResultText(started))
	phase := func() string {
		return toolResultText(c.call("session", map[string]any{"operation": "workflow", "arguments": map[string]any{"action": "status"}}))
	}
	before := phase()

	// Session state is not an edit: a phase that forbids edits, and planning
	// mode, still allow a record.
	id := c.report(map[string]any{"action": "begin", "intent": "x", "symbols": []any{"Target"}}).ID
	planning := c.call("session", map[string]any{"operation": "planning_mode", "arguments": map[string]any{"mode": "planning"}})
	require.False(t, planning.IsError, toolResultText(planning))
	require.Equal(t, id, c.report(map[string]any{"action": "refresh", "change_id": id}).ID)
	c.report(map[string]any{"action": "finish", "change_id": id})

	require.Equal(t, before, phase())
	memories := toolResultText(c.call("recall", map[string]any{"operation": "memories"}))
	require.NotContains(t, memories, "risk", "no acknowledgement may be stored")

	// A record changes nothing about the stateless operations, and naming one
	// there selects nothing.
	detect := func(options map[string]any, wantIgnored string) map[string]any {
		result := c.call("change", map[string]any{"operation": "detect", "options": options})
		require.False(t, result.IsError, toolResultText(result))
		text := toolResultText(result)
		var body map[string]any
		decoder := json.NewDecoder(strings.NewReader(text))
		require.NoError(t, decoder.Decode(&body))
		rider := text[decoder.InputOffset():]
		if wantIgnored == "" {
			require.Empty(t, strings.TrimSpace(rider))
		} else {
			require.Contains(t, rider, "_ignored_options: "+wantIgnored+" ")
		}
		require.NotContains(t, body, "change_id")
		delete(body, "timings_ms")
		delete(body, "barrier_wait_ms")
		return body
	}
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a + 1 }\n")
	f.publish("target.go")
	require.Equal(t, detect(map[string]any{}, ""), detect(map[string]any{"change_id": id}, "options.change_id"))
}

func TestChangeToolRefusesConflictingArguments(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	id := c.report(map[string]any{"action": "begin", "intent": "x", "symbols": []any{"Target"}}).ID
	for name, tc := range map[string]struct {
		code      string
		arguments map[string]any
	}{
		"no action":             {"invalid_argument", map[string]any{}},
		"unknown action":        {"invalid_argument", map[string]any{"action": "commit"}},
		"begin without intent":  {"invalid_argument", map[string]any{"action": "begin"}},
		"begin with id":         {"invalid_argument", map[string]any{"action": "begin", "intent": "x", "change_id": id}},
		"file and symbols":      {"invalid_argument", map[string]any{"action": "begin", "intent": "x", "file": "target.go", "symbols": []any{"Target"}}},
		"validate with intent":  {"invalid_argument", map[string]any{"action": "validate", "scope": "all", "intent": "x"}},
		"validate with symbols": {"invalid_argument", map[string]any{"action": "validate", "scope": "all", "symbols": []any{"Target"}}},
		"validate no scope":     {"invalid_argument", map[string]any{"action": "validate"}},
		"base without compare":  {"invalid_argument", map[string]any{"action": "validate", "scope": "all", "base_ref": "main"}},
		"compare without base":  {"invalid_argument", map[string]any{"action": "validate", "scope": "compare"}},
		"finish with scope":     {"invalid_argument", map[string]any{"action": "finish", "change_id": id, "scope": "all"}},
		"finish with repo":      {"invalid_argument", map[string]any{"action": "finish", "change_id": id, "repo": "other"}},
		"finish without id":     {"invalid_argument", map[string]any{"action": "finish"}},
		"cursor without id":     {"invalid_argument", map[string]any{"action": "status", "cursor": "abc"}},
		"proposal field":        {"invalid_argument", map[string]any{"action": "refresh", "change_id": id, "proposals": []any{map[string]any{"symbol": "Target", "sig": "x"}}}},
		"other format":          {"invalid_argument", map[string]any{"action": "status", "change_id": id, "format": "toon"}},
		"unknown finish":        {"unknown_change", map[string]any{"action": "finish", "change_id": "cs_0"}},
		"unknown status":        {"unknown_change", map[string]any{"action": "status", "change_id": "cs_0"}},
		"unknown discard":       {"unknown_change", map[string]any{"action": "discard", "change_id": "cs_0"}},
		"malformed cursor":      {"stale_cursor", map[string]any{"action": "status", "change_id": id, "cursor": "abc"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &changeClient{t: t, s: c.s, ctx: c.ctx, seq: 100}
			c.refused(c.change(tc.arguments), tc.code)
		})
	}

	stranger := newChangeClient(t, f.s, WithSessionID(context.Background(), "stranger"))
	stranger.refused(stranger.change(map[string]any{"action": "status", "change_id": id}), "unknown_change")
	require.NotContains(t, toolResultText(stranger.change(map[string]any{"action": "status"})), id)

	listed := toolResultText(c.change(map[string]any{"action": "status"}))
	require.Contains(t, listed, id)
	withView := c.call("session", map[string]any{"operation": "change", "view": map[string]any{"kind": "worktree", "checkout_id": "c"},
		"arguments": map[string]any{"action": "discard", "change_id": id}})
	c.refused(withView, "invalid_argument")
	gone := c.change(map[string]any{"action": "discard", "change_id": id})
	require.False(t, gone.IsError, toolResultText(gone))
	c.refused(c.change(map[string]any{"action": "finish", "change_id": id}), "unknown_change")
}

func TestChangeToolRespectsToolPolicy(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	id := c.report(map[string]any{"action": "begin", "intent": "x", "symbols": []any{"Target"}}).ID

	for _, tool := range changeComposedTools {
		f.s.toolPolicyOperatorDeny = map[string]bool{tool: true}
		for _, arguments := range []map[string]any{
			{"action": "validate", "scope": "all"},
			{"action": "begin", "intent": "x"},
			{"action": "status", "change_id": id},
			{"action": "finish", "change_id": id},
		} {
			data := c.refused(c.change(arguments), "tool_blocked_by_mode")
			require.Equal(t, tool, data["blocked_tool"])
		}
		require.Contains(t, toolResultText(c.change(map[string]any{"action": "status"})), id, "listing shows no evidence")
	}

	f.s.toolPolicyOperatorDeny = map[string]bool{"explore": true}
	page := c.report(map[string]any{"action": "begin", "intent": "change how Target computes"})
	require.Zero(t, page.Counts["candidates"])
	require.False(t, page.Complete)

	f.s.toolPolicyOperatorDeny = map[string]bool{changeToolName: true}
	c.refused(c.change(map[string]any{"action": "status"}), "tool_blocked_by_mode")
}

func TestChangeToolSuggestsButNeverChoosesTargets(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	begun := c.report(map[string]any{"action": "begin", "intent": "change what Target returns"})
	require.Zero(t, begun.Counts["targets"])
	require.Zero(t, begun.Counts["planned_dependents"], "a suggestion is not analyzed")
	require.True(t, begun.has("candidates", "Target"), "%+v", begun)
	require.Contains(t, begun.NextAction, "refresh")
	var first changeCandidate
	require.NoError(t, json.Unmarshal(begun.Evidence["candidates"][0], &first))
	require.NotEmpty(t, first.Evidence)

	confirmed := c.report(map[string]any{"action": "refresh", "change_id": begun.ID, "symbols": []any{"target.go::Target"}})
	require.Equal(t, 1, confirmed.Counts["targets"])
	require.Zero(t, confirmed.Counts["candidates"])
	require.True(t, confirmed.has("planned_dependents", "User"), "%+v", confirmed)

	// Explicit targets are not second-guessed.
	exact := c.report(map[string]any{"action": "begin", "intent": "change what Target returns", "symbols": []any{"Lone"}})
	require.Zero(t, exact.Counts["candidates"])

	// Without targets an edit is neither in the plan nor outside it.
	open := c.report(map[string]any{"action": "begin", "intent": "change what Target returns"})
	f.write("target.go", "package p\n\nfunc Target(a int) int { return a + 1 }\n")
	f.publish("target.go")
	done := c.report(map[string]any{"action": "finish", "change_id": open.ID})
	require.True(t, done.Closed, "%+v", done)
	require.Zero(t, done.Counts["candidates"])
	require.True(t, done.has("files", "target.go"))
	require.False(t, done.has("files", `"plan"`))
}

// The release scenario at a small size: a refusal that belongs to one of many
// files has to be on the first page, and a budget may only change how many
// pages there are.
func TestChangeToolPagesEvidenceNotDecisions(t *testing.T) {
	f := newChangeFixture(t)
	const files = 40
	var names []string
	for i := range files {
		name := fmt.Sprintf("many%02d.go", i)
		f.write(name, fmt.Sprintf("package p\n\nfunc Many%02dA() int { return Target(%d) }\n\nfunc Many%02dB() int { return Many%02dA() }\n", i, i, i, i))
		names = append(names, name)
	}
	f.write("many_test.go", "package p\n\nimport \"testing\"\n\nfunc TestMany(t *testing.T) { Many00B() }\n")
	mustGit(t, f.dir, "add", ".")
	mustGit(t, f.dir, "commit", "-m", "many")
	f.index()
	for i, name := range names {
		f.write(name, fmt.Sprintf("package p\n\nfunc Many%02dA() int { return Target(%d) + 1 }\n\nfunc Many%02dB() int { return Many%02dA() + 1 }\n", i, i, i, i))
	}
	f.publish(names...)
	f.s.guardRules = []config.GuardRule{{Name: "last-needs-lone", Kind: "co-change", Source: "many39.go", Target: "lone.go",
		Severity: "error", Message: "many39 needs lone"}}
	c := newChangeClient(t, f.s, f.ctx)

	small := c.report(map[string]any{"action": "validate", "scope": "all", "max_bytes": 5000})
	require.True(t, small.HasMore)
	require.Equal(t, "refuse", small.Verdict)
	require.Equal(t, 1, small.Findings.Errors)
	require.Equal(t, "error", small.Findings.First[0].Severity)
	require.Contains(t, small.Findings.First[0].Message, "many39")
	require.Equal(t, files, small.Counts["files"])
	require.Equal(t, 2*files, small.Counts["changed_symbols"])
	require.NotEmpty(t, small.Coverage)
	require.NotEmpty(t, small.NextAction)

	whole, everything, pages := c.all(small.ID, 0)
	require.Equal(t, 1, pages)
	first, paged, pages := c.all(small.ID, 5000)
	require.Greater(t, pages, 2)
	require.Equal(t, everything, paged, "paging must neither lose nor repeat a row")
	for _, other := range []changePageJSON{first, small} {
		require.Equal(t, whole.Verdict, other.Verdict)
		require.Equal(t, whole.Complete, other.Complete)
		require.Equal(t, whole.Findings.Total, other.Findings.Total)
		require.Equal(t, whole.Counts, other.Counts)
		require.Equal(t, whole.Coverage, other.Coverage)
		require.Equal(t, whole.NextAction, other.NextAction)
		require.Equal(t, whole.Revision, other.Revision, "reading must not check again")
	}
	for section, count := range whole.Counts {
		require.Len(t, everything[section], count, section)
	}

	// A budget that cannot hold the decisions is an error, not a short report,
	// and the check is not lost.
	data := c.refused(c.change(map[string]any{"action": "validate", "scope": "all", "max_bytes": 300}), "budget_too_small")
	needed := int(data["needed_bytes"].(float64))
	require.Greater(t, needed, 300)
	saved := c.report(map[string]any{"action": "status", "change_id": data["change_id"], "max_bytes": needed + 200})
	require.Equal(t, "refuse", saved.Verdict)

	compact := c.change(map[string]any{"action": "status", "change_id": small.ID, "compact": true, "max_bytes": 5000})
	text := toolResultText(compact)
	require.False(t, compact.IsError, text)
	require.LessOrEqual(t, len(text), 5000)
	require.Contains(t, text, "verdict=refuse")
	require.Contains(t, text, "finding: error")
	require.Contains(t, text, "compiler_and_tests: not_run")
	require.Contains(t, text, "next_action: ")
	require.Contains(t, text, "has_more: next_cursor=")
}

func TestChangeToolCursorIsBoundToItsReport(t *testing.T) {
	f := newChangeFixture(t)
	for i := range 20 {
		f.write(fmt.Sprintf("extra%02d.go", i), fmt.Sprintf("package p\n\nfunc Extra%02d() int { return Target(1) }\n", i))
	}
	mustGit(t, f.dir, "add", ".")
	mustGit(t, f.dir, "commit", "-m", "extra")
	f.index()
	c := newChangeClient(t, f.s, f.ctx)
	begin := func() changePageJSON {
		page := c.report(map[string]any{"action": "begin", "intent": "x", "symbols": []any{"Target"}, "max_bytes": 3500})
		require.True(t, page.HasMore, "%+v", page)
		return page
	}
	one, two := begin(), begin()
	next := func(id, cursor string) *mcplib.CallToolResult {
		return c.change(map[string]any{"action": "status", "change_id": id, "cursor": cursor})
	}
	require.False(t, next(one.ID, one.NextCursor).IsError)
	c.refused(next(two.ID, one.NextCursor), "stale_cursor")
	c.report(map[string]any{"action": "refresh", "change_id": one.ID})
	c.refused(next(one.ID, one.NextCursor), "stale_cursor")
}

// Every published example has to be a call the handler accepts, and every
// action's schema has to list exactly the arguments it takes.
func TestChangeToolCapabilityIsExact(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	result := c.call("capabilities", map[string]any{"domain": "session", "operation": "change", "detail": "schema"})
	text := toolResultText(result)
	require.False(t, result.IsError, text)
	var capability struct {
		Effect   string `json:"effect"`
		Examples []struct {
			Operation string         `json:"operation"`
			Arguments map[string]any `json:"arguments"`
		} `json:"examples"`
		Schema struct {
			Properties struct {
				Arguments struct {
					AnyOf []struct {
						Properties map[string]map[string]any `json:"properties"`
						Required   []string                  `json:"required"`
						Closed     bool                      `json:"additionalProperties"`
					} `json:"anyOf"`
				} `json:"arguments"`
			} `json:"properties"`
		} `json:"input_schema"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &capability), text)
	require.Equal(t, "session_write", capability.Effect)
	require.Len(t, capability.Examples, len(changeActions))
	for _, example := range capability.Examples {
		require.Equal(t, "change", example.Operation)
		_, err := parseChangeCall(example.Arguments)
		require.NoError(t, err, "%v", example.Arguments)
	}
	branches := capability.Schema.Properties.Arguments.AnyOf
	require.Len(t, branches, len(changeActions)+1)
	samples := map[string]any{"change_id": "cs_1", "intent": "x", "repo": "r", "file": "f", "scope": "all", "base_ref": "main", "cursor": "c",
		"symbols": []any{"s"}, "proposals": []any{map[string]any{"symbol": "s", "signature": "t"}}}
	for _, branch := range branches {
		action := branch.Properties["action"]["const"].(string)
		require.False(t, branch.Closed)
		for field, sample := range samples {
			arguments := map[string]any{"action": action, field: sample}
			for _, required := range branch.Required {
				if required != "action" {
					arguments[required] = samples[required]
				}
			}
			if field == "cursor" {
				arguments["change_id"] = "cs_1"
			}
			_, err := parseChangeCall(arguments)
			if _, listed := branch.Properties[field]; listed {
				require.NoError(t, err, "%s lists %s", action, field)
			} else if action != "validate" || field != "base_ref" {
				require.Error(t, err, "%s does not list %s", action, field)
			}
		}
	}
}

// The limit has to hold before any file is read, and to count a path once that
// is both a tracked entry and an untracked file.
func TestChangeObservationLimitComesBeforeHashing(t *testing.T) {
	f := newChangeFixture(t)
	hashed := 0
	diskContentProbe = func(string) { hashed++ }
	t.Cleanup(func() { diskContentProbe = nil })
	binding, err := f.s.bindChange(f.ctx, "")
	require.NoError(t, err)
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", f.dir}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		require.NoError(t, err, "git %v", args)
		return strings.TrimSpace(string(out))
	}
	blob := git("", "hash-object", "-w", "lone.go")
	stage := func(n int) {
		// Entries for files that are not on disk: each is one deleted path.
		var index strings.Builder
		for i := range n {
			fmt.Fprintf(&index, "100644 %s\tgone/%04d.txt\n", blob, i)
		}
		git(index.String(), "update-index", "--index-info")
	}
	stage(changeMaxPaths + 1)
	_, _, err = f.s.observeChange(f.ctx, newDetectBudget(f.ctx), binding, "unstaged", "")
	requireChangeReason(t, err, changeLimit)
	require.Zero(t, hashed, "a refused observation read files first")

	// Git names lone.go twice, as a deleted entry and as an untracked file.
	// Counted once, the change has exactly as many paths as a record holds.
	git("", "reset", "-q")
	stage(changeMaxPaths - 1)
	mustGit(t, f.dir, "commit", "-q", "-m", "many")
	git("", "rm", "-q", "--cached", "lone.go")
	obs, _, err := f.s.observeChange(f.ctx, newDetectBudget(f.ctx), binding, "all", "")
	require.NoError(t, err)
	require.Len(t, obs.Paths, changeMaxPaths)
	require.True(t, strings.HasPrefix(obs.Paths["lone.go"].Content, "file:"), "%+v", obs.Paths["lone.go"])
	require.NotZero(t, hashed)
}

// A session can move between checkouts of one repository. A call that names a
// record and no view reads the record's own checkout.
func TestChangeToolContinuesInTheOriginalCheckout(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	f.srv.multiIndexer.CompleteStartupRelations()
	t.Cleanup(f.srv.DrainBackground)
	in := func(cwd string) context.Context {
		return WithSessionCWD(WithSessionID(context.Background(), "owner"), cwd)
	}
	c := newChangeClient(t, f.srv, in(f.worktree))
	change := func(cwd string, view, arguments map[string]any) *mcplib.CallToolResult {
		t.Helper()
		call := map[string]any{"operation": "change", "arguments": arguments}
		if view != nil {
			call["view"] = view
		}
		return c.callIn(in(cwd), "session", call)
	}
	begun := decodeChangePage(t, change(f.worktree, nil, map[string]any{"action": "begin", "intent": "x", "symbols": []any{"New"}}))
	require.Equal(t, 1, begun.Counts["files"], "%+v", begun)

	for _, action := range []string{"refresh", "status", "finish"} {
		moved := decodeChangePage(t, change(f.primary, nil, map[string]any{"action": action, "change_id": begun.ID}))
		require.Equal(t, begun.ID, moved.ID)
		require.Equal(t, 1, moved.Counts["files"], "%s read another checkout: %+v", action, moved)
	}
	// The default is for this call only, and only for a named record.
	other := decodeChangePage(t, change(f.primary, nil, map[string]any{"action": "validate", "scope": "all"}))
	require.Zero(t, other.Counts["files"], "%+v", other)

	// A view that names another checkout is a conflict, not a preference.
	c.refused(change(f.worktree, map[string]any{"kind": "worktree", "path": f.primary},
		map[string]any{"action": "finish", "change_id": begun.ID}), string(changeWrongCheckout))

	// Records can be listed and dropped from anywhere.
	require.Contains(t, toolResultText(change(f.primary, nil, map[string]any{"action": "status"})), begun.ID)
	gone := change(f.primary, nil, map[string]any{"action": "discard", "change_id": begun.ID})
	require.False(t, gone.IsError, toolResultText(gone))
}

// The same from the other side: the main checkout has no view of its own, so
// its records name none, and a session that is now in a linked worktree still
// reads the main checkout.
func TestChangeToolContinuesInTheMainCheckout(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	f.srv.multiIndexer.CompleteStartupRelations()
	t.Cleanup(f.srv.DrainBackground)
	in := func(cwd string) context.Context {
		return WithSessionCWD(WithSessionID(context.Background(), "owner"), cwd)
	}
	c := newChangeClient(t, f.srv, in(f.primary))
	change := func(cwd string, view, arguments map[string]any) *mcplib.CallToolResult {
		t.Helper()
		call := map[string]any{"operation": "change", "arguments": arguments}
		if view != nil {
			call["view"] = view
		}
		return c.callIn(in(cwd), "session", call)
	}
	// Another file than the worktree's own edit, so that the reports differ.
	require.NoError(t, os.WriteFile(filepath.Join(f.primary, "main_only.go"), []byte("package repo\n\nfunc MainOnly() {}\n"), 0o600))
	begun := decodeChangePage(t, change(f.primary, nil, map[string]any{"action": "begin", "intent": "x", "symbols": []any{"Old"}}))
	require.True(t, begun.has("files", "main_only.go"), "%+v", begun)

	mainView := map[string]any{"kind": "worktree", "path": f.primary}
	for _, view := range []map[string]any{nil, mainView} {
		for _, action := range []string{"refresh", "status"} {
			moved := decodeChangePage(t, change(f.worktree, view, map[string]any{"action": action, "change_id": begun.ID}))
			require.Equal(t, begun.ID, moved.ID)
			require.Equal(t, 1, moved.Counts["files"], "%s with view %v: %+v", action, view, moved)
			require.True(t, moved.has("files", "main_only.go"), "%s with view %v read another checkout: %+v", action, view, moved)
			require.True(t, moved.has("targets", "Old"), "%+v", moved)
		}
	}
	other := decodeChangePage(t, change(f.worktree, nil, map[string]any{"action": "validate", "scope": "all"}))
	require.True(t, other.has("files", "edit.go"), "the default changed another call: %+v", other)
	require.False(t, other.has("files", "main_only.go"), "%+v", other)

	c.refused(change(f.primary, map[string]any{"kind": "worktree", "path": f.worktree},
		map[string]any{"action": "finish", "change_id": begun.ID}), string(changeWrongCheckout))
	done := decodeChangePage(t, change(f.worktree, nil, map[string]any{"action": "finish", "change_id": begun.ID}))
	require.True(t, done.has("files", "main_only.go"), "%+v", done)
}

// The operation waits for the graph by itself, so the request-level freshness
// settings are arguments it does not take.
func TestChangeToolRefusesFreshnessSettings(t *testing.T) {
	f := newChangeFixture(t)
	c := newChangeClient(t, f.s, f.ctx)
	for field, value := range map[string]any{"require_fresh": true, "require_exact": true, "freshness_scope": "file",
		"wait_deadline": time.Now().Add(time.Minute).Format(time.RFC3339)} {
		nested := c.change(map[string]any{"action": "validate", "scope": "all", field: value})
		outer := c.call("session", map[string]any{"operation": "change", field: value,
			"arguments": map[string]any{"action": "validate", "scope": "all"}})
		for _, result := range []*mcplib.CallToolResult{nested, outer} {
			c.refused(result, "invalid_argument")
			require.Contains(t, toolResultText(result), field)
		}
	}
}
