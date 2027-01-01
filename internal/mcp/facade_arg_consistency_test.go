//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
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

// search.text takes its needle as query and its file scope as options.path.
// A target combining exactly file and query is refused with that shape
// pointed out (placeholder values only, never the caller's), and a stray
// file field gets the short options.path hint. The suggested retry must
// work, scoped to the file it named: "Target" also occurs in caller.go,
// which a scoped search must not return.
func TestSearchTextFileQueryTargetPointsAtQueryAndPath(t *testing.T) {
	s, root := newRelationFixture(t)
	const session = "search-text-file-query-hint"
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	ctx := WithSessionCWD(WithSessionID(t.Context(), session), root)
	call := func(args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		args["output"] = map[string]any{"format": "json"}
		res, err := s.mcpServer.GetTool("search").Handler(ctx, makeReq("search", args))
		require.NoError(t, err)
		return res
	}
	decodeErr := func(res *mcplib.CallToolResult) StructuredError {
		t.Helper()
		require.True(t, res.IsError, toolResultText(res))
		var refused StructuredError
		require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &refused))
		return refused
	}
	const (
		needle = "secret-needle-value"
		file   = "secret-dir/secret.go"
	)

	refused := decodeErr(call(map[string]any{
		"operation": "text",
		"target":    map[string]any{"file": file, "query": needle},
	}))
	require.Equal(t, ErrCodeInvalidArgument, refused.ErrorCode)
	require.Contains(t, refused.Message, "target must contain exactly one selector")
	require.Contains(t, refused.Message, "query")
	require.Contains(t, refused.Message, "target.file")
	require.Contains(t, refused.Message, "options.path")
	require.NotContains(t, refused.Message, needle)
	require.NotContains(t, refused.Message, file)
	require.Equal(t, map[string]any{
		"operation": "text", "query": "needle",
		"options": map[string]any{"path": "src/a.go"},
	}, refused.Data["example"])

	for name, args := range map[string]map[string]any{
		"stray file field": {
			"operation": "text", "query": needle, "file": file,
		},
		"file in options": {
			"operation": "text", "query": needle,
			"options": map[string]any{"file": file},
		},
	} {
		stale := decodeErr(call(args))
		require.Equal(t, ErrCodeInvalidArgument, stale.ErrorCode, name)
		require.Contains(t, stale.Message, "options.path", name)
		require.Equal(t, "options.path", stale.Data["suggested_field"], name)
		require.NotContains(t, stale.Message, needle, name)
		require.NotContains(t, stale.Message, file, name)
	}

	// The suggested retry searches the needle in the named file only.
	paths := searchTextMatchPaths(t, call(map[string]any{
		"operation": "text", "query": "Target",
		"options": map[string]any{"path": "target.go"},
	}))
	require.NotEmpty(t, paths)
	for _, path := range paths {
		require.Equal(t, "target.go", path)
	}

	// The supported top-level query with a file target is unchanged.
	paths = searchTextMatchPaths(t, call(map[string]any{
		"operation": "text", "query": "Target",
		"target": map[string]any{"file": "target.go"},
	}))
	require.NotEmpty(t, paths)
	for _, path := range paths {
		require.Equal(t, "target.go", path)
	}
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

