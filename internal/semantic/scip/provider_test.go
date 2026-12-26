package scip

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/platform"
)

func TestSCIPContextHelper(t *testing.T) {
	if os.Getenv("GORTEX_SCIP_CONTEXT_HELPER") != "1" {
		return
	}
	time.Sleep(10 * time.Second)
}

func TestEnrichRepoContextCancelsIndexerProcess(t *testing.T) {
	t.Setenv("GORTEX_SCIP_CONTEXT_HELPER", "1")
	p := NewProvider(os.Args[0], []string{"-test.run=^TestSCIPContextHelper$", "--"}, []string{"go"}, 30, zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	result, err := p.EnrichRepoContext(ctx, graph.New(), "", t.TempDir(), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Partial)
	assert.Contains(t, result.AbortReason, "deadline exceeded")
	assert.Less(t, time.Since(start), 2*time.Second, "cancelled SCIP child must not outlive the manager deadline")
}

// TestSCIPTreeHelper stands in for an index tool started through a launcher:
// as "launcher" it starts itself again as "tool", handing over its output, and
// waits; as "early-launcher" it does the same and exits at once; as "tool" it
// records its process ID and runs for a minute.
func TestSCIPTreeHelper(t *testing.T) {
	switch mode := os.Getenv("GORTEX_SCIP_TREE_HELPER"); mode {
	case "launcher", "early-launcher":
		tool := exec.Command(os.Args[0], "-test.run=^TestSCIPTreeHelper$")
		tool.Env = append(os.Environ(), "GORTEX_SCIP_TREE_HELPER=tool")
		tool.Stdout, tool.Stderr = os.Stdout, os.Stderr
		if err := tool.Start(); err != nil {
			os.Exit(3)
		}
		if mode == "early-launcher" {
			os.Exit(0)
		}
		time.Sleep(time.Minute)
	case "tool":
		_ = os.WriteFile(os.Getenv("GORTEX_SCIP_TREE_PIDFILE"), []byte(strconv.Itoa(os.Getpid())), 0o644)
		time.Sleep(time.Minute)
	}
}

// TestEnrichRepoContextStopsTheToolBehindALauncher: Gortex is often pointed at
// a launcher (a .cmd file, npm's wrapper for a Node program) rather than the
// index tool itself. Stopping a run — at its time limit, or when the daemon
// stops — must stop the tool too, and the run must return. Killing only the
// launcher left the tool running, and because the tool held the launcher's
// output open, the run waited for it to finish: a Python index ran on for 46
// minutes after the daemon that started it had stopped.
func TestEnrichRepoContextStopsTheToolBehindALauncher(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "tool.pid")
	t.Setenv("GORTEX_SCIP_TREE_HELPER", "launcher")
	t.Setenv("GORTEX_SCIP_TREE_PIDFILE", pidFile)
	p := NewProvider(os.Args[0], []string{"-test.run=^TestSCIPTreeHelper$", "--"}, []string{"go"}, 30, zap.NewNop())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Cancel once the tool is running, not before the launcher started it.
		for range 200 {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()

	start := time.Now()
	result, err := p.EnrichRepoContext(ctx, graph.New(), "", t.TempDir(), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Partial)
	assert.Less(t, time.Since(start), 20*time.Second, "a stopped run must return without waiting for the tool")

	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err, "the launcher never started the tool")
	toolPID, err := strconv.Atoi(string(raw))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return !platform.ProcessAlive(toolPID) }, 5*time.Second, 50*time.Millisecond,
		"the tool behind the launcher must be stopped with it")
	if platform.ProcessAlive(toolPID) {
		_ = platform.KillProcess(toolPID)
	}
}

// TestEnrichRepoContextStopsTheToolAnEarlyLauncherLeft: a launcher can exit at
// once while the tool it started runs on, holding the output open. The run
// gives up on the output after its wait limit and fails; it must not return
// (and remove the tool's working files) with the tool still running.
func TestEnrichRepoContextStopsTheToolAnEarlyLauncherLeft(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "tool.pid")
	t.Setenv("GORTEX_SCIP_TREE_HELPER", "early-launcher")
	t.Setenv("GORTEX_SCIP_TREE_PIDFILE", pidFile)
	p := NewProvider(os.Args[0], []string{"-test.run=^TestSCIPTreeHelper$", "--"}, []string{"go"}, 30, zap.NewNop())

	start := time.Now()
	_, err := p.EnrichRepoContext(context.Background(), graph.New(), "", t.TempDir(), nil)
	require.Error(t, err, "a run whose output never closed has no index to read")
	assert.Less(t, time.Since(start), scipIndexerWaitDelay+15*time.Second, "the run must not wait for the tool")

	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err, "the launcher never started the tool")
	toolPID, err := strconv.Atoi(string(raw))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return !platform.ProcessAlive(toolPID) }, 5*time.Second, 50*time.Millisecond,
		"the tool the launcher left running must be stopped before the run returns")
	if platform.ProcessAlive(toolPID) {
		_ = platform.KillProcess(toolPID)
	}
}

