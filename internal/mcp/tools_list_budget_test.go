//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// serializeToolsList drives a real tools/list through a server built with
// the given preset and returns the raw JSON-RPC result byte count plus the
// visible tool names — the exact cold-connect payload a client pays for.
func serializeToolsList(t *testing.T, preset, mode string) (int, []string) {
	t.Helper()
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: preset, Mode: mode})
	reply := srv.MCPServer().HandleMessage(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	require.NotNil(t, reply)
	out, err := json.Marshal(reply)
	require.NoError(t, err)
	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	names := make([]string, 0, len(parsed.Result.Tools))
	for _, e := range parsed.Result.Tools {
		names = append(names, e.Name)
	}
	sort.Strings(names)
	return len(out), names
}

// Pre-diet baselines measured on this test harness (the same NewServer path
// the gate uses), so "strictly smaller than today" is a real regression
// assertion rather than a moving target.
//
// core re-based 95060 → 96500: the #597 `additionalProperties:false`
// stamp (~27 bytes across every closed core tool) plus read_file's
// max_chars declaration landed on top of main's receipt/idempotency
// growth, which had already eaten most of the diet slack. Measured after
// the stamp: 96168 bytes. The assertion still bites on description
// creep; the stamp is contract, not creep.
//
// Universal structured `view` publication adds a bounded per-tool schema
// cost. Measured core cost is 97246 bytes; the rounded 97350 baseline keeps
// sub-1% slack without hiding future growth.
//
// Re-based 97350 → 97500 when main's view-selector schema completion and the
// bounded `**` glob description landed on find_files / get_editing_context /
// read_file (~194 bytes across the three). Measured core cost is 97440
// bytes; the rounded margin stays below 1%.
//
// Re-based 97500 → 98200 when the tools that honour the scope keys and
// compact declared them (#2289, ~625 bytes across core). Measured core cost
// is 98104 bytes; the rounded margin stays below 1%.
const (
	corePresetBaselineBytes = 98200
	fullPresetBaselineBytes = 289808
)

// agentPresetByteCeiling is the hard budget for the coding-agent preset's
// cold tools/list. Blowing it (a future tool or description balloon) fails
// this test loudly instead of silently regressing the schema tax.
//
// Re-based 27000 → 28200 when the floor deliberately grew 18 → 20 tools
// (the `explore` one-shot localization verb + `batch_symbols`, its
// follow-up reader). Measured cost after the addition: 27883 bytes —
// the ceiling keeps ~300 bytes of slack, so any further description
// creep still fails loudly.
//
// Re-based 28200 → 28850 when edit_file and write_file gained the
// physical_evidence / digest receipt options (the mutation half of the
// disk-verified SHA-256 contract read_file already carries). The tool
// count did not change; two options on two floor tools did. Measured
// cost after the addition: 28527 bytes, keeping the same ~300 bytes of
// slack. Note the blurbs are shared constants and the schema compactor
// is not monotonic in description length — a shorter blurb measured
// *larger* here (28551), so shrink by measuring, never by eyeballing.
//
// The `mutation_id` idempotency key on the same two floor tools then took
// another 148 bytes (28527 → 28675), sharing one blurb constant for the same
// reason. The ceiling still holds; the remaining slack is ~175 bytes.
//
// Re-based 28850 → 29700 when every structured schema began publishing
// `additionalProperties:false` (#597) — ~27 bytes per tool so the
// contract states what dispatch now surfaces — and read_file declared its
// handler-honored max_chars option. Measured after both, on top of the
// receipt/idempotency growth: 29313 bytes; ~390 bytes of slack.
//
// Re-based 29700 → 29900 for universal structured `view` publication.
// Measured cost is 29832 bytes; the rounded margin remains below 1%.
//
// Re-based 29900 → 30000 when batch_symbols' description grew to disclose the
// capped neighbourhood and the `callers_truncated` / `callees_truncated`
// markers (+136 bytes). Measured cost is 29968 bytes; the rounded margin
// remains below 1%.
//
// Re-based 30000 → 30100 when batch_symbols declared its handler-honored
// `allow_secrets` option (#635: a closed schema must declare every
// key its handler reads). Measured cost is 30059 bytes; ~41 bytes of slack,
// the rounded margin remains below 1%.
//
// Re-based 30100 → 30400 when the tools that honour the scope keys and
// compact declared them (#2289), smart_context and find_implementations
// among the agent tools. Measured cost is 30328 bytes; the rounded margin
// remains below 1%.
const agentPresetByteCeiling = 30400

