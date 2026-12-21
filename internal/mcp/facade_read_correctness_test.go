//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestApplyFacadeTargetPreservesSymbolIDArrayElements(t *testing.T) {
	ids := []any{
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run",
		"crates/printer/src/util.rs::Replacer<M>.replace_all",
	}
	out := map[string]any{}

	applyFacadeTarget("batch_symbols", out, map[string]any{"symbols": ids})

	want := []string{
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run",
		"crates/printer/src/util.rs::Replacer<M>.replace_all",
	}
	if got, ok := parseBatchSymbolIDs(out["ids"]); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("ids = %#v (%T), want an encoding that preserves %#v atomically", out["ids"], out["ids"], want)
	}
}

func TestApplyFacadeTargetLeavesScalarSymbolShorthandForLegacyParsing(t *testing.T) {
	const shorthand = "first,second"
	out := map[string]any{}

	applyFacadeTarget("batch_symbols", out, map[string]any{"symbols": shorthand})

	if got := out["ids"]; got != shorthand {
		t.Fatalf("ids = %#v (%T), want scalar shorthand %q", got, got, shorthand)
	}
}

func TestApplyFacadeTargetPreservesTypedSymbolIDArray(t *testing.T) {
	ids := []string{
		"pkg/file.rs::Type<A, B>.first",
		"pkg/file.rs::Type<C, D>.second",
	}
	out := map[string]any{}

	applyFacadeTarget("batch_symbols", out, map[string]any{"symbols": ids})

	if got, ok := parseBatchSymbolIDs(out["ids"]); !ok || !reflect.DeepEqual(got, ids) {
		t.Fatalf("ids = %#v (%T), want encoding of %#v", out["ids"], out["ids"], ids)
	}
}

func TestNormalizeFacadeReadFileRangeAndOutputCap(t *testing.T) {
	out := normalizeFacadeArguments(facadeOperationSpec{Legacy: "read_file"}, map[string]any{
		"target": map[string]any{"file": "large.rs"},
		"options": map[string]any{
			"start_line": float64(135),
			"end_line":   float64(350),
		},
		"output": map[string]any{"max_chars": float64(4096)},
	})

	if got := out["path"]; got != "large.rs" {
		t.Fatalf("path = %#v, want large.rs", got)
	}
	if got := out["offset"]; got != 135 {
		t.Fatalf("offset = %#v, want 135", got)
	}
	if got := out["limit"]; got != 216 {
		t.Fatalf("limit = %#v, want 216", got)
	}
	if got := out["max_chars"]; got != float64(4096) {
		t.Fatalf("max_chars = %#v, want propagated output cap", got)
	}
	for _, obsolete := range []string{"start_line", "end_line", "start", "end"} {
		if _, ok := out[obsolete]; ok {
			t.Fatalf("legacy request retained facade-only field %q: %#v", obsolete, out)
		}
	}
}

func TestNormalizeFacadeReadFileRangeClampsBounds(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]any
		offset  int
		limit   int
	}{
		{name: "start below one", options: map[string]any{"start_line": -10, "end_line": 2}, offset: 1, limit: 2},
		{name: "end before start", options: map[string]any{"start_line": 10, "end_line": 5}, offset: 10, limit: 1},
		{name: "end only", options: map[string]any{"end_line": 3}, offset: 1, limit: 3},
		{name: "short aliases", options: map[string]any{"start": 4, "end": 6}, offset: 4, limit: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := normalizeFacadeArguments(facadeOperationSpec{Legacy: "read_file"}, map[string]any{
				"options": tt.options,
			})
			if got := out["offset"]; got != tt.offset {
				t.Fatalf("offset = %#v, want %d", got, tt.offset)
			}
			if got := out["limit"]; got != tt.limit {
				t.Fatalf("limit = %#v, want %d", got, tt.limit)
			}
		})
	}
}

func TestNormalizeFacadeRangeDoesNotAffectOtherTools(t *testing.T) {
	out := normalizeFacadeArguments(facadeOperationSpec{Legacy: "get_symbol_source"}, map[string]any{
		"options": map[string]any{"start_line": 3, "end_line": 7},
	})
	if _, ok := out["offset"]; ok {
		t.Fatalf("non-file read unexpectedly gained offset: %#v", out)
	}
	if got := out["start_line"]; got != 3 {
		t.Fatalf("start_line = %#v, want untouched non-file option", got)
	}
}

