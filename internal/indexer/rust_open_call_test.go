//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// rustCallRows lists the Rust calls with a path or a plain name in a store.
func rustCallRows(t *testing.T, g graph.Store) []string {
	t.Helper()
	var out []string
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if e.Meta["rust_path"] == nil && e.Meta["rust_bare_call"] != true {
			continue
		}
		for key := range e.Meta {
			require.False(t, strings.HasPrefix(key, "restub_"), "%s keeps %s", e.To, key)
		}
		out = append(out, fmt.Sprintf("%s:%d %v -> %s %s", e.FilePath, e.Line, e.Meta["rust_path"], e.To, e.Origin))
	}
	slices.Sort(out)
	return out
}

// openRustPathCalls makes every path call of a store wait for its name, as if its
// function had never been there, and returns the names.
func openRustPathCalls(g graph.Store) []string {
	var names []string
	var batch []graph.EdgeReindex
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		path, _ := e.Meta["rust_path"].(string)
		if !strings.Contains(path, "::") {
			continue
		}
		name := path[strings.LastIndex(path, "::")+2:]
		names = append(names, name)
		if graph.IsUnresolvedTarget(e.To) {
			continue
		}
		old := e.To
		e.To, e.Origin, e.Confidence, e.ConfidenceLabel = graph.UnresolvedMarker+name, "", 0, ""
		delete(e.Meta, "rust_resolution")
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: old})
	}
	g.ReindexEdges(batch)
	slices.Sort(names)
	return slices.Compact(names)
}

func TestRustStandaloneTestEdges(t *testing.T) {
	root := t.TempDir()
	api := filepath.Join(root, "src", "api.rs")
	testFile := filepath.Join(root, "tests", "it.rs")
	writeFileMk(t, filepath.Join(root, "Cargo.toml"), "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	writeFileMk(t, filepath.Join(root, "src", "lib.rs"), "pub mod api;\npub fn shared() {}\n")
	writeFileMk(t, api, "// added later\n")
	writeFileMk(t, testFile, "#[test]\nfn t() { app::shared(); app::api::later(); }\n")

	g := graph.New()
	idx := newTestIndexer(g)
	t.Cleanup(idx.Close)
	idx.Registry().Register(languages.NewRustExtractor())
	idx.Registry().Register(languages.NewTOMLExtractor())
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	const caller = "tests/it.rs::t"
	const shared = "src/lib.rs::shared"
	const later = "src/api.rs::later"
	require.NotNil(t, findEdge(g, graph.EdgeCalls, caller, shared))
	require.NotNil(t, findEdge(g, graph.EdgeTests, caller, shared))
	require.Nil(t, findEdge(g, graph.EdgeTests, caller, later))

	// Only the definition changes. The incoming resolver must revisit
	// coverage of the caller without needing to parse the test again.
	bumpMtime(t, api, "pub fn later() {}\n")
	result, err := idx.IncrementalReindexPaths(root, []string{api})
	require.NoError(t, err)
	require.NotContains(t, result.ReparsedFiles, testFile)
	require.NotNil(t, findEdge(g, graph.EdgeCalls, caller, later))
	require.NotNil(t, findEdge(g, graph.EdgeTests, caller, later))
	require.NotNil(t, findEdge(g, graph.EdgeTests, caller, shared))
}

func TestRustExampleManifestOnlySave(t *testing.T) {
	const pkg = "[package]\nname = \"app\"\nversion = \"0.1.0\"\n"
	const declared = "\n[[example]]\nname = \"tool\"\npath = \"tools/demo.rs\"\n"
	const manual = "autoexamples = false\n"
	files := map[string]string{
		"app/Cargo.toml":              pkg,
		"app/tools/demo.rs":           "pub struct Tool;\nimpl Tool { pub fn run() {} }\nfn main() { Tool::run(); }\n#[test]\nfn tool() { app::shared(); Tool::run(); }\n",
		"app/src/lib.rs":              "pub fn shared() {}\npub fn caller() { Tool::run(); }\n",
		"app/tests/it.rs":             "#[test]\nfn t() { app::shared(); }\n",
		"app/examples/tour/main.rs":   "fn main() { Worker::check(); }\n",
		"app/examples/tour/worker.rs": "pub struct Worker;\nimpl Worker { pub fn check() {} }\n",
		"app/src/unrelated.rs":        "pub fn unrelated() {}\n",
	}
	w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	manifest := filepath.Join(w.repos[0].Path, "Cargo.toml")
	// Changing target membership rereads demo.rs, including its inline
	// test. The integration test in it.rs is an unchanged library caller.
	checkTests := func(g graph.Store, body string) {
		t.Helper()
		want := []string{
			"app/tests/it.rs::t -> app/src/lib.rs::shared",
			"app/tools/demo.rs::tool -> app/src/lib.rs::shared",
			"app/tools/demo.rs::tool -> app/tools/demo.rs::Tool.run",
		}
		var got []string
		for edge := range g.EdgesByKind(graph.EdgeTests) {
			got = append(got, edge.From+" -> "+edge.To)
		}
		require.ElementsMatch(t, want, got, body)
	}
	checkTests(w.store, pkg)
	// Adding a target must revoke an old link. Removing it must reopen
	// the pending name as well, even though no Rust source was saved.
	for _, body := range []string{pkg + declared, pkg, pkg + manual, pkg, pkg + manual + declared, pkg} {
		files["app/Cargo.toml"] = body
		bumpMtime(t, manifest, body)
		_, err := w.mi.IncrementalReindexRepo("app", []string{manifest})
		require.NoError(t, err)
		fresh := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
		require.Equal(t, rustCallRows(t, fresh.store), rustCallRows(t, w.store), body)
		checkTests(fresh.store, body)
		checkTests(w.store, body)
		require.Contains(t, linksOfFile(w.store, "tools/demo.rs"), "3 calls app/tools/demo.rs::Tool.run")
	}
}

// requireSameRustDecisions opens every path call of a store and decides them
// all twice: as a save does, which reads the rows that the calls need, and as an
// index does, which reads the whole graph.
func requireSameRustDecisions(t *testing.T, g graph.Store) {
	t.Helper()
	decided := func() (rows []string) {
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.Meta["rust_path"] != nil {
				rows = append(rows, fmt.Sprintf("%s:%d %v -> %s %s %.2f %v", e.FilePath, e.Line, e.Meta["rust_path"], e.To, e.Origin, e.Confidence, e.Meta["rust_resolution"]))
			}
		}
		slices.Sort(rows)
		return rows
	}
	r, before := resolver.New(g), make(map[string]resolver.DeclarationSurface)
	for n := range g.NodesByKind(graph.KindFile) {
		before[n.FilePath] = nil // the save adds everything
	}
	r.SetPriorDeclarations(before)
	r.ResolveIncomingForNames(openRustPathCalls(g), []string{"app"})
	saved := decided()
	openRustPathCalls(g)
	resolver.ResolveRustScopeCalls(g)
	require.Equal(t, decided(), saved, "decided from the whole graph, and from the rows of the calls")
}

