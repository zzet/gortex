//go:build !gortex_mcp_sharded || gortex_mcp_shard2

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
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/textsafe"
)

func TestRustCommandTestCandidates(t *testing.T) {
	const crate = "crates/nu-command/"
	const helper = crate + "src/filters/uniq.rs::uniq"
	const tests = crate + "tests/commands/"
	const entry = "mod commands;\nuse nu_test_support::harness::main;\n"
	const prelude = "use nu_test_support::prelude::*;\n#[test]\nfn checks_command() {\n"
	dir := filepath.Join(t.TempDir(), "working copy")
	manifest, ok := textsafe.ShellQuote(filepath.Join(dir, crate, "Cargo.toml"))
	require.True(t, ok)
	run := "cargo test --manifest-path " + manifest + " -p nu-command --test tests -- commands::uniq"
	write := func(file, data string) {
		t.Helper()
		file = filepath.Join(dir, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, []byte(data), 0644))
	}
	write("Cargo.toml", "[workspace]\nmembers = ['crates/*']\n")
	write(crate+"Cargo.toml", "[package]\nname='nu-command'\nautotests=false\n[[test]]\nname='tests'\npath='tests/main.rs'\nharness=false\n")
	write(crate+"tests/main.rs", entry)
	write(tests+"mod.rs", "mod unrelated;\nmod uniq;\nmod uniq_by;\n")
	write(tests+"unrelated/mod.rs", "mod other;")
	write(tests+"unrelated/other.rs", prelude+`test().run("[] | uniq"); }`)
	write(tests+"uniq.rs", prelude+`test().run("[1 1] | uniq"); }`)
	write(tests+"uniq_by.rs", prelude+`let code = r#"[{a: 1} {b: 2}] | uniq-by a"#; test().run(code); }`)
	write("crates/other/tests/commands/uniq.rs", prelude+`test().run("[1 1] | uniq"); }`)
	s := newReadGuardServer(t, dir)
	s.graph.AddNode(&graph.Node{ID: helper, Kind: graph.KindFunction, Name: "uniq", FilePath: crate + "src/filters/uniq.rs", Language: "rust", StartLine: 7, EndLine: 85})
	const trait = "crates/nu-protocol/src/engine/command.rs::Command.run"
	s.graph.AddNode(&graph.Node{ID: trait, Name: "run", Kind: graph.KindMethod, Language: "rust", Meta: map[string]any{"receiver": "Command", "trait_decl": "true"}})
	callerIDs := map[string]string{}
	for _, tc := range []struct{ file, typ, command string }{{"uniq", "Uniq", "uniq"}, {"uniq_by", "UniqBy", "uniq-by"}} {
		file := crate + "src/filters/" + tc.file + ".rs"
		write(file, fmt.Sprintf("struct %s;\nimpl Command for %s {\nfn name(&self) -> &str { %q }\nfn run(&self) { uniq(); }\n}\n", tc.typ, tc.typ, tc.command))
		id := file + "::" + tc.typ + ".run"
		callerIDs[tc.file] = id
		s.graph.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: "run", FilePath: file, Language: "rust", StartLine: 4, Meta: map[string]any{"receiver": tc.typ}})
		s.graph.AddEdge(&graph.Edge{From: id, To: helper, Kind: graph.EdgeCalls, Confidence: 1})
		target := trait
		if tc.file == "uniq_by" {
			target = "unresolved::Command.run"
		}
		s.graph.AddEdge(&graph.Edge{From: id, To: target, Kind: graph.EdgeOverrides})
	}
	type targets struct {
		Candidates   []inferredTestCandidate `json:"inferred_candidates"`
		Targets      []struct{ File string } `json:"test_targets"`
		Commands     []string                `json:"run_commands"`
		Suggestions  []string                `json:"inferred_run_commands"`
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
	var firstReads []string
	reviewDiskReadHook = func(file string, _ []byte) { firstReads = append(firstReads, file) }
	t.Cleanup(func() { reviewDiskReadHook = nil })
	got := get()
	reviewDiskReadHook = nil
	require.NotContains(t, firstReads, tests+"unrelated/mod.rs")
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
	require.Empty(t, got.Commands)
	require.Equal(t, []string{run}, got.Suggestions)
	require.Empty(t, s.engine.GetTesters(helper))
	compact := testTargetsText(t, s, map[string]any{"ids": helper, "compact": true})
	require.True(t, strings.HasPrefix(compact, noStaticTests+"\n"))
	require.Equal(t, 1, strings.Count(compact, "inferred run: "+run))
	require.NotContains(t, compact, "\nrun: ")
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
	require.Equal(t, got.Suggestions, contract.InferredRunCommands)
	require.Empty(t, contract.VerificationCommand)
	require.NotContains(t, contract.StopCondition, "cargo test")
	require.NotNil(t, contract.EditStrategy)
	require.Contains(t, contract.EditStrategy.Safety, noStaticTests)
	require.NotContains(t, strings.Join(contract.EditStrategy.Safety, " "), "add one")

	// An edited caller is a seed, so it won't be in the first impact tier.
	req.Params.Arguments = map[string]any{"source": "symbols", "symbols": helper + "," + callerIDs["uniq"], "format": "json"}
	both, err := s.handleChangeContract(t.Context(), req)
	require.NoError(t, err)
	var changedCaller changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(readText(t, both)), &changedCaller))
	require.Equal(t, got.Candidates, changedCaller.InferredCandidates)

	// A custom test runner need not accept libtest substring filters.
	write(crate+"tests/main.rs", "mod commands;\nfn main() {}\n")
	got = get()
	require.Len(t, got.Candidates, 2)
	require.Empty(t, got.Commands)
	require.Nil(t, got.Suggestions)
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
	require.Nil(t, got.Suggestions)
	require.Zero(t, got.Count)
	require.Contains(t, got.Note, noStaticTests)

	// Restoring the candidate tree cannot promote it over a direct link.
	write(tests+"mod.rs", "mod uniq; mod uniq_by;")
	const linked = crate + "tests/direct.rs"
	write(crate+"tests/main.rs", entry+"mod direct;\n")
	write(linked, "#[test] fn checks() { uniq(); }")
	s.graph.AddNode(&graph.Node{ID: linked + "::checks", Name: "checks", FilePath: linked, Kind: graph.KindFunction, Language: "rust"})
	s.graph.AddEdge(&graph.Edge{From: linked + "::checks", To: "annotation::rust::test", Kind: graph.EdgeAnnotated})
	s.graph.AddEdge(&graph.Edge{From: linked + "::checks", To: helper, Kind: graph.EdgeCalls, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: linked + "::checks", To: helper, Kind: graph.EdgeTests})
	got = get()
	require.Equal(t, 1, got.Count)
	require.Len(t, got.Targets, 1)
	require.Equal(t, linked, got.Targets[0].File)
	require.Empty(t, got.WithoutLinks)
	require.Empty(t, got.Candidates)
	require.Empty(t, got.Commands)
	require.Empty(t, got.Suggestions)
	req.Params.Arguments = map[string]any{"symbols": helper, "format": "json"}
	res, err := s.handleChangeContract(t.Context(), req)
	require.NoError(t, err)
	var linkedContract changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(readText(t, res)), &linkedContract))
	require.Equal(t, []any{linked}, linkedContract.Blast["test_files"])
	require.NotNil(t, linkedContract.EditStrategy)
	require.Contains(t, linkedContract.EditStrategy.Safety, "1 test file(s) statically linked to the changed set")
	require.Empty(t, linkedContract.InferredCandidates)
}