// The reported failures came from requests that put the documented
// freshness controls inside view and were refused by change.verify,
// change.impact, change.detect, relations.callers, or edit.batch. Drive the
// real MCP frame path so middleware, facade validation, and legacy dispatch
// all see the selector.
func TestFacadeFrameAcceptsFreshnessInsideView(t *testing.T) {
	t.Setenv(toolArgGuardEnv, "reject")
	s, root := newRelationFixture(t)
	const session = "view-freshness-frame"
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	ctx := WithSessionCWD(WithSessionID(t.Context(), session), root)
	call := facadeFrameCaller(t, s, ctx)
	view := func() map[string]any {
		return map[string]any{
			"kind":            "auto",
			"require_exact":   false,
			"require_fresh":   true,
			"freshness_scope": "relations",
			"wait_deadline":   time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		}
	}
	id := targetID(t, s)
	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{
			name: "change.verify", tool: "change",
			args: map[string]any{"operation": "verify", "source": map[string]any{"changes": []map[string]any{{"symbol_id": id, "new_signature": "func Target()"}}}, "view": view(), "output": map[string]any{"format": "json"}},
		},
		{
			name: "change.impact", tool: "change",
			args: map[string]any{"operation": "impact", "target": map[string]any{"symbol": id}, "view": view(), "output": map[string]any{"format": "json"}},
		},
		{
			name: "change.detect", tool: "change",
			args: map[string]any{"operation": "detect", "view": view(), "output": map[string]any{"format": "json"}},
		},
		{
			name: "relations.callers", tool: "relations",
			args: map[string]any{"operation": "callers", "target": map[string]any{"symbol": id}, "view": view(), "output": map[string]any{"format": "json"}},
		},
		{
			name: "edit.batch", tool: "edit",
			args: map[string]any{"operation": "batch", "changes": []any{map[string]any{"op": "edit_file", "path": "target.go", "old_string": "func Target() {}", "new_string": "func Target() {}"}}, "dry_run": true, "view": view(), "output": map[string]any{"format": "json"}},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := call(i+2, tc.tool, tc.args)
			require.False(t, result.IsError, "%s refused freshness inside view: %s", tc.name, toolResultText(result))
		})
	}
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
		// A mistyped path gets this answer too, so nothing in it may read as safe.
		require.Equal(t, riskUnknown, p["risk"])
		require.Equal(t, false, p["complete"])
		require.True(t, strings.HasPrefix(p["zero_impact_warning"].(string), "no file at "+file), p["zero_impact_warning"])
	}
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact", "target": map[string]any{"file": file}, "output": map[string]any{"format": "gcx"},
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	header, _, _ := strings.Cut(toolResultText(res), "\n")
	require.Contains(t, header, "file_state=absent")
	require.Contains(t, header, "target_file="+file)
	require.Contains(t, toolResultText(res), "\n"+riskUnknown+"\t")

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
	// Once the watcher has dropped its nodes too, HEAD still tells it from a
	// new file, and its impact is refused.
	s.graph.EvictFile("target.go")
	refusedAs("impact", "target.go", "deleted")
}

func TestAmbiguousCommitPrefixIsAnInvalidSelector(t *testing.T) {
	stack := newRefStack(t)
	// Two fixed commits of the empty tree whose ids share seven digits.
	var oids []string
	for _, stamp := range []string{"1700001903", "1700009504"} {
		who := " T <t@example.com> " + stamp + " +0000\n"
		file := filepath.Join(t.TempDir(), "commit")
		body := "tree " + refGit(t, stack.repo, "hash-object", "-t", "tree", "-w", os.DevNull) + "\nauthor" + who + "committer" + who + "\n"
		require.NoError(t, os.WriteFile(file, []byte(body), 0o644))
		oids = append(oids, refGit(t, stack.repo, "hash-object", "-t", "commit", "-w", "--no-filters", file))
	}
	require.Equal(t, oids[0][:7], oids[1][:7])
	res, err := stack.readFile(t, refSelector("commit", oids[0][:7]), "repo/edit.go")
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, toolResultText(res), graphview.CodeInvalidViewSelector)
	require.Contains(t, toolResultText(res), oids[0])
	require.Contains(t, toolResultText(res), oids[1])
}

// The refusal for a deleted file points at a commit view, so that must work.
func TestChangeImpactReadsAFileFromACommitView(t *testing.T) {
	stack := newRefStack(t)
	stack.awaitRefViewReady(t, graphview.SelectorCommit, stack.featureCommit)
	stack.srv.NoteSessionToolPolicy(refTestSession, FacadeSurfaceVersion, "hide")
	res, err := stack.call(t, "change", refSelector("commit", stack.featureCommit), map[string]any{
		"operation": "impact", "target": map[string]any{"file": "repo/added.go"}, "output": map[string]any{"format": "json"},
	}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return stack.srv.handleFacade(ctx, "change", req)
	})
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
}