// unrelatedRustFiles keep a start from indexing a repository anew, as it does if
// many of its files have changed.
func unrelatedRustFiles() map[string]string {
	files := make(map[string]string)
	for i := range 6 {
		files[fmt.Sprintf("app/src/pad%d.rs", i)] = fmt.Sprintf("pub fn pad%d() {}\n", i)
	}
	return files
}

// rustOpenCallCase is a Rust project and what is saved in it, file by file.
type rustOpenCallCase struct {
	name  string
	files map[string]string
	steps []map[string]string // what each save writes; "" removes the file
	want  []string            // targets that calls must have at the end, besides being those of a new index
	not   string              // a target that no call may have
	saves bool                // not at a start, which does not know the names that a file no longer declares
}

// rustOpenCallCases are saves that leave calls of an unchanged file waiting for
// their function, or let the function appear.
func rustOpenCallCases() []rustOpenCallCase {
	const (
		builder = "pub struct Builder;\nimpl Builder {\n    pub fn create() -> Builder { Builder }\n}\n\npub struct Pool;\nimpl Pool {\n    pub fn start() -> Pool { Pool }\n}\n\npub fn helper() -> u8 { 1 }\n"
		caller  = "use crate::builder::Builder;\nuse crate::builder::{helper, Pool};\n\npub fn run() {\n    Builder::create();\n    Pool::start();\n    crate::builder::helper();\n    crate::builder::Pool::start();\n    helper();\n}\n"
		lib     = "pub mod builder;\npub mod call;\npub mod other;\n"
	)
	type files = map[string]string
	links := func(file string) []string {
		return []string{file + "::Builder.create", file + "::Pool.start", file + "::helper"}
	}
	base := files{"app/src/lib.rs": lib, "app/src/call.rs": caller, "app/src/builder.rs": builder}
	with := func(more files) files {
		all := maps.Clone(base)
		maps.Copy(all, more)
		return all
	}
	cases := []rustOpenCallCase{
		{"call before function", with(files{"app/src/builder.rs": "// later\n"}), []files{{"app/src/builder.rs": builder}}, links("app/src/builder.rs"), "", false},
		{"file removed and back", base, []files{{"app/src/builder.rs": ""}, {"app/src/builder.rs": builder}}, links("app/src/builder.rs"), "", false},
		{"functions removed and back", base, []files{{"app/src/builder.rs": "pub struct Builder;\npub struct Pool;\n"}, {"app/src/builder.rs": builder}}, links("app/src/builder.rs"), "", false},
		{"file renamed, first the old one", base, []files{{"app/src/builder.rs": ""}, {"app/src/builder/mod.rs": builder}}, links("app/src/builder/mod.rs"), "", false},
		{"file renamed, first the new one", base, []files{{"app/src/builder/mod.rs": builder}, {"app/src/builder.rs": ""}}, links("app/src/builder/mod.rs"), "", true},
		{"file renamed at once", base, []files{{"app/src/builder.rs": "", "app/src/builder/mod.rs": builder}}, links("app/src/builder/mod.rs"), "", false},
		{"types move, first out of the old file", base, []files{{"app/src/builder.rs": "pub use crate::other::{helper, Builder, Pool};\n"}, {"app/src/other.rs": builder}}, links("app/src/other.rs"), "", false},
		{"types move, first into the new file", base, []files{{"app/src/other.rs": builder}, {"app/src/builder.rs": "pub use crate::other::{helper, Builder, Pool};\n"}}, links("app/src/other.rs"), "", true},
		{"calls through Self and self", files{
			"app/src/lib.rs":     lib,
			"app/src/builder.rs": "pub struct Builder;\n",
			"app/src/other.rs":   "use crate::builder::Builder;\nimpl Builder {\n    pub fn run() {\n        Self::create();\n        self::helper();\n    }\n}\n",
		}, []files{{"app/src/builder.rs": builder}}, []string{"app/src/builder.rs::Builder.create"}, "app/src/builder.rs::helper", false},
		{"functions of traits", files{
			"app/src/lib.rs":     lib,
			"app/src/builder.rs": "// later\n",
			"app/src/other.rs":   "use crate::builder::Start;\npub trait Restart: Start {\n    fn again() -> u8;\n}\n",
			"app/src/call.rs":    "use crate::builder::Start;\nuse crate::other::Restart;\npub fn run() {\n    Start::start();\n    Restart::again();\n    Restart::start();\n}\n",
		}, []files{{"app/src/builder.rs": "pub trait Start {\n    fn start() -> u8;\n}\n"}, {"app/src/builder.rs": ""}, {"app/src/builder.rs": "pub trait Start {\n    fn start() -> u8;\n}\n"}}, []string{"app/src/builder.rs::Start.start", "app/src/other.rs::Restart.again"}, "", false},
		{"imported under another name", files{
			"app/src/lib.rs":     lib,
			"app/src/builder.rs": "// later\n",
			"app/src/call.rs":    "use crate::builder::Builder as Pool;\nuse toolbox::Real as Queue;\npub fn run() {\n    Pool::create();\n    Queue::start();\n}\n",
		}, []files{{"app/src/builder.rs": strings.ReplaceAll(builder, "Pool", "Queue")}}, nil, "", false},
		{"a module inside a file, and a folder with a hyphen", files{
			"app/a-one/src/lib.rs":  "pub mod call;\npub mod other;\n",
			"app/a-one/src/call.rs": "use b_two::tools;\npub fn run() {\n    tools::helper();\n    b_two::make();\n}\n",
			"app/b-two/src/lib.rs":  "// later\n",
		}, []files{{"app/b-two/src/lib.rs": "pub fn make() -> u8 { 1 }\npub mod tools {\n    pub fn helper() -> u8 { 1 }\n}\n"}},
			[]string{"app/b-two/src/lib.rs::make", "app/b-two/src/lib.rs::helper"}, "", false},
		{"re-exported with everything else", with(files{"app/src/builder.rs": "pub use crate::other::*;\n"}), []files{{"app/src/other.rs": builder}}, links("app/src/other.rs"), "", false},
		{"types of the standard library", files{
			"app/src/lib.rs":  lib,
			"app/src/call.rs": "use std::sync::Arc;\npub fn run() {\n    Arc::new(1);\n    Vec::new();\n    std::sync::Arc::new(1);\n}\n",
		}, []files{{"app/src/other.rs": "pub struct Pool;\nimpl Pool {\n    pub fn new(n: u8) -> Pool { Pool }\n}\n"}}, nil, "app/src/other.rs::Pool.new", false},
		{"a function of a foreign crate", files{
			"app/src/lib.rs":  lib,
			"app/src/call.rs": "extern crate toolbox;\npub fn run() {\n    toolbox::helper();\n}\n",
		}, []files{{"app/src/other.rs": "pub fn helper() -> u8 { 1 }\n"}}, nil, "app/src/other.rs::helper", false},
		{"a parameter of the name", files{
			"app/src/lib.rs":  lib,
			"app/src/call.rs": "pub fn run(helper: fn() -> u8) {\n    crate::builder::helper();\n}\n",
		}, []files{{"app/src/builder.rs": builder}}, nil, "app/src/builder.rs::helper", false},
		{"one function per platform", with(files{"app/src/builder.rs": "// later\n"}), []files{{"app/src/builder.rs": "pub struct Pool;\nimpl Pool {\n    #[cfg(unix)]\n    pub fn start() -> u8 { 1 }\n    #[cfg(windows)]\n    pub fn start() -> u8 { 2 }\n}\n"}}, nil, "app/src/builder.rs::Pool.start", false},
	}
	for i := range cases {
		cases[i].files = maps.Clone(cases[i].files)
		maps.Copy(cases[i].files, unrelatedRustFiles())
	}
	return cases
}