// TestSCIPFallbackIndexerHelper stands in for a SCIP indexer that does not
// write its --output path: it drops a fallback file in its working directory
// instead, or, for "break-output", makes the output path unwritable. For
// "index-readonly-dir" it also makes the directory read-only, so removing
// the fallback after a successful copy fails.
func TestSCIPFallbackIndexerHelper(t *testing.T) {
	mode := os.Getenv("GORTEX_SCIP_FALLBACK_HELPER")
	if mode == "" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		os.Exit(3)
	}
	switch mode {
	case "index":
		_ = os.WriteFile(filepath.Join(cwd, "index.scip"), []byte("fresh-index"), 0o644)
	case "dump":
		_ = os.WriteFile(filepath.Join(cwd, "dump.scip"), []byte("fresh-dump"), 0o644)
	case "index-readonly-dir":
		_ = os.WriteFile(filepath.Join(cwd, "index.scip"), []byte("fresh-index"), 0o644)
		_ = os.Chmod(cwd, 0o555)
	case "break-output":
		_ = os.WriteFile(filepath.Join(cwd, "dump.scip"), []byte("fresh-dump"), 0o644)
		// Replace the temp directory with a regular file so copies into
		// SCIP_OUTPUT fail deterministically, even for a root-run test.
		tmpDir := filepath.Dir(os.Getenv("SCIP_OUTPUT"))
		if record := os.Getenv("GORTEX_SCIP_FALLBACK_TMPFILE"); record != "" {
			_ = os.WriteFile(record, []byte(tmpDir), 0o644)
		}
		_ = os.RemoveAll(tmpDir)
		_ = os.WriteFile(tmpDir, []byte("blocked"), 0o644)
	}
}

func scipFallbackProvider(t *testing.T, mode string) *Provider {
	t.Helper()
	t.Setenv("GORTEX_SCIP_FALLBACK_HELPER", mode)
	return NewProvider(os.Args[0], []string{"-test.run=^TestSCIPFallbackIndexerHelper$", "--"}, []string{"go"}, 30, zap.NewNop())
}

func TestRunIndexerContextIgnoresPreExistingFallbackFiles(t *testing.T) {
	for _, name := range []string{"index.scip", "dump.scip"} {
		t.Run(name, func(t *testing.T) {
			repoRoot := t.TempDir()
			userFile := filepath.Join(repoRoot, name)
			require.NoError(t, os.WriteFile(userFile, []byte("user-owned index"), 0o644))

			p := scipFallbackProvider(t, "none")
			out, err := p.runIndexerContext(context.Background(), repoRoot)
			require.ErrorContains(t, err, "scip output not found")
			assert.Empty(t, out)

			data, readErr := os.ReadFile(userFile)
			require.NoError(t, readErr, "a fallback file that predates the run must be left as it was")
			assert.Equal(t, "user-owned index", string(data))
		})
	}
}

func TestRunIndexerContextCopiesFreshFallbackFiles(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		file    string
		content string
	}{
		{"index", "index.scip", "fresh-index"},
		{"dump", "dump.scip", "fresh-dump"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			repoRoot := t.TempDir()
			p := scipFallbackProvider(t, tc.mode)
			out, err := p.runIndexerContext(context.Background(), repoRoot)
			require.NoError(t, err)
			defer func() { _ = os.RemoveAll(filepath.Dir(out)) }()

			data, readErr := os.ReadFile(out)
			require.NoError(t, readErr)
			assert.Equal(t, tc.content, string(data))
			assert.NoFileExists(t, filepath.Join(repoRoot, tc.file),
				"the fallback original is removed only after a successful copy")
		})
	}
}

