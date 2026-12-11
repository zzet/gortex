package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRustCommandTestCandidates(t *testing.T) {
	const crate = "crates/nu-command/"
	const helper = crate + "src/filters/uniq.rs::uniq"
	const tests = crate + "tests/commands/"
	const run = "cargo test -p nu-command --test tests -- commands::uniq"
	const entry = "mod commands;\nuse nu_test_support::harness::main;\n"
	const prelude = "use nu_test_support::prelude::*;\n#[test]\nfn checks_command() {\n"
	dir := t.TempDir()
	write := func(file, data string) {
		t.Helper()
		file = filepath.Join(dir, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, []byte(data), 0644))
	}
	write("Cargo.toml", "[workspace]\nmembers = ['crates/*']\n")
	write(crate+"Cargo.toml", "[package]\nname='nu-command'\nautotests=false\n[[test]]\nname='tests'\npath='tests/main.rs'\nharness=false\n")
	write(crate+"tests/main.rs", entry)
	write(tests+"mod.rs", "mod uniq;\nmod uniq_by;\n")
	write(tests+"uniq.rs", prelude+`test().run("[1 1] | uniq"); }`)
	write(tests+"uniq_by.rs", prelude+`let code = r#"[{a: 1} {b: 2}] | uniq-by a"#; test().run(code); }`)
	write("crates/other/tests/commands/uniq.rs", prelude+`test().run("[1 1] | uniq"); }`)
	s := newReadGuardServer(t, dir)
	s.graph.AddNode(&graph.Node{ID: helper, Kind: graph.KindFunction, Name: "uniq", FilePath: crate + "src/filters/uniq.rs", Language: "rust", StartLine: 7, EndLine: 85})
	callerIDs := map[string]string{}
	for _, tc := range []struct{ file, typ, command string }{{"uniq", "Uniq", "uniq"}, {"uniq_by", "UniqBy", "uniq-by"}} {
		file := crate + "src/filters/" + tc.file + ".rs"
		write(file, fmt.Sprintf("struct %s;\nimpl Command for %s {\nfn name(&self) -> &str { %q }\nfn run(&self) { uniq(); }\n}\n", tc.typ, tc.typ, tc.command))
		id := file + "::" + tc.typ + ".run"
		callerIDs[tc.file] = id
		s.graph.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: "run", FilePath: file, Language: "rust", StartLine: 4, Meta: map[string]any{"receiver": tc.typ}})
		s.graph.AddEdge(&graph.Edge{From: id, To: helper, Kind: graph.EdgeCalls, Confidence: 1})
	}
	type targets struct {
		Candidates   []inferredTestCandidate `json:"inferred_candidates"`
		Targets      []struct{ File string } `json:"test_targets"`
		Commands     []string                `json:"run_commands"`
		Count        int                     `json:"total_files"`
		WithoutLinks []string                `json:"uncovered"`
		Note         string                  `json:"coverage_note"`
	}
	get := func() targets {
		t.Helper()
		var result targets
		require.NoError(t, json.Unmarshal([]byte(testTargetsText(t, s, map[string]any{"ids": helper, "format": "json"})), &result))
		return result
	}
	got := get()
	require.Len(t, got.Candidates, 2)
	for i, tc := range []struct{ file, command string }{{"uniq", "uniq"}, {"uniq_by", "uniq-by"}} {
		c := got.Candidates[i]
		require.Equal(t, tests+tc.file+".rs", c.File)
		require.Equal(t, callerIDs[tc.file], c.SuggestingSymbol)
		require.Contains(t, c.Reason, fmt.Sprintf("%q", tc.command))
	}
	require.Zero(t, got.Count)
	require.Empty(t, got.Targets)
	require.Equal(t, []string{helper}, got.WithoutLinks)
	require.Contains(t, got.Note, "0/1")
	require.Contains(t, got.Note, noStaticTests)
	require.Equal(t, []string{run}, got.Commands)
	require.Empty(t, s.engine.GetTesters(helper))
	compact := testTargetsText(t, s, map[string]any{"ids": helper, "compact": true})
	require.True(t, strings.HasPrefix(compact, noStaticTests+"\n"))
	require.Equal(t, 1, strings.Count(compact, "run: "+run))
	for _, c := range got.Candidates {
		require.Contains(t, compact, "inferred: "+c.File)
		require.Contains(t, compact, c.SuggestingSymbol)
	}

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"source": "symbols", "symbols": helper, "format": "json"}
	result, err := s.handleChangeContract(context.Background(), req)
	require.NoError(t, err)
	require.False(t, result.IsError)
	var contract changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &contract))
	require.Equal(t, got.Candidates, contract.InferredCandidates)
	require.Equal(t, run, contract.VerificationCommand)
	require.NotNil(t, contract.EditStrategy)
	require.Contains(t, contract.EditStrategy.Safety, noStaticTests)
	require.NotContains(t, strings.Join(contract.EditStrategy.Safety, " "), "add one")

	// A custom test runner need not accept libtest substring filters.
	write(crate+"tests/main.rs", "mod commands;\nfn main() {}\n")
	got = get()
	require.Len(t, got.Candidates, 2)
	require.Empty(t, got.Commands)
	write(crate+"tests/main.rs", entry)
	// Whole command heads only. Neither quoted text, shell/Rust comments,
	// another command argument nor an unused local literal is an invocation.
	write(tests+"uniq.rs", prelude+`// test().run("uniq");
	let unused = "[] | uniq";
	test().run("echo unique | uniq-by a");
	test().run("echo 'a | uniq'"); test().run("echo uniq # | uniq"); }`)
	write(tests+"mod.rs", "mod uniq;\n// mod uniq_by;\n")
	got = get()
	require.Empty(t, got.Candidates)
	require.Empty(t, got.Commands)
	require.Zero(t, got.Count)
	require.Contains(t, got.Note, noStaticTests)

	// Restoring the candidate tree cannot promote it over a direct link.
	write(tests+"mod.rs", "mod uniq; mod uniq_by;")
	const linked = crate + "tests/direct.rs"
	s.graph.AddNode(&graph.Node{ID: linked + "::checks", Name: "checks", FilePath: linked, Kind: graph.KindFunction, Language: "rust"})
	s.graph.AddEdge(&graph.Edge{From: linked + "::checks", To: helper, Kind: graph.EdgeTests})
	got = get()
	require.Equal(t, 1, got.Count)
	require.Len(t, got.Targets, 1)
	require.Equal(t, linked, got.Targets[0].File)
	require.Empty(t, got.WithoutLinks)
	require.Empty(t, got.Candidates)
	require.Empty(t, got.Commands)
}
