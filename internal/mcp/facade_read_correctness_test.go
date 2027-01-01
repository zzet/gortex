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

func TestFacadeReadFileRejectsUnsupportedOptions(t *testing.T) {
	srv, _ := setupTestServer(t)
	spec, ok := srv.facades.operation("read", "file")
	require.True(t, ok)
	for _, test := range []struct {
		name  string
		input map[string]any
		want  string
	}{
		{"options line_range", map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "options": map[string]any{"line_range": []any{2, 4}}}, "options.line_range"},
		{"window line_range", map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "options": map[string]any{"window": map[string]any{"line_range": []any{2, 4}}}}, "options.window.line_range"},
		{"misspelled limit", map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "limt": 2}, "limt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := srv.validateFacadeInput(spec, test.input)
			require.NotNil(t, result)
			require.True(t, result.IsError)
			var structured StructuredError
			require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &structured))
			require.Equal(t, ErrCodeInvalidArgument, structured.ErrorCode)
			require.Equal(t, test.want, structured.Data["field"])
			require.Contains(t, structured.Message, test.want)
			require.Contains(t, structured.Message, "offset:120,limit:41")
			require.Contains(t, structured.Message, `capabilities(domain:"read",operation:"file",detail:"schema")`)
		})
	}
	// Rejected before dispatch: the error carries no file content.
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "read"
	req.Params.Arguments = map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "options": map[string]any{"line_range": []any{2, 4}}, "output": map[string]any{"format": "json"}}
	res, err := srv.handleFacade(context.Background(), "read", req)
	require.NoError(t, err)
	require.True(t, res.IsError, toolResultText(res))
	require.Contains(t, toolResultText(res), "options.line_range")
	require.NotContains(t, toolResultText(res), "func helper")
}