func rustCargoFixture(t *testing.T, files map[string]string) (*Server, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "working copy")
	require.NoError(t, os.MkdirAll(dir, 0755))
	s := newReadGuardServer(t, dir)
	extractor := languages.NewRustExtractor()
	for file, source := range files {
		abs := filepath.Join(dir, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0755))
		require.NoError(t, os.WriteFile(abs, []byte(source), 0644))
		if strings.HasSuffix(file, ".rs") {
			result, err := extractor.Extract(file, []byte(source))
			require.NoError(t, err)
			s.graph.AddBatch(result.Nodes, result.Edges)
		} else if filepath.Base(file) == "Cargo.toml" {
			manifest, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
			require.NoError(t, err)
			s.graph.AddBatch(manifest.Nodes, manifest.Edges)
		}
	}
	return s, dir
}

func TestRustLinkedCargoTests(t *testing.T) {
	const (
		api    = "crates/support/src/lib.rs::prepare"
		crate  = "crates/checks/"
		helper = crate + "tests/fixtures.rs::setup"
		cases  = crate + "tests/shared/cases.rs"
		unused = crate + "tests/fixtures.rs::unused"
	)
	s, dir := rustCargoFixture(t, map[string]string{
		"crates/support/Cargo.toml": "[package]\nname='support'\n",
		"crates/support/src/lib.rs": "pub fn prepare() {}",
		crate + "Cargo.toml": `[package]
name = "checks"
autotests = false
[[test]]
name = "database"
path = "tests/entry.rs"
[[test]]
name = "other"
path = "tests/unrelated.rs"
`,
		crate + "tests/entry.rs": `mod fixtures;
#[path = "shared/cases.rs"] mod records;`,
		crate + "tests/fixtures.rs": `pub fn setup() { support::prepare(); }
pub fn unused() {}`,
		cases: `use crate::fixtures::setup;
#[sqlx::test(migrations = "./schema")] async fn persists() { support::prepare(); }
#[test] fn loads() { setup(); }
#[rstest::rstest] #[case(1)] fn generated(#[case] _n: u32) { setup(); }`,
		crate + "tests/unrelated.rs": `#[test] fn unrelated() { let _f = support::prepare; }
#[test] fn guessed() {}`,
		crate + "tests/orphan.rs": "#[test] fn orphan() { support::prepare(); }",
	})
	// Use resolved identities as supplied by the caller graph. A test-path
	// helper also has a derived tests edge, but isn't a libtest function.
	s.graph.AddEdge(&graph.Edge{From: helper, To: api, Kind: graph.EdgeTests, Origin: graph.OriginASTInferred})
	for from, to := range map[string]string{
		helper:                            api,
		cases + "::persists":              api,
		cases + "::loads":                 helper,
		cases + "::generated":             helper,
		crate + "tests/orphan.rs::orphan": api,
	} {
		s.graph.AddEdge(&graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved, Confidence: 1})
	}
	// A shorter reference must neither qualify as a call nor hide a real
	// two-hop path from the same test function.
	s.graph.AddEdge(&graph.Edge{From: cases + "::loads", To: api, Kind: graph.EdgeReferences, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: crate + "tests/unrelated.rs::unrelated", To: api, Kind: graph.EdgeReferences, Confidence: 1})
	s.graph.AddEdge(&graph.Edge{From: crate + "tests/unrelated.rs::guessed", To: api, Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred})
	manifest, ok := textsafe.ShellQuote(filepath.Join(dir, crate, "Cargo.toml"))
	require.True(t, ok)
	base := "cargo test --manifest-path " + manifest + " -p checks --test database -- "
	commands := []string{base + "--exact records::loads", base + "--exact records::persists", base + "records::generated"}
	var got struct {
		Targets   []testTarget `json:"test_targets"`
		Commands  []string     `json:"run_commands"`
		Uncovered []string     `json:"uncovered"`
	}
	out := testTargetsText(t, s, map[string]any{"ids": api + "," + helper + "," + unused, "format": "json"})
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, []testTarget{{File: cases, Functions: []string{"generated", "loads", "persists"}}}, got.Targets)
	require.Equal(t, commands, got.Commands)
	require.Equal(t, []string{unused}, got.Uncovered)
	direct := s.testTargetsFor(t.Context(), []string{api}, 1)
	require.Equal(t, []string{commands[1]}, direct.runCommands)
	require.Empty(t, direct.uncovered)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"symbols": api, "format": "json"}
	res, err := s.handleChangeContract(t.Context(), req)
	require.NoError(t, err)
	var contract changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(readText(t, res)), &contract))
	require.Equal(t, []any{cases}, contract.Blast["test_files"])
	require.Equal(t, strings.Join(commands, " && "), contract.VerificationCommand)
	require.Empty(t, contract.InferredCandidates)
}

