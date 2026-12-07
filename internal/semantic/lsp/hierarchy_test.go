package lsp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestLSP_Provider_PromotesCallEdgeViaCallHierarchy(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "main.go"),
		[]byte("package main\n\nfunc Hello() string { return \"\" }\n\nfunc Caller() { _ = Hello() }\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		// Return one item — the Caller function.
		return []CallHierarchyItem{{
			Name: "Caller", Kind: 12,
			URI:            pathToURI(filepath.Join(repoRoot, "main.go")),
			Range:          Range{Start: Position{Line: 4, Character: 0}, End: Position{Line: 4, Character: 30}},
			SelectionRange: Range{Start: Position{Line: 4, Character: 5}, End: Position{Line: 4, Character: 11}},
		}}, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyOutgoingCall{{
			To: CallHierarchyItem{
				Name: "Hello", Kind: 12,
				URI:            pathToURI(filepath.Join(repoRoot, "main.go")),
				Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 2, Character: 30}},
				SelectionRange: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 10}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "main.go::Hello", Kind: graph.KindFunction, Name: "Hello",
		FilePath: "main.go", StartLine: 3, EndLine: 3, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "main.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: "main.go", StartLine: 5, EndLine: 5, Language: "go",
	})
	g.AddEdge(&graph.Edge{
		From: "main.go::Caller", To: "main.go::Hello", Kind: graph.EdgeCalls,
		Confidence: 0.7, ConfidenceLabel: "INFERRED", Origin: graph.OriginTextMatched,
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var found *graph.Edge
	for _, e := range g.GetOutEdges("main.go::Caller") {
		if e.Kind == graph.EdgeCalls && e.To == "main.go::Hello" {
			found = e
			break
		}
	}
	require.NotNil(t, found, "expected EdgeCalls Caller→Hello")
	assert.Equal(t, graph.OriginLSPResolved, found.Origin,
		"call hierarchy should promote call origin to lsp_resolved")
}

func TestLSP_Provider_AddsImplementsViaTypeHierarchy(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "shape.ts"),
		[]byte("interface Shape { area(): number }\nclass Circle implements Shape { area() { return 0 } }\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/implementation", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareTypeHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []TypeHierarchyItem{{
			Name:           "Shape",
			URI:            pathToURI(filepath.Join(repoRoot, "shape.ts")),
			SelectionRange: Range{Start: Position{Line: 0, Character: 10}, End: Position{Line: 0, Character: 15}},
		}}, nil
	})
	server.handle("typeHierarchy/subtypes", func(params json.RawMessage) (any, *jsonRPCError) {
		return []TypeHierarchyItem{{
			Name:           "Circle",
			URI:            pathToURI(filepath.Join(repoRoot, "shape.ts")),
			SelectionRange: Range{Start: Position{Line: 1, Character: 6}, End: Position{Line: 1, Character: 12}},
		}}, nil
	})
	server.handle("typeHierarchy/supertypes", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"typescript"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "shape.ts::Shape", Kind: graph.KindInterface, Name: "Shape",
		FilePath: "shape.ts", StartLine: 1, EndLine: 1, Language: "typescript",
	})
	g.AddNode(&graph.Node{
		ID: "shape.ts::Circle", Kind: graph.KindType, Name: "Circle",
		FilePath: "shape.ts", StartLine: 2, EndLine: 2, Language: "typescript",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var impl *graph.Edge
	for _, e := range g.GetOutEdges("shape.ts::Circle") {
		if e.Kind == graph.EdgeImplements && e.To == "shape.ts::Shape" {
			impl = e
			break
		}
	}
	require.NotNil(t, impl, "expected EdgeImplements Circle→Shape from typeHierarchy/subtypes")
}

func TestLSP_Provider_AddsExtendsViaTypeHierarchySupertypes(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "h.ts"),
		[]byte("class Animal {}\nclass Dog extends Animal {}\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/implementation", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareTypeHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []TypeHierarchyItem{{
			Name:           "Dog",
			URI:            pathToURI(filepath.Join(repoRoot, "h.ts")),
			SelectionRange: Range{Start: Position{Line: 1, Character: 6}, End: Position{Line: 1, Character: 9}},
		}}, nil
	})
	server.handle("typeHierarchy/supertypes", func(params json.RawMessage) (any, *jsonRPCError) {
		return []TypeHierarchyItem{{
			Name:           "Animal",
			URI:            pathToURI(filepath.Join(repoRoot, "h.ts")),
			SelectionRange: Range{Start: Position{Line: 0, Character: 6}, End: Position{Line: 0, Character: 12}},
		}}, nil
	})
	server.handle("typeHierarchy/subtypes", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"typescript"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "h.ts::Animal", Kind: graph.KindType, Name: "Animal",
		FilePath: "h.ts", StartLine: 1, EndLine: 1, Language: "typescript",
	})
	g.AddNode(&graph.Node{
		ID: "h.ts::Dog", Kind: graph.KindType, Name: "Dog",
		FilePath: "h.ts", StartLine: 2, EndLine: 2, Language: "typescript",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var ext *graph.Edge
	for _, e := range g.GetOutEdges("h.ts::Dog") {
		if e.Kind == graph.EdgeExtends && e.To == "h.ts::Animal" {
			ext = e
			break
		}
	}
	require.NotNil(t, ext, "expected EdgeExtends Dog→Animal from typeHierarchy/supertypes")
}

func TestLSP_Provider_AddsMissingCallEdgeViaCallHierarchy(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "main.go"),
		[]byte("package main\n\nfunc Hello() string { return \"\" }\n\nfunc Caller() { _ = Hello() }\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyItem{{
			Name:           "Caller",
			URI:            pathToURI(filepath.Join(repoRoot, "main.go")),
			SelectionRange: Range{Start: Position{Line: 4, Character: 5}, End: Position{Line: 4, Character: 11}},
		}}, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyOutgoingCall{{
			To: CallHierarchyItem{
				Name:           "Hello",
				URI:            pathToURI(filepath.Join(repoRoot, "main.go")),
				SelectionRange: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 10}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "main.go::Hello", Kind: graph.KindFunction, Name: "Hello",
		FilePath: "main.go", StartLine: 3, EndLine: 3, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "main.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: "main.go", StartLine: 5, EndLine: 5, Language: "go",
	})
	// No pre-existing call edge — provider should ADD one.

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var added *graph.Edge
	for _, e := range g.GetOutEdges("main.go::Caller") {
		if e.Kind == graph.EdgeCalls && e.To == "main.go::Hello" {
			added = e
			break
		}
	}
	require.NotNil(t, added, "expected newly-added EdgeCalls Caller→Hello from LSP call hierarchy")
}