// saveRustSteps indexes files and saves the steps, each "together", "one by one" or
// "while off", in the order of the file names. It returns what is on disk then.
func saveRustSteps(t *testing.T, files map[string]string, steps []map[string]string, how string) (*startWorkspace, map[string]string) {
	t.Helper()
	w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	markTestSymbolsAndEmitEdges(w.store) // a new index does it before it links these calls
	return w, w.saveRustSteps(t, files, steps, how)
}

func (w *startWorkspace) saveRustSteps(t *testing.T, files map[string]string, steps []map[string]string, how string) map[string]string {
	t.Helper()
	now := maps.Clone(files)
	for _, step := range steps {
		maps.Copy(now, step)
		maps.DeleteFunc(now, func(_, body string) bool { return body == "" })
		var paths []string
		write := func() {
			for _, name := range slices.Sorted(maps.Keys(step)) {
				path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
				paths = append(paths, path)
				if step[name] == "" {
					require.NoError(t, os.Remove(path))
					continue
				}
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				bumpMtime(t, path, step[name])
			}
		}
		switch how {
		case "while off":
			w.startAgain(write, nil)
		case "together":
			write()
			_, err := w.mi.IncrementalReindexRepo("app", paths)
			require.NoError(t, err)
		default:
			write()
			for _, path := range paths {
				_, err := w.mi.IncrementalReindexRepo("app", []string{path})
				require.NoError(t, err)
			}
		}
	}
	return now
}

