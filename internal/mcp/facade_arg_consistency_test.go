//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
)

func TestSearchAcceptsTargetQuery(t *testing.T) {
	s, root := newRelationFixture(t)
	const session = "search-target-query"
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	ctx := WithSessionCWD(WithSessionID(t.Context(), session), root)
	call := func(args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		args["output"] = map[string]any{"format": "json"}
		// The registered handler, so the middleware that picks the search lane
		// sees the request the way a client sends it.
		res, err := s.mcpServer.GetTool("search").Handler(ctx, makeReq("search", args))
		require.NoError(t, err)
		return res
	}
	for _, op := range []string{"symbols", "text", "files"} {
		subject := "Target"
		if op == "files" {
			subject = "target.go"
		}
		nested := call(map[string]any{"operation": op, "target": map[string]any{"query": subject}})
		require.False(t, nested.IsError, "%s: %s", op, toolResultText(nested))
		require.Contains(t, toolResultText(nested), "target.go")
	}

	same := call(map[string]any{"operation": "symbols", "query": "Target", "target": map[string]any{"query": "Target"}})
	require.False(t, same.IsError, toolResultText(same))
	conflict := call(map[string]any{"operation": "symbols", "query": "Other", "target": map[string]any{"query": "Target"}})
	require.True(t, conflict.IsError)
	require.Contains(t, toolResultText(conflict), "different searches")
	// A selector search cannot use is still refused, not dropped.
	symbol := call(map[string]any{"operation": "symbols", "query": "Target", "target": map[string]any{"symbol": "x"}})
	require.True(t, symbol.IsError)
}

func TestViewCarriesFreshnessKnobs(t *testing.T) {
	deadline := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	request := func(args map[string]any) *mcplib.CallToolRequest {
		req := makeReq("search", args)
		return &req
	}

	req := request(map[string]any{"view": map[string]any{
		"kind": "auto", "require_fresh": true, "require_exact": true, "wait_deadline": deadline, "freshness_scope": "relations",
	}})
	check := func(when string) {
		t.Helper()
		got := takeRequestFreshness(req)
		require.NoError(t, got.err, when)
		require.True(t, got.requireFresh, when)
		require.True(t, got.requireExact, when)
		require.True(t, got.hasDeadline, when)
		require.Equal(t, "relations", got.scope, when)
	}
	check("before the view is taken")
	selector, err := takeViewSelector(req)
	require.NoError(t, err)
	require.Equal(t, graphview.SelectorAuto, selector.Kind)
	require.NotContains(t, req.GetArguments(), "view")
	check("after the view is taken")

	for name, args := range map[string]map[string]any{
		"disagrees with the top level": {"require_fresh": false, "view": map[string]any{"require_fresh": true}},
		"disagrees with options":       {"options": map[string]any{"freshness_scope": "file"}, "view": map[string]any{"freshness_scope": "derived"}},
		"not a boolean":                {"view": map[string]any{"require_fresh": "yes"}},
	} {
		_, err := takeViewSelector(request(args))
		require.Error(t, err, name)
	}
	_, err = takeViewSelector(request(map[string]any{"view": map[string]any{"kind": "snapshot"}}))
	require.ErrorContains(t, err, "git_ref, or commit")
}

func TestCommitViewAcceptsAbbreviationAndGitCommit(t *testing.T) {
	stack := newRefStack(t)
	stack.awaitRefViewReady(t, graphview.SelectorCommit, stack.featureCommit)
	for _, view := range []map[string]any{
		refSelector("commit", stack.featureCommit[:9]),
		refSelector("git_commit", stack.featureCommit),
		refSelector("git_commit", stack.featureCommit[:7]),
	} {
		var continued graphview.Selector
		res, err := stack.call(t, "read_file", view, map[string]any{"path": "repo/edit.go"},
			func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				continued = explicitRequestViewSelector(ctx)
				return stack.srv.handleReadFile(ctx, req)
			})
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Contains(t, refResultString(t, refResultObject(t, res), "content"), "func New()")
		rider := resultFreshness(t, res)
		require.Equal(t, stack.featureCommit, rider["resolved_commit"])
		require.Equal(t, true, rider["exact"])
		require.Equal(t, stack.featureCommit, continued.Value, "a continuation must pin the full id")
	}

	res, err := stack.readFile(t, refSelector("commit", strings.Repeat("0", 7)), "repo/edit.go")
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, toolResultText(res), graphview.CodeRefNotAvailableLocally)
}

func TestChangeImpactAnswersForANewFile(t *testing.T) {
	s, root := newRelationFixture(t)
	const file = "brand_new.go"
	for _, spelling := range []string{file, filepath.Join(root, file)} {
		res := changeFileCall(t, s, "impact", spelling, nil)
		require.False(t, res.IsError, toolResultText(res))
		p := unmarshalResult(t, res)
		require.Equal(t, "absent", p["file_state"])
		require.Equal(t, file, p["target_file"])
		require.Equal(t, float64(0), p["total_affected"])
		require.Contains(t, p["summary"], "does not exist yet")
	}
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact", "target": map[string]any{"file": file}, "output": map[string]any{"format": "gcx"},
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	require.Contains(t, toolResultText(res), "does not exist yet")

	refusedAs := func(op, file, state string) {
		t.Helper()
		res := changeFileCall(t, s, op, file, nil)
		require.True(t, res.IsError, "%s %s: %s", op, file, toolResultText(res))
		require.Contains(t, toolResultText(res), "file_not_indexed")
		require.Contains(t, toolResultText(res), `"file_state":"`+state+`"`)
	}
	// Guards and tests have nothing to evaluate until the file exists.
	refusedAs("guards", file, "absent")
	refusedAs("tests", file, "absent")
	// A file that exists has contents the graph has not seen, so its impact is
	// unknown, not zero.
	writeUnindexed(t, root, file, "package p\n\nfunc Brand() { Target() }\n")
	refusedAs("impact", file, "not_indexed")
	// Deleting an indexed file is not creating one: its dependents still count.
	require.NoError(t, os.Remove(filepath.Join(root, "target.go")))
	deleted := changeFileCall(t, s, "impact", "target.go", nil)
	require.False(t, deleted.IsError, toolResultText(deleted))
	require.NotContains(t, unmarshalResult(t, deleted), "file_state")
}