// Regression: a synthesized call-hierarchy edge must (a) attach to the
// caller FUNCTION node — not a `#param:` node sharing the declaration
// line — and (b) be stamped at the call-expression line the server
// reported in fromRanges, not at the caller's declaration line.
func TestLSP_Provider_IncomingCallStampsCallSiteNotDeclaration(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "q.go"),
		[]byte("package b\n\nfunc (q queryBinding) Name() string { return \"query\" }\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "t.go"),
		[]byte("package b\n\n\n\n\n\n\n\n\nfunc TestFoo(t *T, b Binding) {\n\tx := b\n\t_ = x.Name()\n\t_ = x\n\t_ = x.Name()\n}\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyItem{{
			Name: "Name", Kind: 6,
			URI:            pathToURI(filepath.Join(repoRoot, "q.go")),
			Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 2, Character: 50}},
			SelectionRange: Range{Start: Position{Line: 2, Character: 22}, End: Position{Line: 2, Character: 26}},
		}}, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyOutgoingCall{}, nil
	})
	server.handle("callHierarchy/incomingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		// Caller item points at TestFoo's declaration line (0-based 9);
		// the actual call expressions are on 0-based lines 11 and 13.
		return []CallHierarchyIncomingCall{{
			From: CallHierarchyItem{
				Name: "TestFoo", Kind: 12,
				URI:            pathToURI(filepath.Join(repoRoot, "t.go")),
				Range:          Range{Start: Position{Line: 9, Character: 0}, End: Position{Line: 14, Character: 1}},
				SelectionRange: Range{Start: Position{Line: 9, Character: 5}, End: Position{Line: 9, Character: 12}},
			},
			FromRanges: []Range{
				{Start: Position{Line: 11, Character: 6}, End: Position{Line: 11, Character: 14}},
				{Start: Position{Line: 13, Character: 6}, End: Position{Line: 13, Character: 14}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "q.go::queryBinding.Name", Kind: graph.KindMethod, Name: "Name",
		FilePath: "q.go", StartLine: 3, EndLine: 3, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "t.go::TestFoo", Kind: graph.KindFunction, Name: "TestFoo",
		FilePath: "t.go", StartLine: 10, EndLine: 15, Language: "go",
	})
	// Param decoy: shares the declaration line with a zero-height span,
	// so the generic innermost matcher would pick it over the function.
	g.AddNode(&graph.Node{
		ID: "t.go::TestFoo#param:t", Kind: graph.KindParam, Name: "t",
		FilePath: "t.go", StartLine: 10, EndLine: 10, Language: "go",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	assert.Empty(t, g.GetOutEdges("t.go::TestFoo#param:t"),
		"no call edge may attach to the #param: decoy node")

	var lines []int
	for _, e := range g.GetOutEdges("t.go::TestFoo") {
		if e.Kind == graph.EdgeCalls && e.To == "q.go::queryBinding.Name" {
			lines = append(lines, e.Line)
			assert.Equal(t, "t.go", e.FilePath, "edge must be anchored in the caller's file")
			assert.Equal(t, graph.OriginLSPResolved, e.Origin)
		}
	}
	assert.ElementsMatch(t, []int{12, 14}, lines,
		"one edge per call-site line from fromRanges (1-based), not the declaration line 10")
}

// Regression (outgoing direction): the callee item must match the callee
// method node — not `<callee>#param:<name>` — and the added edge must be
// stamped at the call site inside the caller.
func TestLSP_Provider_OutgoingCallMatchesCallableAndStampsCallSite(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "m.go"),
		[]byte("package h\n\nfunc (c *Context) Header(key, value string) {\n\t_ = key\n}\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "c.go"),
		[]byte("package h\n\n\n\nfunc Do(c *Context) {\n\t_ = c\n\tc.Header(\"a\", \"b\")\n}\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyItem{{
			Name: "Do", Kind: 12,
			URI:            pathToURI(filepath.Join(repoRoot, "c.go")),
			Range:          Range{Start: Position{Line: 4, Character: 0}, End: Position{Line: 7, Character: 1}},
			SelectionRange: Range{Start: Position{Line: 4, Character: 5}, End: Position{Line: 4, Character: 7}},
		}}, nil
	})
	server.handle("callHierarchy/incomingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyIncomingCall{}, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		// Callee item points at Context.Header's declaration line
		// (0-based 2); the call expression inside Do is 0-based line 6.
		return []CallHierarchyOutgoingCall{{
			To: CallHierarchyItem{
				Name: "Header", Kind: 6,
				URI:            pathToURI(filepath.Join(repoRoot, "m.go")),
				Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 4, Character: 1}},
				SelectionRange: Range{Start: Position{Line: 2, Character: 18}, End: Position{Line: 2, Character: 24}},
			},
			FromRanges: []Range{
				{Start: Position{Line: 6, Character: 1}, End: Position{Line: 6, Character: 18}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "m.go::Context.Header", Kind: graph.KindMethod, Name: "Header",
		FilePath: "m.go", StartLine: 3, EndLine: 5, Language: "go",
	})
	// Param decoy on the callee's declaration line.
	g.AddNode(&graph.Node{
		ID: "m.go::Context.Header#param:key", Kind: graph.KindParam, Name: "key",
		FilePath: "m.go", StartLine: 3, EndLine: 3, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "c.go::Do", Kind: graph.KindFunction, Name: "Do",
		FilePath: "c.go", StartLine: 5, EndLine: 8, Language: "go",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var toParam, toMethod []*graph.Edge
	for _, e := range g.GetOutEdges("c.go::Do") {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		switch e.To {
		case "m.go::Context.Header#param:key":
			toParam = append(toParam, e)
		case "m.go::Context.Header":
			toMethod = append(toMethod, e)
		}
	}
	assert.Empty(t, toParam, "no call edge may target the callee's #param: node")
	require.Len(t, toMethod, 1)
	assert.Equal(t, 7, toMethod[0].Line, "edge stamped at the call site (1-based), not the callee/caller declaration")
	assert.Equal(t, "c.go", toMethod[0].FilePath)
}

// callSiteLines lowers fromRanges to distinct, sorted, 1-based lines.
// Regression: a method whose name is a substring of its receiver type
// ("Bind" inside "formBinding") must resolve to the METHOD identifier's
// column — the naive scan returned the receiver-type column, so
// prepareCallHierarchy targeted a type identifier, returned no items,
// and the whole incoming-call fan-out silently never ran (every
// implementation of a same-named interface method lost all callers).
func TestIdentifierColumn_MethodNameInsideReceiverType(t *testing.T) {
	src := []byte("package b\n\nfunc (formBinding) Bind(req *Request, obj any) error {\n")
	col := identifierColumn(src, 3, "Bind")
	assert.Equal(t, 19, col, "must point at the method name, not inside formBinding")
}

func TestIdentifierIndex(t *testing.T) {
	cases := []struct {
		name string
		line string
		id   string
		want int
	}{
		{"method inside receiver type", "func (formBinding) Bind(req *Request) error {", "Bind", 19},
		{"pointer receiver", "func (f *formBinding) Bind() {}", "Bind", 22},
		{"no collision", "func (q queryBinding) Name() string {", "Name", 22},
		{"only substring occurrences", "var formBinding int", "Bind", -1},
		{"identifier at line start", "Bind(x)", "Bind", 0},
		{"identifier at line end", "x.Bind", "Bind", 2},
		{"underscore is ident char", "form_Bind_er Bind", "Bind", 13},
		{"digit boundary rejected", "Bind2 Bind", "Bind", 6},
		{"empty name", "whatever", "", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, identifierIndex(tc.line, tc.id))
		})
	}
}

// Regression: a caller with TWO call sites of the same callee must get
// BOTH pre-existing per-site edges promoted to lsp_resolved. Promoting
// only the first left the second as text_matched, which the read-path
// precision filter then suppressed — silently costing recall on repeated
// calls within one function.
func TestLSP_Provider_PromotesEveryVerifiedCallSite(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full") // exercise the full per-file sweep, not the demand-gated default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "q.go"),
		[]byte("package b\n\nfunc (q queryBinding) Name() string { return \"query\" }\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, "t.go"),
		[]byte("package b\n\n\n\n\n\n\n\n\nfunc TestFoo(t *T, b Binding) {\n\tx := b\n\t_ = x.Name()\n\t_ = x\n\t_ = x.Name()\n}\n"),
		0o644,
	))

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(params json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyItem{{
			Name: "Name", Kind: 6,
			URI:            pathToURI(filepath.Join(repoRoot, "q.go")),
			Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 2, Character: 50}},
			SelectionRange: Range{Start: Position{Line: 2, Character: 22}, End: Position{Line: 2, Character: 26}},
		}}, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyOutgoingCall{}, nil
	})
	server.handle("callHierarchy/incomingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CallHierarchyIncomingCall{{
			From: CallHierarchyItem{
				Name: "TestFoo", Kind: 12,
				URI:            pathToURI(filepath.Join(repoRoot, "t.go")),
				Range:          Range{Start: Position{Line: 9, Character: 0}, End: Position{Line: 14, Character: 1}},
				SelectionRange: Range{Start: Position{Line: 9, Character: 5}, End: Position{Line: 9, Character: 12}},
			},
			FromRanges: []Range{
				{Start: Position{Line: 11, Character: 6}, End: Position{Line: 11, Character: 14}},
				{Start: Position{Line: 13, Character: 6}, End: Position{Line: 13, Character: 14}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "q.go::queryBinding.Name", Kind: graph.KindMethod, Name: "Name",
		FilePath: "q.go", StartLine: 3, EndLine: 3, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "t.go::TestFoo", Kind: graph.KindFunction, Name: "TestFoo",
		FilePath: "t.go", StartLine: 10, EndLine: 15, Language: "go",
	})
	// Pre-existing per-site AST/text edges at BOTH verified call sites.
	g.AddEdge(&graph.Edge{
		From: "t.go::TestFoo", To: "q.go::queryBinding.Name",
		Kind: graph.EdgeCalls, FilePath: "t.go", Line: 12,
		Origin: graph.OriginTextMatched,
	})
	g.AddEdge(&graph.Edge{
		From: "t.go::TestFoo", To: "q.go::queryBinding.Name",
		Kind: graph.EdgeCalls, FilePath: "t.go", Line: 14,
		Origin: graph.OriginTextMatched,
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	var got []struct {
		line   int
		origin string
	}
	for _, e := range g.GetOutEdges("t.go::TestFoo") {
		if e.Kind == graph.EdgeCalls && e.To == "q.go::queryBinding.Name" {
			got = append(got, struct {
				line   int
				origin string
			}{e.Line, e.Origin})
		}
	}
	require.Len(t, got, 2, "exactly the two per-site edges — no duplicates minted")
	for _, e := range got {
		assert.Equal(t, graph.OriginLSPResolved, e.origin,
			"every verified call-site edge must be promoted, not just the first (line %d)", e.line)
	}
}

func TestCallSiteLines(t *testing.T) {
	cases := []struct {
		name   string
		ranges []Range
		want   []int
	}{
		{"nil", nil, nil},
		{"empty", []Range{}, nil},
		{"single", []Range{{Start: Position{Line: 11}}}, []int{12}},
		{"dedup and sort", []Range{
			{Start: Position{Line: 13}},
			{Start: Position{Line: 11}},
			{Start: Position{Line: 13}},
		}, []int{12, 14}},
		{"drops nonpositive", []Range{
			{Start: Position{Line: -1}},
			{Start: Position{Line: -5}},
			{Start: Position{Line: 0}},
		}, []int{1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, callSiteLines(tc.ranges))
		})
	}
}

// Regression (#1684): LSP 3.17 defines optional `data`, `detail`, and `tags`
// fields on TypeHierarchyItem and CallHierarchyItem. Servers such as clangd
// key typeHierarchy/{supertypes,subtypes} on the opaque `data` field returned
// by prepareTypeHierarchy and return null/empty when the client drops it.
func TestLSP_Provider_PreservesTypeHierarchyItemData(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full")
	repoRoot := t.TempDir()
	srcPath := filepath.Join(repoRoot, "types.hpp")
	require.NoError(t, os.WriteFile(
		srcPath,
		[]byte("class Base {};\nclass Derived : public Base {};\n"),
		0o644,
	))
	uri := pathToURI(srcPath)

	const (
		baseData    = `{"symbolID":"base-0123","id":9007199254740993}`
		derivedData = `{"symbolID":"derived-4567","id":9007199254740995}`
	)

	type wireTypeItem struct {
		Name           string          `json:"name"`
		Kind           int             `json:"kind"`
		Tags           []int           `json:"tags,omitempty"`
		Detail         string          `json:"detail,omitempty"`
		URI            string          `json:"uri"`
		Range          Range           `json:"range"`
		SelectionRange Range           `json:"selectionRange"`
		Data           json.RawMessage `json:"data,omitempty"`
	}

	baseItem := wireTypeItem{
		Name:           "Base",
		Kind:           5,
		Tags:           []int{1},
		Detail:         "demo",
		URI:            uri,
		Range:          Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 14}},
		SelectionRange: Range{Start: Position{Line: 0, Character: 6}, End: Position{Line: 0, Character: 10}},
		Data:           json.RawMessage(baseData),
	}
	derivedItem := wireTypeItem{
		Name:           "Derived",
		Kind:           5,
		Detail:         "demo",
		URI:            uri,
		Range:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 31}},
		SelectionRange: Range{Start: Position{Line: 1, Character: 6}, End: Position{Line: 1, Character: 13}},
		Data:           json.RawMessage(derivedData),
	}

	var supertypesMatched, subtypesMatched atomic.Bool

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/implementation", func(json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareTypeHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		var req TypeHierarchyPrepareParams
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		if req.Position.Line == 0 {
			return []wireTypeItem{baseItem}, nil
		}
		if req.Position.Line == 1 {
			return []wireTypeItem{derivedItem}, nil
		}
		return nil, nil
	})
	server.handle("typeHierarchy/supertypes", func(params json.RawMessage) (any, *jsonRPCError) {
		var req struct {
			Item wireTypeItem `json:"item"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		// Like clangd, refuse to resolve without the exact opaque `data`.
		if string(req.Item.Data) == derivedData && req.Item.Detail == "demo" {
			supertypesMatched.Store(true)
			return []wireTypeItem{baseItem}, nil
		}
		return nil, nil
	})
	server.handle("typeHierarchy/subtypes", func(params json.RawMessage) (any, *jsonRPCError) {
		var req struct {
			Item wireTypeItem `json:"item"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		if string(req.Item.Data) == baseData && req.Item.Detail == "demo" && len(req.Item.Tags) == 1 && req.Item.Tags[0] == 1 {
			subtypesMatched.Store(true)
			return []wireTypeItem{derivedItem}, nil
		}
		return []wireTypeItem{}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"cpp"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "types.hpp::Base", Kind: graph.KindType, Name: "Base",
		FilePath: "types.hpp", StartLine: 1, EndLine: 1, Language: "cpp",
	})
	g.AddNode(&graph.Node{
		ID: "types.hpp::Derived", Kind: graph.KindType, Name: "Derived",
		FilePath: "types.hpp", StartLine: 2, EndLine: 2, Language: "cpp",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	assert.True(t, supertypesMatched.Load(), "typeHierarchy/supertypes must receive preserved item.data and item.detail")
	assert.True(t, subtypesMatched.Load(), "typeHierarchy/subtypes must receive preserved item.data, item.detail, and item.tags")

	var ext *graph.Edge
	for _, e := range g.GetOutEdges("types.hpp::Derived") {
		if e.Kind == graph.EdgeExtends && e.To == "types.hpp::Base" {
			ext = e
			break
		}
	}
	require.NotNil(t, ext, "expected EdgeExtends Derived→Base when TypeHierarchyItem preserves data")
}

// Regression (#1684): CallHierarchyItem must preserve `data`, `detail`, and
// `tags` across prepareCallHierarchy → outgoingCalls / incomingCalls so
// servers keying requests on `data` (like clangd) return callers and callees.
func TestLSP_Provider_PreservesCallHierarchyItemData(t *testing.T) {
	t.Setenv("GORTEX_LSP_SWEEP", "full")
	repoRoot := t.TempDir()
	srcPath := filepath.Join(repoRoot, "calls.cpp")
	require.NoError(t, os.WriteFile(
		srcPath,
		[]byte("void Target() {}\nvoid Caller() { Target(); }\n"),
		0o644,
	))
	uri := pathToURI(srcPath)

	const (
		targetData = `"clangd-sym-target"`
		callerData = `{"symbolID":"clangd-sym-caller","id":9007199254740997}`
	)

	type wireCallItem struct {
		Name           string          `json:"name"`
		Kind           int             `json:"kind"`
		Tags           []int           `json:"tags,omitempty"`
		Detail         string          `json:"detail,omitempty"`
		URI            string          `json:"uri"`
		Range          Range           `json:"range"`
		SelectionRange Range           `json:"selectionRange"`
		Data           json.RawMessage `json:"data,omitempty"`
	}

	targetItem := wireCallItem{
		Name:           "Target",
		Kind:           12,
		Tags:           []int{1},
		Detail:         "void ()",
		URI:            uri,
		Range:          Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 16}},
		SelectionRange: Range{Start: Position{Line: 0, Character: 5}, End: Position{Line: 0, Character: 11}},
		Data:           json.RawMessage(targetData),
	}
	callerItem := wireCallItem{
		Name:           "Caller",
		Kind:           12,
		Detail:         "void ()",
		URI:            uri,
		Range:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 27}},
		SelectionRange: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 11}},
		Data:           json.RawMessage(callerData),
	}

	var outgoingMatched, incomingMatched atomic.Bool

	server := newFakeLSPServer()
	server.handle("textDocument/hover", func(json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		var req CallHierarchyPrepareParams
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		if req.Position.Line == 0 {
			return []wireCallItem{targetItem}, nil
		}
		if req.Position.Line == 1 {
			return []wireCallItem{callerItem}, nil
		}
		return nil, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		var req struct {
			Item wireCallItem `json:"item"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		if string(req.Item.Data) == callerData && req.Item.Detail == "void ()" {
			outgoingMatched.Store(true)
			return []struct {
				To         wireCallItem `json:"to"`
				FromRanges []Range      `json:"fromRanges"`
			}{{
				To:         targetItem,
				FromRanges: []Range{{Start: Position{Line: 1, Character: 16}, End: Position{Line: 1, Character: 22}}},
			}}, nil
		}
		return []any{}, nil
	})
	server.handle("callHierarchy/incomingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		var req struct {
			Item wireCallItem `json:"item"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, nil
		}
		if string(req.Item.Data) == targetData && req.Item.Detail == "void ()" && len(req.Item.Tags) == 1 && req.Item.Tags[0] == 1 {
			incomingMatched.Store(true)
			return []struct {
				From       wireCallItem `json:"from"`
				FromRanges []Range      `json:"fromRanges"`
			}{{
				From:       callerItem,
				FromRanges: []Range{{Start: Position{Line: 1, Character: 16}, End: Position{Line: 1, Character: 22}}},
			}}, nil
		}
		return []any{}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"cpp"})
	defer cleanup()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "calls.cpp::Target", Kind: graph.KindFunction, Name: "Target",
		FilePath: "calls.cpp", StartLine: 1, EndLine: 1, Language: "cpp",
	})
	g.AddNode(&graph.Node{
		ID: "calls.cpp::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: "calls.cpp", StartLine: 2, EndLine: 2, Language: "cpp",
	})

	done := make(chan error, 1)
	go func() {
		_, err := p.Enrich(g, repoRoot)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Enrich timed out")
	}

	assert.True(t, outgoingMatched.Load(), "callHierarchy/outgoingCalls must receive preserved item.data and item.detail")
	assert.True(t, incomingMatched.Load(), "callHierarchy/incomingCalls must receive preserved item.data, item.detail, and item.tags")

	var added *graph.Edge
	for _, e := range g.GetOutEdges("calls.cpp::Caller") {
		if e.Kind == graph.EdgeCalls && e.To == "calls.cpp::Target" {
			added = e
			break
		}
	}
	require.NotNil(t, added, "expected EdgeCalls Caller→Target when CallHierarchyItem preserves data")
}