func TestRustModuleImportForcedEviction(t *testing.T) {
	const caller = "app/src/user.rs"
	const module = "app/src/a.rs"
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = "mod user; mod a;\n"
	files[caller] = "use crate::a::Config;\npub fn run() { Config::new(); }\n"
	files[module] = "pub struct Config;\nimpl Config { pub fn new() -> Self { Config } }\n"
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	check := func(want string) {
		t.Helper()
		var imports []string
		for _, e := range w.store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeImports {
				imports = append(imports, e.To)
			}
		}
		require.Equal(t, []string{want}, imports)
	}
	check(module)
	require.NoError(t, os.Remove(filepath.Join(w.repos[0].Path, "src/a.rs")))
	_, _, err := w.mi.incrementalEvictRepoRaw("app", "src/a.rs")
	require.NoError(t, err)
	check("external::crate/a/Config")
	w.saveRustSteps(t, files, []map[string]string{{module: files[module]}}, "together")
	check(module)
}

func TestRustModuleImportBinaryRoot(t *testing.T) {
	const caller = "app/src/bin/tool/main.rs"
	const module = "app/src/bin/tool/b.rs"
	const part = "pub fn part() {}\n"
	files := unrelatedRustFiles()
	files["app/Cargo.toml"] = "[package]\nname = \"app\"\nversion = \"0.1.0\"\n"
	files["app/src/lib.rs"] = "pub mod b;\n"
	files["app/src/b.rs"] = part
	files[caller] = "mod b;\nuse crate::b::part;\nfn main() { part(); }\n"
	files[module] = part
	w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	check := func(stage, wantImport, wantCall string) {
		t.Helper()
		var imports, calls []string
		for _, e := range w.store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeImports {
				imports = append(imports, e.To)
			}
		}
		for _, e := range w.store.GetOutEdges(caller + "::main") {
			if e.Kind == graph.EdgeCalls {
				calls = append(calls, e.To)
			}
		}
		require.Equal(t, []string{wantImport}, imports, "%s import", stage)
		require.Equal(t, []string{wantCall}, calls, "%s call", stage)
	}
	check("fresh", module, module+"::part")
	files = w.saveRustSteps(t, files, []map[string]string{{caller: "\n" + files[caller]}}, "together")
	check("saved", module, module+"::part")
	files = w.saveRustSteps(t, files, []map[string]string{{module: ""}}, "together")
	check("deleted", "external::crate/b/part", "unresolved::part")
	w.saveRustSteps(t, files, []map[string]string{{module: part}}, "together")
	check("restored", module, module+"::part")
}