func TestRunIndexerContextCopiesRewrittenPreExistingFallbackFiles(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		file    string
		content string
	}{
		{"index", "index.scip", "fresh-index"},
		{"dump", "dump.scip", "fresh-dump"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			repoRoot := t.TempDir()
			userFile := filepath.Join(repoRoot, tc.file)
			// A different size than the helper writes, so the rewrite is
			// detectable without relying on mtime resolution.
			require.NoError(t, os.WriteFile(userFile, []byte("user-owned index"), 0o644))

			p := scipFallbackProvider(t, tc.mode)
			out, err := p.runIndexerContext(context.Background(), repoRoot)
			require.NoError(t, err)
			defer func() { _ = os.RemoveAll(filepath.Dir(out)) }()

			data, readErr := os.ReadFile(out)
			require.NoError(t, readErr)
			assert.Equal(t, tc.content, string(data))

			// The file predates the run, so it is the user's file: the fresh
			// index is copied out of it and the file itself stays in place,
			// holding the rewritten content.
			data, readErr = os.ReadFile(userFile)
			require.NoError(t, readErr, "a rewritten pre-existing fallback file must be left in place")
			assert.Equal(t, tc.content, string(data))
		})
	}
}

func TestRunIndexerContextSucceedsWhenFallbackRemovalFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory does not stop file removal on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("permission bits don't bind as root")
	}
	repoRoot := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(repoRoot, 0o755) })

	core, obs := observer.New(zapcore.WarnLevel)
	t.Setenv("GORTEX_SCIP_FALLBACK_HELPER", "index-readonly-dir")
	p := NewProvider(os.Args[0], []string{"-test.run=^TestSCIPFallbackIndexerHelper$", "--"}, []string{"go"}, 30, zap.New(core))

	out, err := p.runIndexerContext(context.Background(), repoRoot)
	require.NoError(t, err, "a failed removal after a successful copy must not fail a run that holds a valid index")
	defer func() { _ = os.RemoveAll(filepath.Dir(out)) }()

	data, readErr := os.ReadFile(out)
	require.NoError(t, readErr)
	assert.Equal(t, "fresh-index", string(data))

	logs := obs.All()
	require.Len(t, logs, 1, "the failed removal is reported as a warning")
	assert.Equal(t, zapcore.WarnLevel, logs[0].Level)

	assert.FileExists(t, filepath.Join(repoRoot, "index.scip"),
		"the original could not be removed and is left in place")
}

func TestRunIndexerContextKeepsFallbackWhenCopyFails(t *testing.T) {
	repoRoot := t.TempDir()
	record := filepath.Join(t.TempDir(), "tmpdir-path")
	t.Setenv("GORTEX_SCIP_FALLBACK_TMPFILE", record)
	p := scipFallbackProvider(t, "break-output")

	out, err := p.runIndexerContext(context.Background(), repoRoot)
	require.ErrorContains(t, err, "copy scip fallback output")
	assert.Empty(t, out)

	data, readErr := os.ReadFile(filepath.Join(repoRoot, "dump.scip"))
	require.NoError(t, readErr, "the fallback original must survive a failed copy")
	assert.Equal(t, "fresh-dump", string(data))

	rawRecord, readErr := os.ReadFile(record)
	require.NoError(t, readErr)
	assert.NoFileExists(t, string(rawRecord), "the run's temp directory is cleaned up on failure")
}

func TestSCIPProtobufRoundTrip(t *testing.T) {
	index := &SCIPIndex{
		Documents: []SCIPDocument{
			{
				RelativePath: "main.go",
				Occurrences: []SCIPOccurrence{
					{
						Range:       []int32{9, 5, 9, 9}, // line 10 (0-indexed=9), col 5-9
						Symbol:      "scip-go gomod example.com v1.0.0 main.Foo().",
						SymbolRoles: 1, // Definition
					},
					{
						Range:       []int32{14, 2, 14, 5},
						Symbol:      "scip-go gomod example.com v1.0.0 main.Bar().",
						SymbolRoles: 0, // Reference
					},
				},
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "scip-go gomod example.com v1.0.0 main.Foo().",
						Documentation: []string{"func Foo() error"},
					},
				},
			},
		},
	}

	// Encode to protobuf.
	data := encodeSCIPForTesting(index)
	require.NotEmpty(t, data)

	// Decode back.
	decoded, err := decodeSCIPProtobuf(data)
	require.NoError(t, err)
	require.Len(t, decoded.Documents, 1)

	doc := decoded.Documents[0]
	assert.Equal(t, "main.go", doc.RelativePath)
	require.Len(t, doc.Occurrences, 2)

	// Check definition.
	assert.Equal(t, int32(9), doc.Occurrences[0].Range[0])
	assert.True(t, doc.Occurrences[0].IsDefinition())
	assert.Equal(t, 10, doc.Occurrences[0].StartLine()) // 0-indexed → 1-indexed

	// Check reference.
	assert.False(t, doc.Occurrences[1].IsDefinition())

	// Check symbol info.
	require.Len(t, doc.Symbols, 1)
	assert.Contains(t, doc.Symbols[0].Documentation[0], "func Foo()")
}

