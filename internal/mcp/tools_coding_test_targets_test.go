package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// newTestTargetsServer builds a graph where one symbol is exercised by three
// test functions across two files, plus one uncovered symbol. EdgeTests runs
// test-function -> symbol-under-test, which is the fast path GetTesters walks.
func newTestTargetsServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkg/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "pkg/a.go"})
	g.AddNode(&graph.Node{ID: "pkg/u.go::Uncovered", Kind: graph.KindFunction, Name: "Uncovered", FilePath: "pkg/u.go"})

	// Deliberately declared out of alphabetical order so a stable response
	// cannot come from insertion order alone.
	for _, tc := range []struct{ id, name, file string }{
		{"pkg/b_test.go::TestBeta", "TestBeta", "pkg/b_test.go"},
		{"pkg/a_test.go::TestZeta", "TestZeta", "pkg/a_test.go"},
		{"pkg/a_test.go::TestAlpha", "TestAlpha", "pkg/a_test.go"},
	} {
		g.AddNode(&graph.Node{ID: tc.id, Kind: graph.KindFunction, Name: tc.name, FilePath: tc.file})
		g.AddEdge(&graph.Edge{From: tc.id, To: "pkg/a.go::A", Kind: graph.EdgeTests})
	}

	return &Server{
		engine:     query.NewEngine(g),
		graph:      g,
		session:    newSessionState(),
		tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)},
		sessions:   newSessionMap(),
		toolScopes: newScopeRegistry(),
	}
}

func testTargetsText(t *testing.T, s *Server, args map[string]any) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := s.handleGetTestTargets(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError)
	tc, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return tc.Text
}

// TestGetTestTargets_CompactIsText is the regression test for the Stop hook's
// raw-JSON leak: the tool has always been asked for compact:true and, before
// the compact branch existed, silently answered with a JSON payload.
func TestGetTestTargets_CompactIsText(t *testing.T) {
	s := newTestTargetsServer(t)
	out := testTargetsText(t, s, map[string]any{
		"ids":     "pkg/a.go::A,pkg/u.go::Uncovered",
		"compact": true,
	})

	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("compact output is still JSON:\n%s", out)
	}
	var discard any
	if json.Unmarshal([]byte(out), &discard) == nil {
		t.Errorf("compact output should not parse as JSON:\n%s", out)
	}

	for _, want := range []string{
		"pkg/a_test.go TestAlpha TestZeta", // one line per file, functions sorted
		"pkg/b_test.go TestBeta",
		"run: go test -run 'TestAlpha|TestZeta' ./pkg/",
		"without static links: pkg/u.go::Uncovered",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("compact output missing %q\n---\n%s", want, out)
		}
	}
}

// TestGetTestTargets_CompactIsDeterministic guards the map-iteration bug: both
// the test-file set and each file's function set were ranged as maps, so the
// response — and the `-run A|B` join baked into run_commands — differed per
// call. That makes the payload unhashable and the CLI output unstable.
func TestGetTestTargets_CompactIsDeterministic(t *testing.T) {
	s := newTestTargetsServer(t)
	args := map[string]any{"ids": "pkg/a.go::A", "compact": true}

	first := testTargetsText(t, s, args)
	for i := 0; i < 20; i++ {
		if got := testTargetsText(t, s, args); got != first {
			t.Fatalf("output varied between calls\ncall 0:\n%s\ncall %d:\n%s", first, i+1, got)
		}
	}
}

// TestGetTestTargets_CompactNoTargets pins the exact sentinel the Stop hook's
// suppression guard tests for.
func TestGetTestTargets_CompactNoTargets(t *testing.T) {
	s := newTestTargetsServer(t)
	out := testTargetsText(t, s, map[string]any{
		"ids":     "pkg/u.go::Uncovered",
		"compact": true,
	})
	if !strings.HasPrefix(out, "no statically linked tests found\n") {
		t.Errorf("expected the no-targets sentinel to lead the output, got:\n%s", out)
	}
	// Keep the IDs with no static link visible alongside the sentinel.
	if !strings.Contains(out, "without static links: pkg/u.go::Uncovered") {
		t.Errorf("expected the uncovered list alongside the sentinel:\n%s", out)
	}
}

// TestDetectChanges_EchoesMeasuredScope pins the scope echo the Stop briefing
// needs in order to name the tree it was answered about. It cannot derive this
// from its own cwd: diffRepoScope resolves the tree as explicit-selector →
// lone-tracked-repo → session cwd, so a cwd-derived label can name a repo the
// diff never touched.
func TestDetectChanges_EchoesMeasuredScope(t *testing.T) {
	g := graph.New()
	s := &Server{
		graph:   g,
		engine:  query.NewEngine(g),
		session: newSessionState(),
	}

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"format": "json"}
	res, err := s.handleDetectChanges(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError)
	tc, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)

	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(tc.Text), &payload))
	// The handler default, and the "." fallback when no repo resolves.
	require.Equal(t, "unstaged", payload["scope"])
	require.Equal(t, ".", payload["repo_root"])
	require.Contains(t, payload, "repo")
}

