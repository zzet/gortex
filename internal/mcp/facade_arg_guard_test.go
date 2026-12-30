//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func facadeGuardSpec(t *testing.T, srv *Server, facade, operation string) facadeOperationSpec {
	t.Helper()
	spec, ok := srv.capabilityOperation(facade, operation)
	require.True(t, ok, "%s.%s must be available", facade, operation)
	return spec
}

// read.file validates its window options before the general argument guard.
func TestFacadeUnknownOptionE2E(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	srv, _ := setupTestServer(t)
	ctx := guardE2ESession(t, srv, "facade_arg_guard")
	args := func(options map[string]any) map[string]any {
		return map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "options": options}
	}
	unknown := map[string]any{"line_range": []any{1, 2}}

	for i, mode := range []string{"", "off", "reject"} {
		t.Setenv(toolArgGuardEnv, mode)
		res := guardE2ECall(t, srv, ctx, 2+i, "read", args(unknown))
		text := guardResultText(res)
		require.True(t, res.IsError, "guard mode %q: %s", mode, text)
		require.Contains(t, text, "options.line_range")
		require.Contains(t, text, "offset/limit")
		require.NotContains(t, text, "func helper")
	}

	res := guardE2ECall(t, srv, ctx, 5, "read", args(map[string]any{"offset": 1, "limit": 2}))
	require.False(t, res.IsError, guardResultText(res))
	require.NotContains(t, guardResultText(res), "_ignored_options")
}

// Asked for in the review of #3657: the option works on one kind, so the kind
// that ignores it has to say so.
func TestAnalyzeOptionOfAnotherKindE2E(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	srv, _ := setupTestServer(t)
	ctx := guardE2ESession(t, srv, "analyze_kind_options")
	args := func(kind string) map[string]any {
		return map[string]any{"kind": kind, "options": map[string]any{"min_degree": 1}}
	}

	res := guardE2ECall(t, srv, ctx, 2, "analyze", args("kcore"))
	require.False(t, res.IsError, guardResultText(res))
	require.NotContains(t, guardResultText(res), "gnored_options")

	res = guardE2ECall(t, srv, ctx, 3, "analyze", args("cycles"))
	require.False(t, res.IsError, guardResultText(res))
	require.Contains(t, guardResultText(res), "options.min_degree — not options of analyze(kind=cycles)")

	t.Setenv(toolArgGuardEnv, "reject")
	res = guardE2ECall(t, srv, ctx, 4, "analyze", args("cycles"))
	require.True(t, res.IsError)
	require.Contains(t, guardResultText(res), "options.min_degree")
	res = guardE2ECall(t, srv, ctx, 5, "analyze", args("kcore"))
	require.False(t, res.IsError, guardResultText(res))
}

func TestFacadeUnknownOptionReachesJSONReaders(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	srv, _ := setupTestServer(t)
	ctx := guardE2ESession(t, srv, "facade_arg_guard_json")
	args := map[string]any{
		"operation": "graph", "arguments": map[string]any{"mystery": true}, "output": map[string]any{"format": "json"},
	}

	for i, mode := range []string{"", "off", "reject"} {
		t.Setenv(toolArgGuardEnv, mode)
		res := guardE2ECall(t, srv, ctx, 2+i, "workspace", args)
		text := guardResultText(res)
		if mode == "reject" {
			require.True(t, res.IsError, text)
			require.Contains(t, text, "arguments.mystery")
			continue
		}
		require.False(t, res.IsError, text)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &payload), "the response must remain valid JSON")
		if mode == "off" {
			require.NotContains(t, payload, "ignored_options")
		} else {
			require.Contains(t, payload["ignored_options"], "arguments.mystery")
		}
	}
}