func TestRustModuleImportCustomBinary(t *testing.T) {
	const caller = "app/src/custom/main.rs"
	const module = "app/src/custom/b.rs"
	files := unrelatedRustFiles()
	files["app/Cargo.toml"] = "[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[[bin]]\nname = \"tool\"\npath = \"src/custom/main.rs\"\n"
	files["app/src/lib.rs"] = "pub mod b;\n"
	files["app/src/b.rs"] = "pub fn part() {}\n"
	files[caller] = "mod b;\nuse crate::b::part;\nfn main() { part(); }\n"
	files[module] = "pub fn part() {}\n"
	w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	check := func() {
		t.Helper()
		var imports []string
		for _, e := range w.store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeImports {
				imports = append(imports, e.To)
			}
		}
		require.Equal(t, []string{"external::crate/b/part"}, imports)
	}
	check()
	files = w.saveRustSteps(t, files, []map[string]string{{caller: "\n" + files[caller]}}, "together")
	check()
	part := files[module]
	files = w.saveRustSteps(t, files, []map[string]string{{module: ""}}, "together")
	check()
	w.saveRustSteps(t, files, []map[string]string{{module: part}}, "together")
	check()
}

// Deleting a module causes its importers to be read again. A method on
// the result of get still needs both re-exports of Arg outside the save.
func TestRustModuleRestoreKeepsReceiverChain(t *testing.T) {
	const command = "app/src/command.rs"
	const caller = "app/src/parse.rs"
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = "mod command; mod parse; mod parser;\n"
	files[command] = "pub struct Command;\n"
	files["app/src/parser/mod.rs"] = "mod matcher; mod matches;\npub use self::matcher::Matcher;\npub use self::matches::Arg;\n"
	files["app/src/parser/matcher.rs"] = `use crate::parser::Arg;
pub struct Matcher;
impl Matcher {
    pub fn get(&self) -> Option<&Arg> { None }
}
`
	files["app/src/parser/matches/mod.rs"] = "mod arg;\npub use self::arg::Arg;\n"
	files["app/src/parser/matches/arg.rs"] = "pub struct Arg;\nimpl Arg { pub fn values(&self) {} }\n"
	files[caller] = `use crate::command::Command;
use crate::parser::Matcher;
fn parse(_cmd: &Command, matcher: &Matcher) {
    if let Some(a) = matcher.get() {
        a.values();
    }
}
`
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	check := func() {
		t.Helper()
		var targets []string
		for _, e := range w.store.GetOutEdges(caller + "::parse") {
			if e.Kind == graph.EdgeCalls && e.Line == 5 {
				targets = append(targets, e.To)
			}
		}
		require.Equal(t, []string{"app/src/parser/matches/arg.rs::Arg.values"}, targets)
	}
	check()
	body := files[command]
	files = w.saveRustSteps(t, files, []map[string]string{{command: ""}}, "together")
	check()
	w.saveRustSteps(t, files, []map[string]string{{command: body}}, "together")
	check()
	w.startAgain(func() {}, nil)
	check()
}

func TestRustMacroDoesNotCallMethodOnRestore(t *testing.T) {
	const file = "app/src/command.rs"
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = "mod command;\n"
	files[file] = `struct Error;
impl Error { fn format(&self) {} }
fn name() -> String { format!("cmd") }
`
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	check := func() {
		t.Helper()
		var targets []string
		for _, e := range w.store.GetOutEdges(file + "::name") {
			if e.Kind == graph.EdgeCalls && e.Meta["rust_macro"] == true {
				targets = append(targets, e.To)
			}
		}
		require.Equal(t, []string{graph.UnresolvedMarker + "format"}, targets)
	}
	check()
	body := files[file]
	files = w.saveRustSteps(t, files, []map[string]string{{file: ""}}, "together")
	w.saveRustSteps(t, files, []map[string]string{{file: body}}, "together")
	check()
}