// TestGetTestTargets_JSONShapeUnchanged locks the non-compact contract that
// `gortex affected` and `gortex edit tests` parse.
func TestGetTestTargets_JSONShapeUnchanged(t *testing.T) {
	s := newTestTargetsServer(t)
	out := testTargetsText(t, s, map[string]any{"ids": "pkg/a.go::A", "format": "json"})

	var payload struct {
		TestTargets []struct {
			File      string   `json:"file"`
			Functions []string `json:"functions"`
		} `json:"test_targets"`
		RunCommands []string `json:"run_commands"`
		TotalFiles  int      `json:"total_files"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("non-compact output must stay JSON: %v\n%s", err, out)
	}
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &fields))
	require.NotContains(t, fields, "inferred_candidates")
	require.NotContains(t, fields, "inferred_run_commands")
	require.Len(t, payload.TestTargets, 2)
	// Sorting applies to the JSON path too — it was nondeterministic before.
	require.Equal(t, "pkg/a_test.go", payload.TestTargets[0].File)
	require.Equal(t, []string{"TestAlpha", "TestZeta"}, payload.TestTargets[0].Functions)
	require.NotEmpty(t, payload.RunCommands)
}

func TestGetTestTargetsIndirectRustTests(t *testing.T) {
	s := newTestTargetsServer(t)
	const seed = "repro/src/lib.rs::Service.cleanup"
	const wrapper = "repro/src/lib.rs::Service.recover"
	const integration = "repro/tests/controls.rs::integration_calls_cleanup"
	const inline = "repro/src/lib.rs::inline_calls_cleanup"
	s.graph.AddNode(&graph.Node{ID: seed, Kind: graph.KindMethod, Name: "cleanup", FilePath: "repro/src/lib.rs", Language: "rust"})
	s.graph.AddNode(&graph.Node{ID: wrapper, Kind: graph.KindMethod, Name: "recover", FilePath: "repro/src/lib.rs", Language: "rust"})
	s.graph.AddNode(&graph.Node{ID: integration, Kind: graph.KindFunction, Name: "integration_calls_cleanup", FilePath: "repro/tests/controls.rs", Language: "rust"})
	s.graph.AddNode(&graph.Node{ID: inline, Kind: graph.KindFunction, Name: "inline_calls_cleanup", FilePath: "repro/src/lib.rs", Language: "rust", Meta: map[string]any{"is_test": true}})
	s.graph.AddEdge(&graph.Edge{From: wrapper, To: seed, Kind: graph.EdgeCalls, Confidence: 1})
	for _, from := range []string{integration, inline} {
		s.graph.AddEdge(&graph.Edge{From: from, To: wrapper, Kind: graph.EdgeCalls, Confidence: 1})
	}

	out := testTargetsText(t, s, map[string]any{"ids": seed, "depth": 8})
	require.Contains(t, out, "1/1 changed symbols have statically linked tests")
	require.Contains(t, out, "repro/tests/controls.rs")
	require.Contains(t, out, "integration_calls_cleanup")
	require.Contains(t, out, "inline_calls_cleanup")
}

func TestGetTestTargetsDirectAndIndirectTests(t *testing.T) {
	s := newTestTargetsServer(t)
	const helper = "pkg/s.go::Helper"
	const wrapper = "pkg/app.go::Greet"
	const direct = "pkg/s_test.go::TestHelper"
	const indirect = "pkg/app_test.go::TestGreet"
	s.graph.AddNode(&graph.Node{ID: helper, Kind: graph.KindFunction, Name: "Helper", FilePath: "pkg/s.go"})
	s.graph.AddNode(&graph.Node{ID: wrapper, Kind: graph.KindFunction, Name: "Greet", FilePath: "pkg/app.go"})
	s.graph.AddNode(&graph.Node{ID: direct, Kind: graph.KindFunction, Name: "TestHelper", FilePath: "pkg/s_test.go"})
	s.graph.AddNode(&graph.Node{ID: indirect, Kind: graph.KindFunction, Name: "TestGreet", FilePath: "pkg/app_test.go"})
	s.graph.AddEdge(&graph.Edge{From: direct, To: helper, Kind: graph.EdgeCalls, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: direct, To: helper, Kind: graph.EdgeTests})
	s.graph.AddEdge(&graph.Edge{From: wrapper, To: helper, Kind: graph.EdgeCalls, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: indirect, To: wrapper, Kind: graph.EdgeCalls, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: indirect, To: wrapper, Kind: graph.EdgeTests})

	out := testTargetsText(t, s, map[string]any{"ids": helper})
	require.Contains(t, out, "pkg/s_test.go")
	require.Contains(t, out, "pkg/app_test.go")
	require.Contains(t, out, "TestGreet")
}