func TestRustCargoTestSelectors(t *testing.T) {
	const seed = "src/lib.rs::prepare"
	s, dir := rustCargoFixture(t, map[string]string{
		"Cargo.toml":           "[package]\nname='planner'\n",
		"src/lib.rs":           "pub fn prepare() {}\n#[cfg(test)] mod checks;",
		"src/checks.rs":        "mod nested { #[test] fn loads() { crate::prepare(); } }",
		"tests/smoke.rs":       "#[test] fn checks() { planner::prepare(); }",
		"tests/batch/main.rs":  "mod cases;",
		"tests/batch/cases.rs": "#[test] fn loads() { planner::prepare(); }",
	})
	resolver.ResolveRustScopeCalls(s.graph)
	manifest, ok := textsafe.ShellQuote(filepath.Join(dir, "Cargo.toml"))
	require.True(t, ok)
	base := "cargo test --manifest-path " + manifest + " -p planner "
	got := s.testTargetsFor(t.Context(), []string{seed}, 1)
	require.Equal(t, []string{
		base + "--lib -- --exact checks::nested::loads",
		base + "--test batch -- --exact cases::loads",
		base + "--test smoke -- --exact checks",
	}, got.runCommands)
}

func TestRustCargoScopedCallPaths(t *testing.T) {
	const seed = "src/backend.rs::prepare"
	s, dir := rustCargoFixture(t, map[string]string{
		"Cargo.toml":     "[package]\nname='planner'\n",
		"src/backend.rs": "pub fn prepare() {}",
		"src/lib.rs": `#[path = "backend.rs"] mod util;
fn setup() { crate::util::prepare(); }
#[cfg(test)] mod checks {
    #[test] fn loads() {
        super::setup();
        crate::other::prepare();
    }
    #[test] fn unrelated() { crate::other::prepare(); }
}`,
	})
	resolver.ResolveRustScopeCalls(s.graph)
	// The scope pass can bind the wrong prefix by the unique trailing name.
	// Only the two-hop route is backed by the target's module tree.
	direct := s.testTargetsFor(t.Context(), []string{seed}, 1)
	require.Equal(t, []string{seed}, direct.uncovered)
	got := s.testTargetsFor(t.Context(), []string{seed}, 2)
	require.Equal(t, []testTarget{{File: "src/lib.rs", Functions: []string{"loads"}}}, got.targets)
	manifest, ok := textsafe.ShellQuote(filepath.Join(dir, "Cargo.toml"))
	require.True(t, ok)
	command := "cargo test --manifest-path " + manifest + " -p planner --lib -- --exact checks::loads"
	require.Equal(t, []string{command}, got.runCommands)

	p := &prediction{
		nodes:        []*graph.Node{s.graph.GetNode(seed)},
		changedIDs:   []string{seed},
		touchedFiles: []string{"src/backend.rs", "client/api.py"},
		impact:       &analysis.ImpactResult{TestFiles: []string{"client/tests/test_api.py"}},
	}
	env := s.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, command, env.VerificationCommand)
	require.Contains(t, env.Reasons, changeReason{
		Family: "verification", Severity: "info", Message: "run the covering tests in: ./client/tests", Confidence: 1,
	})
	require.NotContains(t, env.StopCondition, "run the covering tests in:")
}