func TestHierarchyItem_JSONRoundTrip(t *testing.T) {
	t.Run("preserves opaque data shapes without precision loss", func(t *testing.T) {
		payloads := []string{
			`{"symbolID":"abc123","id":9007199254740993}`,
			`"opaque-string-id"`,
			`[1,2,"three"]`,
			`true`,
		}
		for _, rawData := range payloads {
			input := `{"name":"Foo","kind":5,"tags":[1],"detail":"ns::Foo","uri":"file:///a.cpp","range":{"start":{"line":0,"character":0},"end":{"line":0,"character":3}},"selectionRange":{"start":{"line":0,"character":0},"end":{"line":0,"character":3}},"data":` + rawData + `}`

			var ti TypeHierarchyItem
			require.NoError(t, json.Unmarshal([]byte(input), &ti))
			tiOut, err := json.Marshal(ti)
			require.NoError(t, err)
			assert.JSONEq(t, input, string(tiOut))
			assert.Contains(t, string(tiOut), rawData)

			var ci CallHierarchyItem
			require.NoError(t, json.Unmarshal([]byte(input), &ci))
			ciOut, err := json.Marshal(ci)
			require.NoError(t, err)
			assert.JSONEq(t, input, string(ciOut))
			assert.Contains(t, string(ciOut), rawData)
		}
	})

	t.Run("omits absent optional fields", func(t *testing.T) {
		input := `{"name":"Foo","kind":5,"uri":"file:///a.cpp","range":{"start":{"line":0,"character":0},"end":{"line":0,"character":3}},"selectionRange":{"start":{"line":0,"character":0},"end":{"line":0,"character":3}}}`

		var ti TypeHierarchyItem
		require.NoError(t, json.Unmarshal([]byte(input), &ti))
		tiOut, err := json.Marshal(ti)
		require.NoError(t, err)
		assert.NotContains(t, string(tiOut), `"data"`)
		assert.NotContains(t, string(tiOut), `"detail"`)
		assert.NotContains(t, string(tiOut), `"tags"`)

		var ci CallHierarchyItem
		require.NoError(t, json.Unmarshal([]byte(input), &ci))
		ciOut, err := json.Marshal(ci)
		require.NoError(t, err)
		assert.NotContains(t, string(ciOut), `"data"`)
		assert.NotContains(t, string(ciOut), `"detail"`)
		assert.NotContains(t, string(ciOut), `"tags"`)
	})
}