func TestCapReadFileContentHonorsBudgetAndUTF8(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		maxChars  int
		want      string
		truncated bool
	}{
		{name: "no cap", content: "abcdef", maxChars: 0, want: "abcdef"},
		{name: "under cap", content: "abcdef", maxChars: 8, want: "abcdef"},
		{name: "ascii", content: "abcdef", maxChars: 4, want: "abcd", truncated: true},
		{name: "mid rune", content: "αβγ", maxChars: 3, want: "α", truncated: true},
		{name: "rune boundary", content: "αβγ", maxChars: 4, want: "αβ", truncated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, truncated := capReadFileContent([]byte(tt.content), tt.maxChars, false)
			if string(got) != tt.want || truncated != tt.truncated {
				t.Fatalf("capReadFileContent() = (%q, %v), want (%q, %v)", got, truncated, tt.want, tt.truncated)
			}
			if tt.maxChars > 0 && len(got) > tt.maxChars {
				t.Fatalf("response bytes = %d, exceeds max_chars=%d", len(got), tt.maxChars)
			}
			if !utf8.Valid(got) {
				t.Fatalf("response is not valid UTF-8: %x", got)
			}
		})
	}
}

func TestParseBatchSymbolIDsKeepsArrayElementsAtomic(t *testing.T) {
	want := []string{
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run",
		"crates/printer/src/util.rs::Replacer<M>.replace_all",
	}
	for name, raw := range map[string]any{
		"json array":       []any{want[0], want[1]},
		"typed array":      append([]string(nil), want...),
		"facade transport": `["crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run","crates/printer/src/util.rs::Replacer<M>.replace_all"]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := parseBatchSymbolIDs(raw)
			if !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("parseBatchSymbolIDs(%T) = (%#v, %v), want (%#v, true)", raw, got, ok, want)
			}
		})
	}
}

func TestParseBatchSymbolIDsSplitsOnlyScalarShorthand(t *testing.T) {
	got, ok := parseBatchSymbolIDs(" first, second ")
	want := []string{"first", "second"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("parseBatchSymbolIDs() = (%#v, %v), want (%#v, true)", got, ok, want)
	}
	if _, ok := parseBatchSymbolIDs([]any{"valid", 42}); ok {
		t.Fatal("mixed-type ID array unexpectedly accepted")
	}
}

func TestFacadeReadSymbolsKeepsGenericIDsAtomicThroughResolution(t *testing.T) {
	ids := []string{
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.sink",
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.sink_matched",
	}
	g := graph.New()
	for i, id := range ids {
		g.AddNode(&graph.Node{
			ID: id, Name: []string{"sink", "sink_matched"}[i], Kind: graph.KindMethod,
			FilePath: "crates/searcher/src/searcher/glue.rs",
		})
	}
	registry := newFacadeRegistry()
	var forwarded map[string]any
	registry.capture(mcpgo.NewTool("batch_symbols", mcpgo.WithString("ids", mcpgo.Required())), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		forwarded = req.GetArguments()
		return mcpgo.NewToolResultJSON(forwarded)
	})
	server := &Server{
		engine: query.NewEngine(g), graph: g, facades: registry,
		localization: newLocalizationTerminalState(),
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"target": map[string]any{"symbols": []any{ids[0], ids[1]}},
	}

	result, err := server.handleFacade(context.Background(), "read", req)
	if err != nil || result == nil || result.IsError {
		t.Fatalf("read facade failed: result=%#v err=%v", result, err)
	}
	got, ok := parseBatchSymbolIDs(forwarded["ids"])
	if !ok || !reflect.DeepEqual(got, ids) {
		t.Fatalf("forwarded ids = %#v, want atomic generic IDs %#v", forwarded["ids"], ids)
	}
}

func BenchmarkReadFileResponseCap(b *testing.B) {
	content := []byte(strings.Repeat("λ", 1<<20))
	const maxChars = 4096
	b.SetBytes(int64(len(content)))
	b.ReportAllocs()
	var response []byte
	for i := 0; i < b.N; i++ {
		response, _ = capReadFileContent(content, maxChars, false)
	}
	if len(response) > maxChars || !utf8.Valid(response) {
		b.Fatalf("invalid bounded response: bytes=%d valid_utf8=%v", len(response), utf8.Valid(response))
	}
	b.ReportMetric(float64(len(response)), "response_bytes")
}

func TestFacadeCompactDescriptionsAndOperationSchemasAdvertiseTextAndControls(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: FacadeSurfaceVersion})

	// 1. Verify compact tools/list surfaces key windowing/scoping/output controls
	// on read and search within the compact ceiling (re-based 14950 → 15350
	// alongside the 15400 ceiling when edit.changes.items gained flat typed
	// properties in #2601; measured 15325 bytes).
	reply := srv.MCPServer().HandleMessage(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	require.NotNil(t, reply)
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), 15350, "compact tools/list should leave headroom below the 15400 byte ceiling")

	var listed struct {
		Result struct {
			Tools []mcpgo.Tool `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &listed))

	byName := make(map[string]mcpgo.Tool, len(listed.Result.Tools))
	for _, tool := range listed.Result.Tools {
		byName[tool.Name] = tool
	}
	// Some catalogs (including OMP) display only the first description line.
	for name, tokens := range map[string][]string{
		"search":       {"text", "literal by default", "options.regexp:true", "files", "filenames"},
		"edit":         {"batch", "changes:[", `op:"edit_file"`, "path", "old_string", "new_string"},
		"capabilities": {`domain:"edit"`, `operation:"batch"`, `detail:"schema"`},
	} {
		first, _, _ := strings.Cut(byName[name].Description, "\n")
		for _, token := range tokens {
			require.Contains(t, first, token, "%s hides %q from first-line catalogs", name, token)
		}
	}
	readTool, ok := byName["read"]
	require.True(t, ok, "compact tools/list missing read")
	readOpts := readTool.InputSchema.Properties["options"].(map[string]any)
	readOptsDesc, _ := readOpts["description"].(string)
	for _, token := range []string{"read.file", "offset", "limit", "max_chars", "if_none_match", "new_user_task=true"} {
		require.Contains(t, readOptsDesc, token, "read.options description missing %q", token)
	}
	readOut := readTool.InputSchema.Properties["output"].(map[string]any)
	readOutDesc, _ := readOut["description"].(string)
	for _, token := range []string{"format", "max_bytes"} {
		require.Contains(t, readOutDesc, token, "read.output description missing %q", token)
	}

	searchTool, ok := byName["search"]
	require.True(t, ok, "compact tools/list missing search")
	searchOpts := searchTool.InputSchema.Properties["options"].(map[string]any)
	searchOptsDesc, _ := searchOpts["description"].(string)
	for _, token := range []string{"path", "limit", "repo", "project", "scope", "regexp"} {
		require.Contains(t, searchOptsDesc, token, "search.options description missing %q", token)
	}
	searchOut := searchTool.InputSchema.Properties["output"].(map[string]any)
	searchOutDesc, _ := searchOut["description"].(string)
	for _, token := range []string{"format", "max_bytes"} {
		require.Contains(t, searchOutDesc, token, "search.output description missing %q", token)
	}

	// 2. Verify capabilities(detail:"schema") advertises output.format with exact
	// enum ["json","text","gcx","toon"], output.max_bytes, and output.max_tokens
	// on read.file and search.text without changing the envelope structure.
	for _, tc := range []struct {
		domain string
		op     string
	}{
		{domain: "read", op: "file"},
		{domain: "search", op: "text"},
	} {
		t.Run(tc.domain+"."+tc.op, func(t *testing.T) {
			req := mcpgo.CallToolRequest{}
			req.Params.Name = "capabilities"
			req.Params.Arguments = map[string]any{
				"domain":    tc.domain,
				"operation": tc.op,
				"detail":    "schema",
			}
			res, callErr := srv.handleCapabilities(context.Background(), req)
			require.NoError(t, callErr)
			require.NotNil(t, res)
			require.False(t, res.IsError, toolResultText(res))

			body, hasText := singleTextContent(res)
			require.True(t, hasText)
			var env map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &env))

			// Envelope structure remains unchanged; no $defs hoisting introduced.
			require.Equal(t, tc.domain, env["domain"])
			require.Equal(t, tc.op, env["operation"])
			_, hasDefs := env["$defs"]
			require.False(t, hasDefs)
			_, hasRequestShape := env["request_shape"]
			require.True(t, hasRequestShape, "capabilities(detail:schema) must keep request_shape at top level")

			inputSchema, ok := env["input_schema"].(map[string]any)
			require.True(t, ok, "capabilities(detail:schema) must return input_schema at top level: %#v", env)
			_, schemaHasDefs := inputSchema["$defs"]
			require.False(t, schemaHasDefs)
			props, ok := inputSchema["properties"].(map[string]any)
			require.True(t, ok)
			outputObj, ok := props["output"].(map[string]any)
			require.True(t, ok, "%s.%s schema missing output container", tc.domain, tc.op)
			outProps, ok := outputObj["properties"].(map[string]any)
			require.True(t, ok)

			formatProp, ok := outProps["format"].(map[string]any)
			require.True(t, ok, "%s.%s schema missing output.format", tc.domain, tc.op)
			require.Equal(t, "string", formatProp["type"])
			require.Equal(t, []any{"json", "text", "gcx", "toon"}, formatProp["enum"])

			maxBytesProp, ok := outProps["max_bytes"].(map[string]any)
			require.True(t, ok, "%s.%s schema missing output.max_bytes", tc.domain, tc.op)
			require.Equal(t, "number", maxBytesProp["type"])

			maxTokensProp, ok := outProps["max_tokens"].(map[string]any)
			require.True(t, ok, "%s.%s schema missing output.max_tokens", tc.domain, tc.op)
			require.Equal(t, "number", maxTokensProp["type"])
		})
	}
}