func TestRustCargoImportedModuleCalls(t *testing.T) {
	s, dir := rustCargoFixture(t, map[string]string{
		"Cargo.toml":  "[package]\nname='planner'\n",
		"src/util.rs": "pub fn helper() {}",
		"src/lib.rs": `mod util;
#[cfg(test)] mod tests {
    use super::*;
    use std::{fs, io};
    use std::io::*;
    #[test] fn from_parent() { util::helper(); }
}
#[cfg(test)] mod grouped {
    use super::{*, util::{self as tools}};
    #[test] fn from_group() { util::helper(); }
    #[test] fn from_alias() { tools::helper(); }
}
#[cfg(test)] mod renamed {
    use super::*;
    use std::{fs, io::{self as util, Read}};
    #[test] fn alias_shadows_parent() { util::helper(); }
}
#[cfg(test)] mod external {
    use std::{fs, io::{self, *}};
    use super::*;
    #[test] fn standard_glob() { util::helper(); }
}
#[cfg(test)] mod competing {
    use std::{fs, io::{self, *}};
    use super::*;
    mod std { pub mod io { pub mod util {} } }
    #[test] fn ambiguous_glob() { util::helper(); }
}
#[cfg(test)] mod explicit {
    use crate::util;
    #[test] fn from_crate() { util::helper(); }
}
#[cfg(test)] mod sibling {
    #[test] fn no_import() { util::helper(); }
}
#[cfg(test)] mod shadowed {
    use super::*;
    mod util {}
    #[test] fn wrong_module() { util::helper(); }
}`,
	})
	resolver.ResolveRustScopeCalls(s.graph)
	got := s.testTargetsFor(t.Context(), []string{"src/util.rs::helper"}, 1)
	require.Equal(t, []testTarget{{File: "src/lib.rs", Functions: []string{"from_alias", "from_crate", "from_group", "from_parent", "standard_glob"}}}, got.targets)
	manifest, ok := textsafe.ShellQuote(filepath.Join(dir, "Cargo.toml"))
	require.True(t, ok)
	base := "cargo test --manifest-path " + manifest + " -p planner --lib -- --exact "
	require.Equal(t, []string{
		base + "explicit::from_crate",
		base + "external::standard_glob",
		base + "grouped::from_alias",
		base + "grouped::from_group",
		base + "tests::from_parent",
	}, got.runCommands)
}