func TestFacadeReadFileSupportedWindowAliases(t *testing.T) {
	srv, _ := setupTestServer(t)
	call := func(options map[string]any) map[string]any {
		t.Helper()
		req := mcpgo.CallToolRequest{}
		req.Params.Name = "read"
		req.Params.Arguments = map[string]any{"operation": "file", "target": map[string]any{"file": "main.go"}, "options": options, "output": map[string]any{"format": "json"}}
		res, err := srv.handleFacade(context.Background(), "read", req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		return unmarshalResult(t, res)
	}
	for _, test := range []struct {
		name    string
		options map[string]any
		want    string
	}{
		{"canonical", map[string]any{"offset": 3, "limit": 2}, "type Config struct {\n\tPort int"},
		{"window", map[string]any{"window": map[string]any{"offset": 7, "limit": 1}}, "func main() {"},
		{"line", map[string]any{"line": 11}, "func helper() {}"},
		{"start_line", map[string]any{"start_line": 8, "end_line": 9}, "\thelper()\n}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, call(test.options)["content"])
		})
	}
	require.Equal(t, "type Config struct {\n\tPort int", call(map[string]any{"new_user_task": true, "offset": 3, "limit": 2})["content"])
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

func TestReadSymbolsFileReturnsSymbolInventory(t *testing.T) {
	srv, _ := setupTestServer(t)
	call := func(args map[string]any) *mcpgo.CallToolResult {
		t.Helper()
		req := mcpgo.CallToolRequest{}
		req.Params.Name = "read"
		req.Params.Arguments = args
		res, err := srv.handleFacade(context.Background(), "read", req)
		require.NoError(t, err)
		return res
	}

	metadataOnly := call(map[string]any{
		"operation": "symbols",
		"target":    map[string]any{"file": "main.go"},
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, metadataOnly.IsError, toolResultText(metadataOnly))
	payload := unmarshalResult(t, metadataOnly)
	require.NotContains(t, payload, "content", "read.symbols target.file must return a symbol inventory, not file contents")
	rows, ok := payload["symbols"].([]any)
	require.True(t, ok, "read.symbols target.file must return symbols rows: %s", toolResultText(metadataOnly))
	require.Equal(t, float64(len(rows)), payload["total"])

	ids := make([]string, 0, len(rows))
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		require.True(t, ok)
		id, _ := row["id"].(string)
		require.NotEmpty(t, id, "each inventory row must carry its symbol ID")
		require.NotContains(t, row, "source", "target.file must default to a metadata-only inventory")
		ids = append(ids, id)
	}
	require.ElementsMatch(t, []string{
		"main.go::Config",
		"main.go::Config.Port",
		"main.go::main",
		"main.go::helper",
	}, ids)

	explicitlyMetadataOnly := call(map[string]any{
		"operation": "symbols",
		"target":    map[string]any{"file": "main.go"},
		"options":   map[string]any{"include_source": false},
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, explicitlyMetadataOnly.IsError, toolResultText(explicitlyMetadataOnly))
	explicitPayload := unmarshalResult(t, explicitlyMetadataOnly)
	explicitRows, ok := explicitPayload["symbols"].([]any)
	require.True(t, ok)
	for _, raw := range explicitRows {
		row, ok := raw.(map[string]any)
		require.True(t, ok)
		require.NotContains(t, row, "source", "options.include_source:false must stay metadata-only")
	}

	withSource := call(map[string]any{
		"operation": "symbols",
		"target":    map[string]any{"file": "main.go"},
		"options":   map[string]any{"include_source": true},
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, withSource.IsError, toolResultText(withSource))
	require.Contains(t, toolResultText(withSource), "func helper() {}",
		"options.include_source:true opts into source for target.file")

	// The selector-driven default still reads the file body; only read.symbols
	// resolves the file to its definitions.
	fileRead := call(map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "main.go"},
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, fileRead.IsError, toolResultText(fileRead))
	require.Contains(t, unmarshalResult(t, fileRead), "content")
}

func TestReadSymbolsFileRefusalsAndCapabilityAgree(t *testing.T) {
	srv, _ := setupTestServer(t)
	spec, ok := srv.facades.operation("read", "symbols")
	require.True(t, ok)
	capability := srv.facadeCapability(spec, "schema")
	schema := facadeSchemaMapForTest(t, capability["input_schema"])
	target := schema["properties"].(map[string]any)["target"].(map[string]any)
	require.Contains(t, target["properties"], "file", "read.symbols capability must advertise target.file")
	require.NoError(t, validateFacadeSchema(schema, map[string]any{
		"operation": "symbols",
		"target":    map[string]any{"file": "main.go"},
	}, "$"))
	require.NoError(t, validateFacadeSchema(schema, capability["request_shape"], "$"))

	call := func(file any) *mcpgo.CallToolResult {
		t.Helper()
		req := mcpgo.CallToolRequest{}
		req.Params.Name = "read"
		req.Params.Arguments = map[string]any{
			"operation": "symbols",
			"target":    map[string]any{"file": file},
		}
		res, err := srv.handleFacade(context.Background(), "read", req)
		require.NoError(t, err)
		return res
	}

	missing := call("missing.go")
	require.True(t, missing.IsError, "an unindexed file must fail: %s", toolResultText(missing))
	var structured StructuredError
	require.NoError(t, json.Unmarshal([]byte(toolResultText(missing)), &structured))
	require.Equal(t, ErrCodeFileNotIndexed, structured.ErrorCode)

	for _, invalidFile := range []any{"../main.go", 3, ""} {
		invalid := call(invalidFile)
		require.True(t, invalid.IsError, "invalid target.file %v must fail: %s", invalidFile, toolResultText(invalid))
		var invalidErr StructuredError
		require.NoError(t, json.Unmarshal([]byte(toolResultText(invalid)), &invalidErr))
		require.Equal(t, ErrCodeInvalidArgument, invalidErr.ErrorCode)
	}
}

func TestParseBatchSymbolIDsKeepsArrayElementsAtomic(t *testing.T) {
	want := []string{
		"crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run",
		"crates/printer/src/util.rs::Replacer<M>.replace_all",
		"src/a,b.cpp::Foo::operator<",
	}
	for name, raw := range map[string]any{
		"json array":       []any{want[0], want[1], want[2]},
		"typed array":      append([]string(nil), want...),
		"facade transport": `["crates/searcher/src/searcher/glue.rs::MultiLine<'s, M, S>.run","crates/printer/src/util.rs::Replacer<M>.replace_all","src/a,b.cpp::Foo::operator<"]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := parseBatchSymbolIDs(raw)
			if !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("parseBatchSymbolIDs(%T) = (%#v, %v), want (%#v, true)", raw, got, ok, want)
			}
			require.Equal(t, want, splitSymbolIDField(raw))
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

func TestRustOutlineSymbolSelectors(t *testing.T) {
	const method = "src/table.rs::Table<'a, K, V>.get"
	const caller = "src/use.rs::lookup"
	const other = "src/a,b.rs::other"
	g := graph.New()
	g.AddNode(&graph.Node{
		ID: method, Name: "get", FilePath: "src/table.rs", Kind: graph.KindMethod,
		Language: "rust", Meta: map[string]any{"signature": "fn get(&self, key: K) -> V"},
	})
	g.AddNode(&graph.Node{ID: caller, Name: "lookup", FilePath: "src/use.rs", Kind: graph.KindFunction})
	g.AddNode(&graph.Node{ID: other, Name: "other", FilePath: "src/a,b.rs", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: caller, To: method, Kind: graph.EdgeCalls})
	srv := gateServer(t, g)
	call := func(tool, operation, field string, selector map[string]any) map[string]any {
		t.Helper()
		req := makeReq(tool, map[string]any{
			"operation": operation, field: selector, "output": map[string]any{"format": "json"},
		})
		res, err := srv.handleFacade(t.Context(), tool, req)
		require.NoError(t, err)
		return unmarshalResult(t, res)
	}

	outline := call("read", "symbols", "target", map[string]any{"file": "src/table.rs"})
	rows := outline["symbols"].([]any)
	require.Len(t, rows, 1)
	id := rows[0].(map[string]any)["id"].(string)
	require.Equal(t, method, id)

	single := map[string]any{"symbol": id}
	plan := call("change", "edit_plan", "target", single)
	require.Equal(t, "src/table.rs", plan["edit_order"].([]any)[0].(map[string]any)["file"])
	contract := call("change", "contract", "target", single)
	changed := contract["changed_symbols"].([]any)
	require.Len(t, changed, 1)
	require.Equal(t, id, changed[0].(map[string]any)["id"])

	batch := map[string]any{"symbols": []any{id, other}}
	impact := call("change", "impact", "target", batch)
	require.Empty(t, impact["unresolved_ids"])
	require.Positive(t, impact["total_affected"])
	tests := call("change", "tests", "target", batch)
	require.Equal(t, []any{id, other}, tests["uncovered"])

	verify := call("change", "verify", "source", map[string]any{
		"changes": []any{map[string]any{"symbol_id": id, "new_signature": "fn get(&self) -> V"}},
	})
	require.Empty(t, verify["errors"])
	violations := verify["violations"].([]any)
	require.Len(t, violations, 1)
	require.Equal(t, caller, violations[0].(map[string]any)["symbol_id"])
}

func TestRustSymbolSelectorLists(t *testing.T) {
	const first = "src/lib.rs::Table<'a, Result<K, V>, fn(K, V) -> V, [u8; 2]>.get"
	const second = "src/other.rs::Pair<(A, B), C>.set"
	const projected = "src/lib.rs::Wrap<<T as Trait<K, V>>::Item, U>.get"
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{first, []string{first}},
		{" " + first + " , " + second, []string{first, second}},
		{"f(A,B),g[K,V],h{a,b}", []string{"f(A,B)", "g[K,V]", "h{a,b}"}},
		{"first, second", []string{"first", "second"}},
		{"operator<,next", []string{"operator<", "next"}},
		{"Foo::operator<,Foo::operator>", []string{"Foo::operator<", "Foo::operator>"}},
		{"Foo.< , Foo.>", []string{"Foo.<", "Foo.>"}},
		{"Foo.<=,Foo.<=>,Foo.>", []string{"Foo.<=", "Foo.<=>", "Foo.>"}},
		{"Foo::operator<<," + projected + ",Foo::operator>>", []string{"Foo::operator<<", projected, "Foo::operator>>"}},
	} {
		got, ok := parseBatchSymbolIDs(tc.raw)
		require.True(t, ok)
		require.Equal(t, tc.want, got)
		require.Equal(t, tc.want, splitSymbolIDField(tc.raw))
	}
	_, err := facadeChangeTargetIDs(first+","+second, true)
	require.Error(t, err, "a singular selector must still reject a real list")
	_, ok := parseBatchSymbolIDs(first + ",," + second)
	require.False(t, ok, "strict batches must still reject empty selectors")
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
	// properties in #2601; measured 15325 bytes; bound aligned to the 15400
	// ceiling when the change/review tool descriptions began naming
	// source.scope and options.base_ref, measured 15400 bytes).
	reply := srv.MCPServer().HandleMessage(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	require.NotNil(t, reply)
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), 15_400, "compact tools/list should fit the 15400 byte ceiling")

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