func TestRustModuleImportOnSave(t *testing.T) {
	const caller = "app/src/lib.rs"
	files := unrelatedRustFiles()
	files["app/src/b.rs"] = "pub fn part() {}\n"
	files["app/src/c/mod.rs"] = "pub fn part() {}\n"
	source := func(module string) string {
		return "mod b; mod c;\nuse crate::" + module + "::part;\nfn f() { part(); }\n"
	}
	files[caller] = source("b")
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	check := func(target string) {
		t.Helper()
		var got []string
		for _, e := range w.store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeImports {
				require.Equal(t, graph.OriginASTResolved, e.Origin)
				got = append(got, e.To)
			}
		}
		require.Equal(t, []string{target}, got)
		for _, id := range []string{"app/src/b.rs", "app/src/c/mod.rs"} {
			linked := slices.ContainsFunc(w.store.GetInEdges(id), func(e *graph.Edge) bool {
				return e.Kind == graph.EdgeImports && e.From == caller
			})
			require.Equal(t, id == target, linked, "incoming imports of %s", id)
		}
	}
	check("app/src/b.rs")
	files = w.saveRustSteps(t, files, []map[string]string{{caller: source("c")}}, "together")
	check("app/src/c/mod.rs")
	fresh := newStartWorkspace(t, files, languages.NewRustExtractor())
	require.Equal(t, rustCallRows(t, fresh.store), rustCallRows(t, w.store))
}

// A Rust call with a path that is open because its function is not there is
// linked when the function appears, though the calling file is not saved again:
// as a new index links it, whatever the order of the saves, and also when the
// files changed while the daemon was off.
func TestSaveLinksOpenRustPathCalls(t *testing.T) {
	for _, tc := range rustOpenCallCases() {
		for _, how := range []string{"together", "one by one", "while off"} {
			if tc.saves && how == "while off" {
				continue
			}
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				w, now := saveRustSteps(t, tc.files, tc.steps, how)
				got := rustCallRows(t, w.store)
				fresh := newStartWorkspace(t, now, languages.NewRustExtractor())
				require.Equal(t, rustCallRows(t, fresh.store), got, "a new index of the same files")
				for _, want := range tc.want {
					require.True(t, slices.ContainsFunc(got, func(row string) bool { return strings.Contains(row, "-> "+want+" ") }), "no call of %s in\n%s", want, strings.Join(got, "\n"))
				}
				if tc.not != "" {
					require.False(t, slices.ContainsFunc(got, func(row string) bool { return strings.Contains(row, "-> "+tc.not+" ") }), "a call of %s in\n%s", tc.not, strings.Join(got, "\n"))
				}
				requireSameRustDecisions(t, fresh.store)
			})
		}
	}
}