func TestSCIPJSONParsing(t *testing.T) {
	tmpDir := t.TempDir()
	jsonFile := filepath.Join(tmpDir, "index.scip")

	jsonData := `{
		"documents": [
			{
				"relative_path": "pkg/handler.go",
				"occurrences": [
					{"range": [4, 5, 4, 11], "symbol": "pkg.Handle()", "symbol_roles": 1},
					{"range": [10, 2, 10, 8], "symbol": "pkg.Handle()", "symbol_roles": 0}
				],
				"symbols": [
					{
						"symbol": "pkg.Handle()",
						"documentation": ["func Handle(w http.ResponseWriter, r *http.Request)"],
						"relationships": [
							{"symbol": "http.Handler", "is_implementation": true}
						]
					}
				]
			}
		]
	}`

	require.NoError(t, os.WriteFile(jsonFile, []byte(jsonData), 0644))

	index, err := ParseSCIPFile(jsonFile)
	require.NoError(t, err)
	require.Len(t, index.Documents, 1)

	doc := index.Documents[0]
	assert.Equal(t, "pkg/handler.go", doc.RelativePath)
	require.Len(t, doc.Occurrences, 2)
	require.Len(t, doc.Symbols, 1)
	require.Len(t, doc.Symbols[0].Relationships, 1)
	assert.True(t, doc.Symbols[0].Relationships[0].IsImplementation)
}

func TestEnrichFromIndex(t *testing.T) {
	logger := zap.NewNop()
	p := NewProvider("scip-go", nil, []string{"go"}, 120, logger)

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "main.go::Foo", Kind: graph.KindFunction, Name: "Foo",
		FilePath: "main.go", StartLine: 10, EndLine: 20, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "main.go::Bar", Kind: graph.KindFunction, Name: "Bar",
		FilePath: "main.go", StartLine: 22, EndLine: 30, Language: "go",
	})

	// Add an INFERRED edge.
	g.AddEdge(&graph.Edge{
		From: "main.go::Bar", To: "main.go::Foo", Kind: graph.EdgeCalls,
		Confidence: 0.7, ConfidenceLabel: "INFERRED",
	})

	// Create a SCIP index that confirms the call.
	index := &SCIPIndex{
		Documents: []SCIPDocument{
			{
				RelativePath: "main.go",
				Occurrences: []SCIPOccurrence{
					{
						Range:       []int32{9, 5, 9, 8}, // line 10 (Foo definition)
						Symbol:      "main.Foo()",
						SymbolRoles: 1, // Definition
					},
					{
						Range:       []int32{21, 5, 21, 8}, // line 22 (Bar definition)
						Symbol:      "main.Bar()",
						SymbolRoles: 1, // Definition
					},
					{
						Range:       []int32{24, 2, 24, 5}, // line 25 (call to Foo from Bar)
						Symbol:      "main.Foo()",
						SymbolRoles: 0, // Reference
					},
				},
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "main.Foo()",
						Documentation: []string{"func Foo() error"},
					},
				},
			},
		},
	}

	result := p.enrichFromIndex(g, index, "/tmp/repo")

	assert.Greater(t, result.SymbolsCovered, 0)
	assert.Greater(t, result.EdgesConfirmed, 0)

	// Verify the edge was confirmed.
	edges := g.GetOutEdges("main.go::Bar")
	require.NotEmpty(t, edges)
	for _, e := range edges {
		if e.To == "main.go::Foo" && e.Kind == graph.EdgeCalls {
			assert.Equal(t, 1.0, e.Confidence)
			assert.Equal(t, "EXTRACTED", e.ConfidenceLabel)
		}
	}
}