func TestRustCargoWorkspaceDependency(t *testing.T) {
	const seed = "support/src/lib.rs::prepare"
	for _, tc := range []struct{ name, dependency, selector, wrong string }{
		{"direct", "support-kit={path='../support'}", "support_kit", "kit"},
		{"inherited", "support-kit={workspace=true}", "support_kit", "kit"},
		{"renamed", "kit={package='support-kit',path='../support'}", "kit", "support_kit"},
		{"inherited rename", "kit.workspace=true", "kit", "support_kit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := rustCargoFixture(t, map[string]string{
				"Cargo.toml": `[workspace]
members=['checks','support','other']
[workspace.dependencies]
support-kit={path='support'}
kit={package='support-kit',path='support'}
`,
				"support/Cargo.toml": "[package]\nname='support-kit'\n",
				"support/src/lib.rs": "pub fn prepare() {}",
				"checks/Cargo.toml":  "[package]\nname='checks'\n[dev-dependencies]\n" + tc.dependency + "\n",
				"checks/tests/smoke.rs": fmt.Sprintf(`#[test] fn loads() { %s::prepare(); }
#[test] fn wrong_name() { %s::prepare(); }`, tc.selector, tc.wrong),
				"other/Cargo.toml":     "[package]\nname='other'\n",
				"other/tests/smoke.rs": "#[test] fn unrelated() { support_kit::prepare(); }",
			})
			resolver.ResolveRustScopeCalls(s.graph)
			got := s.testTargetsFor(t.Context(), []string{seed}, 1)
			require.Equal(t, []testTarget{{File: "checks/tests/smoke.rs", Functions: []string{"loads"}}}, got.targets)
			manifest, ok := textsafe.ShellQuote(filepath.Join(dir, "checks", "Cargo.toml"))
			require.True(t, ok)
			require.Equal(t, []string{"cargo test --manifest-path " + manifest + " -p checks --test smoke -- --exact loads"}, got.runCommands)
		})
	}
}

func TestRustCargoCrossRepoCallers(t *testing.T) {
	s, g := setupContractMultiRepoServer(t, "provider", "client")
	for repo, src := range map[string]string{
		"provider": "pub fn prepare() {}",
		"client": `extern crate provider;
use provider::prepare;
#[test] fn qualified() { provider::prepare(); }
#[test] fn imported() { prepare(); }
#[test] fn unrelated() { unknown::prepare(); }`,
	} {
		dir := s.repoRootFor(repo)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0755))
		manifest := []byte("[package]\nname='" + repo + "'\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Cargo.toml"), manifest, 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte(src), 0644))
		m, err := languages.NewTOMLExtractor().Extract(repo+"/Cargo.toml", manifest)
		require.NoError(t, err)
		r, err := languages.NewRustExtractor().Extract(repo+"/src/lib.rs", []byte(src))
		require.NoError(t, err)
		for _, n := range m.Nodes {
			n.RepoPrefix = repo
		}
		for _, n := range r.Nodes {
			n.RepoPrefix = repo
		}
		g.AddBatch(m.Nodes, m.Edges)
		g.AddBatch(r.Nodes, r.Edges)
	}
	resolver.New(g).ResolveAll()
	resolver.NewCrossRepo(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)
	got := s.testTargetsFor(t.Context(), []string{"provider/src/lib.rs::prepare"}, 1)
	require.Equal(t, []testTarget{{File: "client/src/lib.rs", Functions: []string{"imported", "qualified"}}}, got.targets)
	manifest, ok := textsafe.ShellQuote(filepath.Join(s.repoRootFor("client"), "Cargo.toml"))
	require.True(t, ok)
	base := "cargo test --manifest-path " + manifest + " -p client --lib -- --exact "
	require.Equal(t, []string{base + "imported", base + "qualified"}, got.runCommands)

	ctx := outlineBoundContext(s, "provider-only", "", map[string]bool{"provider": true})
	restricted := s.testTargetsFor(ctx, []string{"provider/src/lib.rs::prepare"}, 1)
	require.Empty(t, restricted.targets)
	require.Empty(t, restricted.runCommands)
	require.Zero(t, restricted.covered)
}