func TestFacadeRejectModeRefusesBeforeWriting(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	t.Setenv(toolArgGuardEnv, "reject")
	srv, root := setupTestServer(t)
	ctx := guardE2ESession(t, srv, "facade_arg_guard_write")

	res := guardE2ECall(t, srv, ctx, 2, "edit", map[string]any{
		"operation": "write", "target": map[string]any{"file": "new.go"},
		"content": "package main\n", "options": map[string]any{"preview_only": true},
	})
	require.True(t, res.IsError)
	require.Contains(t, guardResultText(res), "options.preview_only")
	_, err := os.Stat(filepath.Join(root, "new.go"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestFacadeIgnoredOptions(t *testing.T) {
	srv, _ := setupTestServer(t)
	for _, test := range []struct {
		name, facade, operation string
		input                   map[string]any
		want                    []string
	}{
		{"every location", "change", "detect", map[string]any{
			"mystery": 1, "source": map[string]any{"base": "HEAD", "other": 1},
		}, []string{"mystery", "source.base", "source.other"}},
		{"another operation's option", "relations", "callers", map[string]any{
			"options": map[string]any{"regexp": true},
		}, []string{"options.regexp"}},
		{"value the operation fixes", "change", "simulate", map[string]any{
			"source": map[string]any{"keep": true},
		}, []string{"source.keep"}},
		{"value equal to the fixed one", "change", "simulate", map[string]any{
			"source": map[string]any{"keep": false},
		}, nil},
		{"aliases", "edit", "file", map[string]any{
			"match": "a", "replacement": "b", "arguments": map[string]any{"old_string": "a"},
		}, nil},
		{"read windows", "read", "file", map[string]any{
			"context": map[string]any{"window": map[string]any{"offset": 1}}, "options": map[string]any{"start_line": 1, "end": 2},
		}, nil},
		{"dispatcher options", "read", "file", map[string]any{
			"options": map[string]any{"new_user_task": true},
		}, nil},
		{"shaping, freshness and output hints", "read", "file", map[string]any{
			"options": map[string]any{"max_bytes": 100, "require_fresh": true},
			"output":  map[string]any{"format": "json", "compact": true},
		}, nil},
		{"legacy shape of a reused name", "analyze", "hotspots", map[string]any{
			"kind": "hotspots", "window_days": 30, "limit": 5,
		}, []string{"limit"}},
		{"option of another analyze kind", "analyze", "cycles", map[string]any{
			"options": map[string]any{"window_days": 30, "scope": "internal/"},
		}, []string{"options.window_days"}},
		{"declared option of another analyze kind", "analyze", "dead_code", map[string]any{
			"options": map[string]any{"include_fields": true, "threshold": 5},
		}, []string{"options.threshold"}},
		{"row cap on a kind without one", "analyze", "todos", map[string]any{
			"options": map[string]any{"tag": "FIXME"}, "output": map[string]any{"limit": 5},
		}, []string{"output.limit"}},
		{"option of another admin analyze kind", "workspace_admin", "coverage", map[string]any{
			"arguments": map[string]any{"profile": "cover.out", "older_than": 30},
		}, []string{"arguments.older_than"}},
		{"scope options of every analyze kind", "analyze", "routes", map[string]any{
			"options": map[string]any{"repo": "a", "project": "b", "ref": "c", "type": "http"},
		}, nil},
		{"legacy scope on a reused name", "explore", "task", map[string]any{
			"task": "find it", "project": "p",
		}, nil},
		{"unused fields of a strict client", "edit", "write", map[string]any{
			"content": "x", "match": "", "replacement": nil, "changes": []any{},
		}, nil},
		{"used field of another operation", "edit", "write", map[string]any{
			"content": "x", "match": "old",
		}, []string{"match"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, srv.facadeIgnoredOptions(facadeGuardSpec(t, srv, test.facade, test.operation), test.input))
		})
	}
}

// The guard must never contradict capabilities: no option an operation
// publishes, and no example it shows, may be called ignored.
func TestFacadeGuardAcceptsEverythingCapabilitiesPublishes(t *testing.T) {
	srv, _ := setupTestServer(t)
	operations, options := 0, 0
	for _, facade := range facadeToolNames() {
		for _, spec := range srv.capabilityOperations(facade) {
			operations++
			name := spec.Facade + "." + spec.Operation
			shape, _ := srv.facadeCapability(spec, "schema")["request_shape"].(map[string]any)
			require.Empty(t, srv.facadeIgnoredOptions(spec, shape), "%s: published example", name)
			for _, path := range srv.facadePublishedOptions(spec) {
				options++
				input := map[string]any{path: "x"}
				if container, field, nested := strings.Cut(path, "."); nested {
					input = map[string]any{container: map[string]any{field: "x"}}
				}
				require.Empty(t, srv.facadeIgnoredOptions(spec, input), "%s: published option %s", name, path)
			}
		}
	}
	require.Greater(t, operations, 100, "the sweep must cover the real catalogue")
	require.Greater(t, options, operations)
}

func TestFacadeSubscribeChannelIsNotIgnored(t *testing.T) {
	srv, _ := setupTestServer(t)
	spec, ok := srv.facades.operation("session", "subscribe_diagnostics")
	require.True(t, ok)
	require.Equal(t, []string{"arguments.mystery"}, srv.facadeIgnoredOptions(spec, map[string]any{
		"channel": "diagnostics", "arguments": map[string]any{"mystery": 1},
	}))
}

func TestCapabilitiesReportsUnknownOption(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	srv, _ := setupTestServer(t)
	ctx := guardE2ESession(t, srv, "facade_arg_guard_capabilities")
	text := guardResultText(guardE2ECall(t, srv, ctx, 2, "capabilities", map[string]any{"tool": "read"}))
	require.Contains(t, text, "_ignored_options: tool — not options of capabilities")
}

// facadeUndeclaredReads must match the source in both directions. A missing
// entry reports a working option as ignored; a stale one hides an ignored one.
func TestFacadeUndeclaredReadsMatchHandlers(t *testing.T) {
	fset, files := parsePackageForArgReads(t)
	scan := scanArgReads(fset, files)
	srv := newFullTestServer(t)
	notHonored := map[[2]string]bool{}
	for _, row := range argReadBaseline {
		if row.class == argReadOverApprox || row.class == argReadDeliberate {
			notHonored[[2]string{row.tool, row.key}] = true
		}
	}
	found := map[string]map[string]bool{}
	for _, flag := range scan.undeclared(func(tool string) (map[string]struct{}, bool) {
		if tool == "analyze" {
			return nil, false // checked per kind in TestAnalyzeKindOptionsMatchHandlers
		}
		captured, ok := srv.facades.legacy(tool)
		declared := map[string]struct{}{}
		for key := range captured.tool.InputSchema.Properties {
			declared[key] = struct{}{}
		}
		return declared, ok
	}) {
		switch flag.key {
		case "operation", "options", "output":
			continue // request plumbing in shared helpers, not a handler option
		}
		if notHonored[[2]string{flag.tool, flag.key}] {
			continue
		}
		if found[flag.tool] == nil {
			found[flag.tool] = map[string]bool{}
		}
		found[flag.tool][flag.key] = true
	}
	want := map[string][]string{}
	for tool, keys := range found {
		for key := range keys {
			want[tool] = append(want[tool], key)
		}
		sort.Strings(want[tool])
	}
	require.Equal(t, want, facadeUndeclaredReads)
}