// A save changes no Rust call with a path that is linked, whatever else gets the
// name, and links none to something that its path cannot mean. A new index is not
// the measure here: it goes by the names alone.
func TestSaveLeavesRustPathCallsAlone(t *testing.T) {
	type files = map[string]string
	const (
		pool   = "pub struct Pool;\nimpl Pool {\n    pub fn start() -> Pool { Pool }\n}\n"
		signed = "pub struct Pool;\nimpl Pool {\n    pub fn start() -> u16 { 1 }\n}\n"
		start  = "use crate::one::Pool;\npub fn run() {\n    Pool::start();\n}\n"
		parse  = "pub fn run() {\n    crate::text::parse();\n}\n"
		inner  = "#[cfg(test)]\nmod tests {\n    fn parse() {}\n}\n"
	)
	for _, tc := range []struct {
		name      string
		files     files
		saves     []files
		linked    bool // the calls are linked before the saves, all or none
		confirmed bool // by a language server
	}{
		{"a second type gets the name", files{"app/src/one.rs": pool, "app/src/call.rs": start}, []files{{"app/src/two.rs": pool}}, true, false},
		{"the type implements a trait with the function", files{"app/src/one.rs": pool + "pub trait Start {\n    fn start() -> u8;\n}\n", "app/src/call.rs": start},
			[]files{{"app/src/two.rs": "use crate::one::{Pool, Start};\nimpl Start for Pool {\n    fn start() -> u8 { 2 }\n}\n"}}, true, false},
		{"tests get a function of the name", files{"app/src/text.rs": "pub fn parse() {}\n", "app/src/call.rs": parse}, []files{{"app/src/two.rs": inner}}, true, false},
		{"tests get a function of the name first", files{"app/src/text.rs": "// later\n", "app/src/call.rs": parse}, []files{{"app/src/two.rs": inner}, {"app/src/text.rs": "pub fn parse() {}\n"}}, false, false},
		{"a function gets one of the name inside", files{"app/src/text.rs": "pub fn parse() {}\n", "app/src/call.rs": parse},
			[]files{{"app/src/two.rs": "pub fn outer() {\n    fn parse() {}\n}\n"}}, true, false},
		{"a call that a language server confirmed", files{"app/src/one.rs": pool, "app/src/call.rs": start}, []files{{"app/src/one.rs": signed, "app/src/two.rs": pool}}, true, true},
		{"re-export switched, and the old type changed", files{
			"app/src/one.rs": pool, "app/src/prelude.rs": "pub use crate::one::Pool;\n",
			"app/src/call.rs": "use crate::prelude::Pool;\npub fn run() {\n    Pool::start();\n    crate::prelude::Pool::start();\n}\n",
		}, []files{{"app/src/one.rs": signed, "app/src/two.rs": pool, "app/src/prelude.rs": "pub use crate::two::Pool;\n"}}, true, false},
		{"functions of the standard library", files{
			"app/src/call.rs": "use std::fs as f;\nuse std::{mem, thread};\npub fn run() {\n    thread::spawn();\n    f::read();\n    mem::swap();\n    std::mem::swap();\n    core::mem::swap();\n}\n",
		}, []files{{"app/src/two.rs": "pub fn spawn() {}\npub fn read() {}\n", "app/src/mem.rs": "pub fn swap() {}\n"}}, false, false},
		{"types of the standard library", files{
			"app/src/call.rs": "use std::fs::File;\npub fn run() {\n    File::create();\n    std::fs::File::create();\n}\nmod tests {\n    use std::time::Instant;\n    fn now() {\n        Instant::now();\n    }\n}\n",
		}, []files{{"app/src/two.rs": "pub struct File;\nimpl File {\n    pub fn create() -> File { File }\n}\npub struct Instant;\nimpl Instant {\n    pub fn now() -> Instant { Instant }\n}\n"}}, false, false},
		{"a macro and a function of a foreign crate", files{
			"app/src/call.rs": "pub fn run() {\n    tracing::info!(\"x\");\n    tracing::event();\n}\n",
		}, []files{{"app/src/two.rs": "pub fn info() {}\npub fn event() {}\n"}}, false, false},
		{"a type and a function of another crate", files{
			"app/a/src/call.rs": "use crate::one::Pool;\npub fn run() {\n    Pool::start();\n    crate::one::helper();\n}\n",
		}, []files{{"app/b/src/one.rs": pool + "pub fn helper() {}\n"}}, false, false},
	} {
		for _, how := range []string{"saved", "while off"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				now := maps.Clone(tc.files)
				maps.Copy(now, unrelatedRustFiles())
				w := newStartWorkspace(t, now, languages.NewRustExtractor())
				for e := range w.store.EdgesByKind(graph.EdgeCalls) {
					require.Equal(t, tc.linked, !graph.IsUnresolvedTarget(e.To), "%s:%d %s", e.FilePath, e.Line, e.To)
					if tc.confirmed {
						require.True(t, w.store.SetEdgeProvenance(e, graph.OriginLSPResolved))
					}
				}
				before := rustCallRows(t, w.store)
				require.NotEmpty(t, before)
				for _, save := range tc.saves {
					var paths []string
					write := func() {
						for _, name := range slices.Sorted(maps.Keys(save)) {
							path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
							require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
							bumpMtime(t, path, save[name])
							paths = append(paths, path)
						}
					}
					if how == "while off" {
						w.startAgain(write, nil)
						continue
					}
					write()
					_, err := w.mi.IncrementalReindexRepo("app", paths)
					require.NoError(t, err)
				}
				require.Equal(t, before, rustCallRows(t, w.store), "as before the saves")
			})
		}
	}
}