func TestRustInferenceScreensOnlyStructuralRunMethods(t *testing.T) {
	seed := &graph.Node{ID: "api.rs::User", Name: "User", Kind: graph.KindType, FilePath: "api.rs", Language: "rust"}
	changed := &graph.Node{ID: "cmd.rs::Changed.run", Name: "run", Kind: graph.KindMethod, Language: "rust"}
	g := graph.New()
	g.AddBatch([]*graph.Node{
		seed, changed,
		{ID: "cmd.rs::Direct.run", Name: "run", Kind: graph.KindMethod, Language: "rust"},
		{ID: "cmd.rs::Maybe.run", Name: "run", Kind: graph.KindMethod, Language: "rust"},
		{ID: "arg", Name: "user", Kind: graph.KindParam, Language: "rust"},
	}, []*graph.Edge{
		{From: "cmd.rs::Direct.run", To: seed.ID, Kind: graph.EdgeReferences, Confidence: .7},
		{From: "arg", To: seed.ID, Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred},
		{From: "arg", To: "cmd.rs::Maybe.run", Kind: graph.EdgeParamOf},
	})
	impact := analysis.AnalyzeImpact(g, []string{seed.ID, changed.ID}, nil, nil)
	require.Equal(t, 1, impact.InferredCount)
	require.Len(t, impact.ByDepth[1], 2)
	inference := contractRustInference(&prediction{nodes: []*graph.Node{seed, changed}, impact: impact})
	require.Contains(t, inference.runs, changed.ID)
	require.Contains(t, inference.runs, "cmd.rs::Direct.run")
	require.NotContains(t, inference.runs, "cmd.rs::Maybe.run")
}

func TestRustInferenceRejectsNonCommandsBeforeReading(t *testing.T) {
	dir := t.TempDir()
	s := newReadGuardServer(t, dir)
	const helper = "helper.rs::work"
	s.graph.AddNode(&graph.Node{ID: helper, Kind: graph.KindFunction, Name: "work", FilePath: "helper.rs", Language: "rust"})
	for _, tc := range []struct {
		typ, impl, override string
		edge                graph.EdgeKind
	}{
		{"Task", "impl Task", "", graph.EdgeCalls},
		{"Worker", "impl OtherCommand for Worker", "unresolved::OtherCommand.run", graph.EdgeCalls},
		{"Callback", "impl Command for Callback", "unresolved::Command.run", graph.EdgeReferences},
	} {
		file := tc.typ + ".rs"
		id := file + "::" + tc.typ + ".run"
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(tc.impl+" { fn run(&self) { work(); } }"), 0644))
		s.graph.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: file, StartLine: 1})
		s.graph.AddEdge(&graph.Edge{From: id, To: helper, Kind: tc.edge, Confidence: 1})
		if tc.override != "" {
			s.graph.AddEdge(&graph.Edge{From: id, To: tc.override, Kind: graph.EdgeOverrides})
		}
	}
	var reads []string
	reviewDiskReadHook = func(file string, _ []byte) { reads = append(reads, file) }
	defer func() { reviewDiskReadHook = nil }()
	out := testTargetsText(t, s, map[string]any{"ids": helper, "format": "json"})
	require.NotContains(t, out, "inferred_candidates")
	require.NotContains(t, out, "inferred_run_commands")
	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"symbols": helper, "format": "json"}
	res, err := s.handleChangeContract(t.Context(), request)
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.NotContains(t, readText(t, res), "inferred_candidates")
	require.Empty(t, reads)
}

