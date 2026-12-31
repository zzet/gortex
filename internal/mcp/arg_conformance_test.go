//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// TestClosedToolsReceiveUndeclaredArgsUnchanged complements
// TestClosedToolsReadOnlyDeclaredArgs, which scans handler source, by
// driving the dispatch chain itself: the request middleware, the parameter
// alias matcher and the argument guard. The real handler of every closed
// tool is replaced with one that records its arguments, so the test needs no
// index and sees exactly what reaches the handler.
//
// Each tool gets one call with its required keys plus every key some other
// tool declares and it does not. Warn mode must run the handler once with
// those arguments unchanged and name every extra key in the rider; reject
// mode must refuse the call before the handler runs. A key the alias matcher
// renames for this tool is left out: TestNoToolTypoMatchesAnotherToolsParameter
// pins those renames for every tool and every declared name.
func TestClosedToolsReceiveUndeclaredArgsUnchanged(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_TOOLS_MODE", "hide")
	srv := newFullTestServer(t)
	srv.registerMultiRepoTools()
	srv.registerCheckoutAdminTools()
	srv.registerOverlayTools()
	srv.registerProxyTools()
	registered := srv.mcpServer.ListTools()
	names := slices.Sorted(maps.Keys(registered))

	// Every key some tool declares is a key a client may plausibly send to
	// the wrong tool. It is sent with the type the first declaring tool, in
	// name order, gives it, so every run sends the same values.
	probeValue := map[string]any{}
	for _, name := range names {
		tool := registered[name].Tool
		for _, key := range slices.Sorted(maps.Keys(tool.InputSchema.Properties)) {
			if _, ok := probeValue[key]; !ok {
				probeValue[key] = argProbeValue(tool, key)
			}
		}
	}
	keys := slices.Sorted(maps.Keys(probeValue))

	ctx := context.Background()
	closed, sentTotal, aliased := 0, 0, 0
	var problems []string
	for _, name := range names {
		tool := registered[name].Tool
		allowed, isClosed := toolArgGuardKeys(tool)
		if !isClosed || isFacadeToolName(name) {
			continue
		}
		closed++

		// A real call fills the required keys, and the alias matcher only
		// renames a key into a parameter that is not yet supplied.
		base := map[string]any{}
		for _, key := range tool.InputSchema.Required {
			base[key] = argProbeValue(tool, key)
		}
		args := cloneArgs(base)
		var sent []string
		for _, key := range keys {
			if _, ok := allowed[key]; ok {
				continue
			}
			if _, ok := toolArgShapingKeys[key]; ok {
				continue
			}
			if _, ok := requestFreshnessArgKeys[key]; ok {
				continue
			}
			if aliasRenames(srv, name, base, key, probeValue[key]) {
				aliased++
				continue
			}
			args[key] = probeValue[key]
			sent = append(sent, key)
		}
		if len(sent) == 0 {
			continue
		}
		sentTotal += len(sent)
		echo := toolArgGuardEcho(sent)
		// An independent copy: nothing the chain does to the request can
		// reach it, so a change inside a nested object or array shows.
		want := cloneArgs(args)

		var got map[string]any
		calls := 0
		record := func(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			calls++
			got = cloneArgs(req.GetArguments())
			return mcplib.NewToolResultText("recorded"), nil
		}
		handler := srv.wrapToolHandler(wrapToolArgGuard(tool, record))
		call := func() *mcplib.CallToolResult {
			req := mcplib.CallToolRequest{}
			req.Params.Name = name
			req.Params.Arguments = cloneArgs(args)
			calls, got = 0, nil
			res, err := handler(ctx, req)
			require.NoError(t, err, name)
			require.NotNil(t, res, name)
			return res
		}

		t.Setenv(toolArgGuardEnv, "")
		res := call()
		switch {
		case calls != 1:
			problems = append(problems, fmt.Sprintf("%s: warn mode ran the handler %d times, want once", name, calls))
		case !argsEqual(got, want):
			problems = append(problems, name+": the handler did not receive the arguments it was sent: "+argsDiff(want, got))
		case res.IsError || !strings.Contains(resultText(res), "_ignored_options: "+echo+" — "):
			problems = append(problems, name+": warn mode did not name "+echo+" in the rider")
		}

		t.Setenv(toolArgGuardEnv, "reject")
		res = call()
		if calls != 0 || !res.IsError || !strings.Contains(resultText(res), echo) {
			problems = append(problems, name+": reject mode ran the handler or did not name "+echo)
		}
	}
	t.Logf("%d closed tools, %d undeclared keys sent, %d left out as aliases", closed, sentTotal, aliased)
	require.Greater(t, closed, 150, "the full tool surface must be what this test covered")
	require.Empty(t, problems, "undeclared keys the dispatch chain did not pass on unchanged:\n  %s",
		strings.Join(problems, "\n  "))
}

// aliasRenames reports whether the alias matcher hands key to tool name
// under another name, when sent with base.
func aliasRenames(s *Server, name string, base map[string]any, key string, value any) bool {
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	args := cloneArgs(base)
	args[key] = value
	req.Params.Arguments = args
	s.reconcileToolParams(&req)
	_, kept := req.GetArguments()[key]
	return !kept
}

// cloneArgs copies arguments deeply, so the copy shares no map or slice
// with the original.
func cloneArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = cloneArg(v)
	}
	return out
}

func cloneArg(v any) any {
	switch v := v.(type) {
	case map[string]any:
		return cloneArgs(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = cloneArg(e)
		}
		return out
	default:
		return v
	}
}

func argsEqual(a, b map[string]any) bool {
	return argsDiff(a, b) == ""
}

// argsDiff lists the keys that are missing from got, added to it, or carry
// another value than in sent.
func argsDiff(sent, got map[string]any) string {
	var diff []string
	for _, key := range slices.Sorted(maps.Keys(sent)) {
		v, ok := got[key]
		switch {
		case !ok:
			diff = append(diff, "-"+key)
		case !reflect.DeepEqual(v, sent[key]):
			diff = append(diff, "~"+key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if _, ok := sent[key]; !ok {
			diff = append(diff, "+"+key)
		}
	}
	return strings.Join(diff, " ")
}

// argProbeValue is a value of key's declared type. Arrays and objects are
// nonempty and nest a value, so a change made inside one is visible.
func argProbeValue(tool mcplib.Tool, key string) any {
	property, _ := tool.InputSchema.Properties[key].(map[string]any)
	switch property["type"] {
	case "boolean":
		return true
	case "integer", "number":
		return 1
	case "array":
		return []any{"x"}
	case "object":
		return map[string]any{"probe": []any{"x"}}
	default:
		return "x"
	}
}