// localizationPresetByteCeiling is the hard budget for the diet
// localization preset (the `localization` instruction profile's tool
// surface). It must stay well under the agent floor — the profile
// exists to cut the per-turn schema tax.
//
// Re-based 20000 → 21000 when the surface deliberately grew 12 → 14
// tools: `explore` (the one-shot opener the profile is built around)
// and `batch_symbols` (bench-measured: one extra median turn per
// session without a multi-symbol read). Measured after the growth:
// 20432 bytes — still ~27% under the agent floor, with slack so any
// further description creep fails loudly.
//
// Re-based 21000 → 21350 alongside the #597 `additionalProperties:false`
// stamp (~27 bytes per tool) and read_file's max_chars declaration:
// measured 21020 bytes, restoring ~300 bytes of slack the stamp had
// eaten.
//
// Re-based 21350 → 21450 for universal structured `view` publication.
// Measured cost is 21389 bytes; the rounded margin remains below 1%.
//
// Re-based 21450 → 21600 alongside the batch_symbols neighbourhood-truncation
// description growth (+136 bytes, the same shared tool the agent surface
// carries). Measured cost is 21525 bytes; the rounded margin remains below 1%.
//
// Re-based 21600 → 21700 when batch_symbols declared its handler-honored
// `allow_secrets` option (#635), the same shared tool the agent
// surface carries. Measured cost is 21616 bytes; ~84 bytes of slack, the
// rounded margin remains below 1%.
//
// Re-based 21700 → 22050 for the same #2289 scope-key declarations on the
// shared tools. Measured cost is 21985 bytes; the rounded margin remains
// below 1%.
const localizationPresetByteCeiling = 22050

// TestToolsListByteCeilings is the permanent measurement gate: it prints the
// cold tools/list byte headroom of every preset (the bytes it can still grow
// by before this test fails) and asserts the agent preset stays inside its
// ceiling while core and full shrink below their pre-diet baselines.
func TestToolsListByteCeilings(t *testing.T) {
	agentBytes, agentNames := serializeToolsList(t, "agent", "defer")
	coreBytes, _ := serializeToolsList(t, "core", "defer")
	fullBytes, _ := serializeToolsList(t, "full", "")
	locBytes, locNames := serializeToolsList(t, "localization", "defer")

	agentHeadroom := agentPresetByteCeiling - agentBytes
	locHeadroom := localizationPresetByteCeiling - locBytes
	// core and full must stay strictly below their baselines, so the last
	// byte before the baseline is the largest size that passes.
	coreHeadroom := corePresetBaselineBytes - 1 - coreBytes
	fullHeadroom := fullPresetBaselineBytes - 1 - fullBytes

	t.Logf("tools/list byte headroom per preset (cold):")
	t.Logf("  agent  mode=defer tools=%-3d headroom=%-6d bytes=%d  (ceiling %d)", len(agentNames), agentHeadroom, agentBytes, agentPresetByteCeiling)
	t.Logf("  loc    mode=defer tools=%-3d headroom=%-6d bytes=%d  (ceiling %d)", len(locNames), locHeadroom, locBytes, localizationPresetByteCeiling)
	t.Logf("  core   mode=defer           headroom=%-6d bytes=%d  (below baseline %d)", coreHeadroom, coreBytes, corePresetBaselineBytes)
	t.Logf("  full                        headroom=%-6d bytes=%d  (below baseline %d)", fullHeadroom, fullBytes, fullPresetBaselineBytes)

	require.LessOrEqualf(t, agentBytes, agentPresetByteCeiling,
		"agent preset cold tools/list is %d bytes, over the %d ceiling: headroom %d bytes", agentBytes, agentPresetByteCeiling, agentHeadroom)
	require.LessOrEqualf(t, locBytes, localizationPresetByteCeiling,
		"localization preset cold tools/list is %d bytes, over the %d ceiling: headroom %d bytes", locBytes, localizationPresetByteCeiling, locHeadroom)
	require.Lessf(t, locBytes, agentBytes,
		"localization (%d bytes) must stay leaner than the agent floor (%d bytes)", locBytes, agentBytes)

	locSet := map[string]bool{}
	for _, n := range locNames {
		locSet[n] = true
	}
	require.True(t, locSet["smart_context"], "the one-shot opener must ship eagerly in the localization surface")
	require.True(t, locSet[LazyToolsSearchName], "tools_search must survive every preset")
	require.False(t, locSet["edit_file"], "the localization surface is read-only")
	require.Lessf(t, coreBytes, corePresetBaselineBytes,
		"core preset must shrink below its pre-diet baseline (%d), got %d: headroom %d bytes", corePresetBaselineBytes, coreBytes, coreHeadroom)
	require.Lessf(t, fullBytes, fullPresetBaselineBytes,
		"full preset must shrink below its pre-diet baseline (%d), got %d: headroom %d bytes", fullPresetBaselineBytes, fullBytes, fullHeadroom)

	// The agent surface is well-formed: the discovery + introspection tools
	// are always present, and a workhorse floor tool ships eagerly.
	set := map[string]bool{}
	for _, n := range agentNames {
		set[n] = true
	}
	require.True(t, set[LazyToolsSearchName], "tools_search must be in the agent surface")
	require.True(t, set["tool_profile"], "tool_profile must be in the agent surface")
	require.True(t, set["search_symbols"], "a floor tool must ship eagerly")
	require.False(t, set["analyze"], "analyze is deferred out of the lean agent surface")
}