func TestRustInferenceLimits(t *testing.T) {
	dir := t.TempDir()
	s := newReadGuardServer(t, dir)
	const helper = "src.rs::helper"
	s.graph.AddNode(&graph.Node{ID: helper, Kind: graph.KindFunction, Name: "helper", Language: "rust", FilePath: "src.rs"})
	ids := []string{helper}
	for i := 0; i < 300; i++ {
		file := fmt.Sprintf("task_%03d.rs", i)
		id := file + "::Task.run"
		ids = append(ids, id)
		s.graph.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: file, StartLine: 1})
		s.graph.AddEdge(&graph.Edge{From: id, To: helper, Kind: graph.EdgeCalls, Confidence: 1})
		s.graph.AddEdge(&graph.Edge{From: id, To: "unresolved::Command.run", Kind: graph.EdgeOverrides})
		if i < maxRustTestSeeds+1 {
			require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("impl Command for Task { fn run(&self) { helper(); } }"), 0644))
		}
	}
	var reads int
	reviewDiskReadHook = func(string, []byte) { reads++ }
	defer func() { reviewDiskReadHook = nil }()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"symbols": strings.Join(ids, ","), "format": "json"}
	res, err := s.handleChangeContract(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, maxRustCommandCallers, reads)
	require.NotContains(t, readText(t, res), "inferred_candidates")
}

func TestRustTestReadLimit(t *testing.T) {
	dir := t.TempDir()
	disk, err := openReviewDiskConfine(dir, nil)
	require.NoError(t, err)
	defer disk.Close()
	search := rustTestSearch{ctx: t.Context(), disk: disk}
	var reads []string
	reviewDiskReadHook = func(file string, _ []byte) { reads = append(reads, file) }
	defer func() { reviewDiskReadHook = nil }()
	buf := make([]byte, maxRustTestFileSize+1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "small.rs"), buf[:maxRustTestFileSize], 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "large.rs"), buf, 0644))
	small, err := search.read("small.rs")
	require.NoError(t, err)
	require.Len(t, small, maxRustTestFileSize)
	_, err = search.read("large.rs")
	require.ErrorIs(t, err, errOversized)
	require.Equal(t, []string{"small.rs"}, reads)
	large, err := disk.readRegularBoundedWithinRoot("large.rs")
	require.NoError(t, err)
	require.Len(t, large, len(buf))
}

func TestRustInferenceSeparateCheckouts(t *testing.T) {
	s, g := setupContractMultiRepoServer(t, "alpha", "beta")
	var ids, want []string
	for _, repo := range []string{"alpha", "beta"} {
		dir := s.repoRootFor(repo)
		require.NotEmpty(t, dir)
		for file, src := range map[string]string{
			"Cargo.toml":    "[package]\nname='nu-command'\n[[test]]\nname='suite'\npath='tests/main.rs'\n",
			"src/lib.rs":    "impl Command for Uniq { fn name(&self) -> &str { \"uniq\" } fn run(&self) { uniq(); } }",
			"tests/main.rs": "mod uniq;",
			"tests/uniq.rs": "use nu_test_support::prelude::*; #[test] fn check() { test().run(\"[] | uniq\"); }",
		} {
			abs := filepath.Join(dir, file)
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0755))
			require.NoError(t, os.WriteFile(abs, []byte(src), 0644))
		}
		file := repo + "/src/lib.rs"
		id, caller := file+"::uniq", file+"::Uniq.run"
		ids = append(ids, id)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "uniq", Language: "rust", FilePath: file, RepoPrefix: repo})
		g.AddNode(&graph.Node{ID: caller, Kind: graph.KindMethod, Name: "run", Language: "rust", FilePath: file, RepoPrefix: repo, StartLine: 1})
		g.AddEdge(&graph.Edge{From: caller, To: id, Kind: graph.EdgeCalls, Confidence: 1})
		g.AddEdge(&graph.Edge{From: caller, To: repo + "::unresolved::Command.run", Kind: graph.EdgeOverrides})
		manifest, ok := textsafe.ShellQuote(filepath.Join(dir, "Cargo.toml"))
		require.True(t, ok)
		want = append(want, "cargo test --manifest-path "+manifest+" -p nu-command --test suite -- uniq")
	}
	const goTest = "alpha/service_test.go"
	g.AddNode(&graph.Node{ID: goTest + "::TestService", FilePath: goTest, Kind: graph.KindFunction, Name: "TestService", RepoPrefix: "alpha", Language: "go"})
	ids = append(ids, goTest+"::TestService")
	out := testTargetsText(t, s, map[string]any{"ids": strings.Join(ids, ","), "format": "json"})
	var got struct {
		Static   []string `json:"run_commands"`
		Inferred []string `json:"inferred_run_commands"`
		Total    int      `json:"total_files"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, 1, got.Total)
	require.Len(t, got.Static, 1)
	require.True(t, strings.HasPrefix(got.Static[0], "go test ") || strings.HasPrefix(got.Static[0], "go -C "))
	require.ElementsMatch(t, want, got.Inferred)
}