func TestEnrichFromIndexScopedUsesPrefixedMultiRepoPaths(t *testing.T) {
	p := NewProvider("scip-go", nil, []string{"go"}, 120, zap.NewNop())
	g := graph.New()
	for _, repo := range []string{"repo-a", "repo-b"} {
		g.AddBatch([]*graph.Node{
			{ID: repo + "/main.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: repo + "/main.go", StartLine: 10, EndLine: 20, Language: "go", RepoPrefix: repo},
			{ID: repo + "/main.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: repo + "/main.go", StartLine: 22, EndLine: 30, Language: "go", RepoPrefix: repo},
		}, []*graph.Edge{{
			From: repo + "/main.go::Bar", To: repo + "/main.go::Foo", Kind: graph.EdgeCalls,
			FilePath: repo + "/main.go", Line: 25, Confidence: 0.7, ConfidenceLabel: "INFERRED",
		}})
	}
	index := &SCIPIndex{Documents: []SCIPDocument{{
		RelativePath: "main.go",
		Occurrences: []SCIPOccurrence{
			{Range: []int32{9, 5, 9, 8}, Symbol: "main.Foo()", SymbolRoles: 1},
			{Range: []int32{21, 5, 21, 8}, Symbol: "main.Bar()", SymbolRoles: 1},
			{Range: []int32{24, 2, 24, 5}, Symbol: "main.Foo()"},
		},
	}}}

	result := p.enrichFromIndexScoped(g, index, "repo-a", "/tmp/repo-a")

	assert.Equal(t, 2, result.SymbolsTotal)
	assert.Equal(t, 1, result.EdgesConfirmed)
	repoAEdges := g.GetOutEdges("repo-a/main.go::Bar")
	require.Len(t, repoAEdges, 1)
	assert.Equal(t, 1.0, repoAEdges[0].Confidence)
	repoBEdges := g.GetOutEdges("repo-b/main.go::Bar")
	require.Len(t, repoBEdges, 1)
	assert.Equal(t, 0.7, repoBEdges[0].Confidence, "sibling repo with the same relative path must remain untouched")
}

// TestEnrichFromIndex_DefinitionsOnly verifies the C# / .NET coverage
// helper fast path: definitions are mapped (coverage counted) but the
// reference-edge pass is skipped, so no edge is confirmed or added.
func TestEnrichFromIndex_DefinitionsOnly(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop()).
		WithDefinitionsOnly()

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "M.cs::Foo", Kind: graph.KindMethod, Name: "Foo",
		FilePath: "M.cs", StartLine: 10, EndLine: 20, Language: "csharp",
	})
	g.AddNode(&graph.Node{
		ID: "M.cs::Bar", Kind: graph.KindMethod, Name: "Bar",
		FilePath: "M.cs", StartLine: 22, EndLine: 30, Language: "csharp",
	})
	g.AddEdge(&graph.Edge{
		From: "M.cs::Bar", To: "M.cs::Foo", Kind: graph.EdgeCalls,
		Confidence: 0.7, ConfidenceLabel: "INFERRED",
	})

	index := &SCIPIndex{Documents: []SCIPDocument{{
		RelativePath: "M.cs",
		Occurrences: []SCIPOccurrence{
			{Range: []int32{9, 5, 9, 8}, Symbol: "M.Foo()", SymbolRoles: 1},
			{Range: []int32{21, 5, 21, 8}, Symbol: "M.Bar()", SymbolRoles: 1},
			{Range: []int32{24, 2, 24, 5}, Symbol: "M.Foo()", SymbolRoles: 0}, // reference
		},
	}}}

	result := p.enrichFromIndex(g, index, "/tmp/repo")
	assert.Greater(t, result.SymbolsCovered, 0, "definitions must still be mapped")
	assert.Equal(t, 0, result.EdgesConfirmed, "reference pass must be skipped")
	assert.Equal(t, 0, result.EdgesAdded, "reference pass must be skipped")

	edges := g.GetOutEdges("M.cs::Bar")
	require.NotEmpty(t, edges)
	assert.Equal(t, 0.7, edges[0].Confidence, "INFERRED edge must stay unconfirmed")
}

func TestExtractSymbolName(t *testing.T) {
	tests := []struct {
		symbol string
		want   string
	}{
		{"scip-go gomod github.com/foo/bar v1.0.0 pkg.Foo().", "Foo"},
		{"scip-go gomod github.com/foo/bar v1.0.0 internal/graph/Graph.AddNode().", "AddNode"},
		{"scip-go gomod github.com/foo/bar v1.0.0 internal/graph/Node#Kind.", "Kind"},
		{"", ""},
	}

	for _, tt := range tests {
		got := extractSymbolName(tt.symbol)
		assert.Equal(t, tt.want, got, "for symbol %q", tt.symbol)
	}
}