// An explicit use disambiguates two types with the same name. When its
// provider disappears the call must not drift to the surviving namesake.
func TestRustSaveFollowsImportedOwnerAmongHomonyms(t *testing.T) {
	const pool = "pub struct Pool;\nimpl Pool {\n    pub fn start() -> Pool { Pool }\n}\n"
	const one = "app/src/one.rs"
	const call = "app/src/call.rs"
	for _, how := range []string{"together", "while off"} {
		t.Run(how, func(t *testing.T) {
			files := unrelatedRustFiles()
			files[one], files["app/src/two.rs"] = pool, pool
			files[call] = "use crate::one::Pool;\npub fn run() {\n    Pool::start();\n}\n"
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			check := func(want string) {
				t.Helper()
				var targets []string
				for _, e := range w.store.GetOutEdges(call + "::run") {
					if e.Kind == graph.EdgeCalls {
						if graph.IsUnresolvedTarget(e.To) {
							targets = append(targets, "open")
						} else {
							targets = append(targets, e.To)
						}
					}
				}
				require.Equal(t, []string{want}, targets)
			}
			check(one + "::Pool.start")
			for _, step := range []struct{ file, body, target string }{
				{one, "// nothing\n", "open"},
				{one, pool, one + "::Pool.start"},
				{one, strings.ReplaceAll(pool, "Pool", "Queue"), "open"},
				{one, pool, one + "::Pool.start"},
				{"app/src/three.rs", pool, one + "::Pool.start"},
				{one, "pub use crate::three::Pool;\n", "app/src/three.rs::Pool.start"},
			} {
				files = w.saveRustSteps(t, files, []map[string]string{{step.file: step.body}}, how)
				check(step.target)
			}
		})
	}
}

// In a linked worktree the calls are in the copy of the repository that it shares,
// and only the saved files are its own. It reads some of the calling files again
// after the incoming pass and leaves their calls open then, linked or not.
func TestWorktreeLinksOpenRustPathCalls(t *testing.T) {
	inRepo := func(files map[string]string) map[string]string {
		out := make(map[string]string, len(files))
		for name, body := range files {
			out[strings.TrimPrefix(name, "app/")] = body
		}
		return out
	}
	leavesOpen := []string{
		"call before function", "file renamed, first the old one", "types move, first out of the old file", "calls through Self and self",
		"functions of traits", "imported under another name", "a module inside a file, and a folder with a hyphen", "re-exported with everything else",
	}
	calls := func(g graph.Reader) map[string]string {
		rows := make(map[string]string)
		for _, e := range g.AllEdges() {
			if path, _ := e.Meta["rust_path"].(string); path != "" {
				rows[fmt.Sprintf("%s:%d %s", e.FilePath, e.Line, path)] = e.To + " " + e.Origin
			}
		}
		return rows
	}
	for _, tc := range rustOpenCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixtureWithTree(t, inRepo(tc.files))
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, c)
			for _, step := range tc.steps {
				for name, body := range inRepo(step) {
					if body == "" {
						require.NoError(t, os.Remove(filepath.Join(f.worktree, name)))
						continue
					}
					require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(f.worktree, name)), 0o755))
					builderWriteFile(t, f.worktree, name, body)
				}
				coordinatorReconcile(t, c)
			}
			flat := builderOpenStore(t, "flat")
			builderIndex(t, flat, f.worktree)
			view := chainMaterialize(t, f)
			defer view.Close()
			want, got := calls(flat), calls(view.Reader)
			if slices.Contains(leavesOpen, tc.name) {
				for call, to := range got {
					if graph.IsUnresolvedTarget(strings.TrimSpace(to)) {
						got[call] = want[call]
					}
				}
			}
			require.Equal(t, want, got, "a new index of the same files")
		})
	}
}

// Calls that an earlier version has left open are linked when their own file is
// saved with another call or variable.
func TestSaveLinksOpenRustPathCallsOfTheFile(t *testing.T) {
	const call = "use crate::builder::{Builder, Pool};\n\npub fn run() {\n    Builder::create();\n    crate::builder::helper();\n}\n"
	files := map[string]string{
		"app/src/lib.rs":     "pub mod builder;\npub mod call;\n",
		"app/src/builder.rs": "pub struct Builder;\nimpl Builder {\n    pub fn create() -> u8 { 1 }\n}\npub struct Pool;\nimpl Pool {\n    pub fn start() -> u8 { 1 }\n}\npub fn helper() -> u8 { 1 }\n",
		"app/src/call.rs":    call,
	}
	for name, added := range map[string]string{"call": "Pool::start();", "variable": "let _n = 1;"} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			require.NotEmpty(t, openRustPathCalls(w.store))
			path := filepath.Join(w.repos[0].Path, "src", "call.rs")
			edited := strings.Replace(call, "helper();", "helper();\n    "+added, 1)
			bumpMtime(t, path, edited)
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			now := maps.Clone(files)
			now["app/src/call.rs"] = edited
			fresh := newStartWorkspace(t, now, languages.NewRustExtractor())
			require.Equal(t, rustCallRows(t, fresh.store), rustCallRows(t, w.store), "a new index of the same files")
		})
	}
}
