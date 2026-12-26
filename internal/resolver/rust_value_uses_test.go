package resolver

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/reach"
)

func TestRustCargoValueImpact(t *testing.T) {
	const caller = "crates/worker/src/lib.rs"
	const model = "crates/model/src/lib.rs"
	const api = "crates/model/src/api.rs"
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				g = openIdentitySQLite(t)
			}
			for file, source := range map[string]string{
				"crates/model/Cargo.toml": "[package]\nname = \"model-kit\"\n",
				"unrelated/Cargo.toml":    "[package]\nname = \"model-kit\"\n",
				"crates/worker/Cargo.toml": `[package]
name = "worker"
[dependencies]
app-api = { package = "model-kit", path = "../model" }
`,
			} {
				result, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				addRustExtraction(g, result)
			}
			for file, source := range map[string]string{
				model: `pub mod api;
mod hidden;
pub use hidden::{Quota as Limit, MAX as UPPER};
pub(crate) use hidden::PRIVATE_ALIAS;
`,
				api: `pub struct Request { pub batch: u32 }
pub const BATCH_SIZE: u32 = 8;
pub(crate) struct Restricted { pub batch: u32 }
const SECRET: u32 = 9;
`,
				"crates/model/src/hidden.rs": `pub struct Quota { pub n: u32 }
pub const MAX: u32 = 16;
pub const PRIVATE_ALIAS: u32 = 20;
`,
				"unrelated/src/lib.rs": `pub mod api {
    pub struct Request { pub batch: u32 }
    pub const BATCH_SIZE: u32 = 90;
}`,
				caller: `use app_api::api::{Request as Spec, BATCH_SIZE as DEFAULT};
use app_api::api as remote;
struct Request { batch: u32 }
const BATCH_SIZE: u32 = 4;
const SIZE: u32 = app_api::api::BATCH_SIZE;
fn build() { let _ = Spec { batch: DEFAULT }; }
fn direct() { let _ = app_api::api::Request { batch: remote::BATCH_SIZE }; }
fn reexport() { let _ = app_api::Limit { n: app_api::UPPER }; }
fn glob() { use app_api::*; use proptest::prelude::*; let _ = Limit { n: 1 }; }
fn local() { let _ = Request { batch: BATCH_SIZE }; }
fn block_import() { use app_api::api::BATCH_SIZE as RATE; let _ = RATE; }
fn not_in_scope() { let _ = RATE; }
fn private() { let _ = app_api::api::Restricted { batch: app_api::api::SECRET }; }
fn hidden() { let _ = app_api::hidden::Quota { n: app_api::hidden::MAX }; }
fn restricted_alias() { let _ = app_api::PRIVATE_ALIAS; }
fn wrong_name() { let _ = model_kit::api::Request { batch: model_kit::api::BATCH_SIZE }; }
fn unimported() { let _ = Quota { n: MAX }; }
fn shadow() { const DEFAULT: u32 = 2; let _ = DEFAULT; }
`,
			} {
				result, err := languages.NewRustExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				addRustExtraction(g, result)
			}
			New(g).ResolveAll()
			NewCrossRepo(g).ResolveAll()
			ResolveValueRefs(g)
			for _, fn := range []string{"build", "direct"} {
				requireEdge(t, g, caller+"::"+fn, api+"::Request", graph.EdgeInstantiates, fn)
				requireEdge(t, g, caller+"::"+fn, api+"::BATCH_SIZE", graph.EdgeReferences, fn)
			}
			requireEdge(t, g, caller+"::local", caller+"::Request", graph.EdgeInstantiates, "local declaration")
			requireEdge(t, g, caller+"::reexport", "crates/model/src/hidden.rs::Quota", graph.EdgeInstantiates, "public alias")
			requireEdge(t, g, caller+"::glob", "crates/model/src/hidden.rs::Quota", graph.EdgeInstantiates, "glob through public alias")
			requireEdge(t, g, caller+"::reexport", "crates/model/src/hidden.rs::MAX", graph.EdgeReferences, "public alias")
			for seed, want := range map[string][]string{
				api + "::Request":    {"build", "direct"},
				api + "::BATCH_SIZE": {"build", "direct", "block_import", "SIZE"},
			} {
				var got []string
				reach.WalkImpactLive(context.Background(), g, []string{seed}, 50, func(depth int, entries []reach.Entry) bool {
					if depth == 1 {
						for _, entry := range entries {
							got = append(got, strings.TrimPrefix(entry.ID, caller+"::"))
						}
					}
					return true
				})
				require.ElementsMatch(t, want, got, "direct impact for %s", seed)
			}
			for _, fn := range []string{"build", "direct", "private", "hidden", "restricted_alias", "wrong_name", "not_in_scope", "unimported"} {
				for _, edge := range g.GetOutEdges(caller + "::" + fn) {
					if edge.Kind != graph.EdgeInstantiates && edge.Kind != graph.EdgeReferences && edge.Kind != graph.EdgeReads {
						continue
					}
					if edge.Meta["via"] == fnValueCandidateVia {
						require.True(t, graph.IsUnresolvedTarget(edge.To), "callback candidates must not become value links")
						require.NotEqual(t, "api", edge.Meta[metaFnValueName], "a path component is not a callback")
						continue
					}
					if fn == "build" || fn == "direct" {
						require.True(t, strings.HasPrefix(edge.To, api+"::"), "%s also credited %s", fn, edge.To)
					} else {
						require.True(t, graph.IsUnresolvedTarget(edge.To), "%s incorrectly credited %s", fn, edge.To)
					}
				}
			}
		})
	}
}

func TestRustCargoValueDependencyEvidence(t *testing.T) {
	const caller = "app/src/main.rs"
	for _, tc := range []struct {
		name, dependency string
		want             bool
	}{
		{"workspace path", "model-kit.workspace = true", true},
		{"direct path", `model-kit = { path = "../model" }`, true},
		{"no dependency", "", false},
		{"registry dependency", `model-kit = "1"`, false},
		{"wrong package", `model-kit = { package = "other", path = "../model" }`, false},
		{"wrong path", `model-kit = { path = "../absent" }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				"model/src/lib.rs": `pub struct Options { pub count: usize }
pub const COUNT: usize = 2;`,
				caller: `use model_kit::{Options, COUNT};
fn main() { let _ = Options { count: COUNT }; }`,
			})
			for file, source := range map[string]string{
				"Cargo.toml": `[workspace]
members = ["app", "model"]
[workspace.dependencies]
model-kit = { path = "model" }`,
				"model/Cargo.toml": "[package]\nname = \"model-kit\"\n",
				"app/Cargo.toml":   "[package]\nname = \"app\"\n[dependencies]\n" + tc.dependency,
			} {
				result, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				addRustExtraction(g, result)
			}
			New(g).ResolveFilesAndIncoming([]string{caller})
			for _, kind := range []graph.EdgeKind{graph.EdgeInstantiates, graph.EdgeReferences} {
				edge := storedOutEdge(t, g, caller+"::main", kind)
				require.Equal(t, tc.want, strings.HasPrefix(edge.To, "model/src/lib.rs::"), "unexpected target: %s", edge.To)
			}
		})
	}
}

func TestRustCargoValueBinaryRoot(t *testing.T) {
	const caller = "src/cli/args.rs"
	for _, tc := range []struct {
		name, library string
		want          bool
	}{
		{"binary only", "", true},
		{"separate library", "pub struct Marker;", true},
		{"shared module", "mod cli; mod model;", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"src/main.rs":    "mod cli; mod model; fn main() {}",
				"src/cli/mod.rs": "mod args; const LIMIT: u32 = 1;",
				"src/model.rs":   "pub struct Config { pub n: u32 }\npub struct Marker;",
				caller: `fn build() { let _ = crate::model::Config { n: super::LIMIT }; }
fn marker() { let _ = crate::model::Marker; }
fn not_a_value() { let _ = crate::model::Config; }`,
				"src/loose.rs": "fn stray() { let _ = crate::model::Marker; }",
			}
			if tc.library != "" {
				files["src/lib.rs"] = tc.library
			}
			g, _, _ := extractRustFixture(t, files)
			New(g).ResolveAll()
			if tc.want {
				requireEdge(t, g, caller+"::build", "src/model.rs::Config", graph.EdgeInstantiates, "binary crate root")
				requireEdge(t, g, caller+"::build", "src/cli/mod.rs::LIMIT", graph.EdgeReferences, "binary parent module")
				requireEdge(t, g, caller+"::marker", "src/model.rs::Marker", graph.EdgeReferences, "unit struct value")
			} else {
				require.True(t, graph.IsUnresolvedTarget(storedOutEdge(t, g, caller+"::build", graph.EdgeInstantiates).To))
			}
			for from, name := range map[string]string{caller + "::not_a_value": "Config", "src/loose.rs::stray": "Marker"} {
				// A qualified name can also carry a callback placeholder. No
				// reference may bind; the actual value spelling must stay open.
				var unresolved []string
				for _, edge := range g.GetOutEdges(from) {
					if edge.Kind == graph.EdgeReferences {
						require.True(t, graph.IsUnresolvedTarget(edge.To), "%s incorrectly credited %s", from, edge.To)
						unresolved = append(unresolved, graph.UnresolvedName(edge.To))
					}
				}
				require.Contains(t, unresolved, "crate::model::"+name)
			}
		})
	}
}

func TestRustCargoValueProviderScope(t *testing.T) {
	const uses = `fn own() { let _ = app::Local {}; }
fn dev() { let _ = tools::Options {}; }`
	const lib, bin, test = "app/src/lib.rs", "app/src/main.rs", "app/tests/check.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		lib:                "pub struct Local {}\n" + uses,
		bin:                uses,
		test:               uses,
		"tools/src/lib.rs": "pub struct Options {}",
	})
	manifest := func(file, source string) {
		t.Helper()
		result, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
		require.NoError(t, err)
		addRustExtraction(g, result)
	}
	manifest("tools/Cargo.toml", "[package]\nname = \"tools\"\n")
	manifest("app/Cargo.toml", `[package]
name = "app"
[dev-dependencies]
tools = { path = "../tools" }`)
	r := New(g)
	r.ResolveFilesAndIncoming([]string{lib, bin, test})
	for _, file := range []string{bin, test} {
		requireEdge(t, g, file+"::own", lib+"::Local", graph.EdgeInstantiates, "package library")
	}
	requireEdge(t, g, test+"::dev", "tools/src/lib.rs::Options", graph.EdgeInstantiates, "dev-dependency")
	for _, from := range []string{lib + "::own", lib + "::dev", bin + "::dev"} {
		edge := storedOutEdge(t, g, from, graph.EdgeInstantiates)
		require.True(t, graph.IsUnresolvedTarget(edge.To), "%s incorrectly credited %s", from, edge.To)
	}

	// A previous page's miss must not hide a newly declared dependency.
	manifest("app/Cargo.toml", `[package]
name = "app"
[dependencies]
tools = { path = "../tools" }`)
	r.ResolveFilesAndIncoming([]string{lib})
	requireEdge(t, g, lib+"::dev", "tools/src/lib.rs::Options", graph.EdgeInstantiates, "changed dependency")
}

func TestRustCargoValueMixedGlobProviderEvidence(t *testing.T) {
	const lib = "a/app/src/lib.rs"
	const test = "a/app/tests/deep/check.rs"
	const other = "b/app/src/lib.rs"
	const uses = `use model::*;
use proptest::prelude::*;
fn build() { let _ = Config {}; }`
	g := &rustImportReadCounter{Store: graph.New(), readsByID: make(map[string]int)}
	for file, src := range map[string]string{
		lib: uses, test: uses, other: uses,
		"a/model/src/lib.rs": "pub struct Config {}",
		"b/model/src/lib.rs": "pub struct Config {}",
	} {
		result, err := languages.NewRustExtractor().Extract(file, []byte(src))
		require.NoError(t, err)
		for _, n := range result.Nodes {
			n.RepoPrefix = file[:1]
		}
		addRustExtraction(g, result)
	}
	manifest := func(file, src string) {
		t.Helper()
		result, err := languages.NewTOMLExtractor().Extract(file, []byte(src))
		require.NoError(t, err)
		for _, n := range result.Nodes {
			n.RepoPrefix = file[:1]
		}
		addRustExtraction(g, result)
	}
	const regular = "[package]\nname='app'\n[dependencies]\nmodel={path='../model'}"
	manifest("a/app/Cargo.toml", "[package]\nname='app'\n[dev-dependencies]\nmodel={path='../model'}")
	manifest("b/app/Cargo.toml", regular)
	for _, repo := range []string{"a", "b"} {
		manifest(repo+"/model/Cargo.toml", "[package]\nname='model'")
	}

	cr := NewCrossRepo(g)
	cr.buildReachableReposIndex()
	// Use small pages: page-local node caching alone would repeat both the
	// ancestor walk and the provider probes on the second page.
	for range 2 {
		for file, want := range map[string]string{lib: "", test: "a/model/src/lib.rs::Config", other: "b/model/src/lib.rs::Config"} {
			e := storedOutEdge(t, g, file+"::build", graph.EdgeInstantiates)
			got := cr.rustCrossRepoValue(e, graph.UnresolvedName(e.To))
			if want == "" {
				require.Nil(t, got, "dev-dependency leaked into the library")
			} else {
				require.NotNil(t, got, file)
				require.Equal(t, want, got.ID, file)
			}
		}
		cr.clearLookupCache()
	}
	cr.clearReachableReposIndex()
	for _, dir := range []string{"a/app/tests/deep", "a/app/src", "a/app", "a/model", "b/model"} {
		require.Equal(t, 1, g.readsByID[dir+"/Cargo.toml::[package]"], dir)
	}

	manifest("a/app/Cargo.toml", regular)
	cr.ResolveForFile("a", lib)
	requireEdge(t, g, lib+"::build", "a/model/src/lib.rs::Config", graph.EdgeInstantiates, "saved dependency")
}

func TestRustCargoValueCrossRepo(t *testing.T) {
	for _, tc := range []struct {
		name, project, library, want string
		blocked                      bool
	}{
		{"reachable library", "client", "", "b/src/lib.rs", false},
		{"custom library", "client", "custom/root.rs", "b/custom/api.rs", false},
		{"missing custom library", "client", "missing.rs", "", false},
		{"unrelated project", "unrelated", "", "", false},
		{"workspace boundary", "client", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			const definitions = `pub struct Config { pub n: u32 }
pub const LIMIT: u32 = 4;`
			for file, source := range map[string]string{
				"a/src/lib.rs": `extern crate b;
use b::{Config, LIMIT};
fn build() { let _ = Config { n: LIMIT }; }
mod helper {
    use b::*;
    use proptest::prelude::*;
    fn glob() { let _ = Config { n: 0 }; }
}
mod local { pub struct Config { pub n: u32 } }
mod mixed {
    use crate::local::*;
    use b::*;
    fn competing() { let _ = Config { n: 0 }; }
}`,
				"b/src/lib.rs":     definitions,
				"b/custom/root.rs": "mod api;\npub use api::{Config, LIMIT};",
				"b/custom/api.rs":  definitions,
			} {
				result, err := languages.NewRustExtractor().Extract(file, []byte(source))
				require.NoError(t, err)
				for _, n := range result.Nodes {
					n.RepoPrefix, n.ProjectID = file[:1], "client"
					if n.RepoPrefix == "b" {
						n.ProjectID = tc.project
					}
				}
				addRustExtraction(g, result)
			}
			cargo := "[package]\nname = \"b\"\n"
			if tc.library != "" {
				cargo += "[lib]\npath = \"" + tc.library + "\"\n"
			}
			manifest, err := languages.NewTOMLExtractor().Extract("b/Cargo.toml", []byte(cargo))
			require.NoError(t, err)
			for _, n := range manifest.Nodes {
				n.RepoPrefix, n.ProjectID = "b", tc.project
			}
			addRustExtraction(g, manifest)
			r, cr := New(g), NewCrossRepo(g)
			if tc.blocked {
				deny := func(string) []CrossWorkspaceDepRule { return nil }
				r.SetCrossWorkspaceDepLookup(deny)
				cr.SetCrossWorkspaceDepLookup(deny)
			}
			r.ResolveAll()
			cr.ResolveAll()
			glob := storedOutEdge(t, g, "a/src/lib.rs::glob", graph.EdgeInstantiates)
			competing := storedOutEdge(t, g, "a/src/lib.rs::competing", graph.EdgeInstantiates)
			if tc.want == "" {
				require.Equal(t, "Config", graph.UnresolvedName(glob.To))
				require.Equal(t, "a/src/lib.rs::Config", competing.To)
				require.False(t, competing.CrossRepo)
			} else {
				require.Equal(t, tc.want+"::Config", glob.To)
				require.True(t, glob.CrossRepo)
				require.Equal(t, "Config", graph.UnresolvedName(competing.To))
			}
			for kind, name := range map[graph.EdgeKind]string{graph.EdgeInstantiates: "Config", graph.EdgeReferences: "LIMIT"} {
				edge := storedOutEdge(t, g, "a/src/lib.rs::build", kind)
				if tc.want == "" {
					require.True(t, graph.IsUnresolvedTarget(edge.To), "false provider hit: %s", edge.To)
				} else {
					require.Equal(t, tc.want+"::"+name, edge.To)
					require.True(t, edge.CrossRepo)
				}
			}
		})
	}
}

// A path that ends in a value also uses the type in front of it. A module in
// front of it is not a type, and the value is not a type of the same name.
func TestRustValuePathKeepsItsType(t *testing.T) {
	const caller = "src/call.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		"src/lib.rs":    "pub mod kinds;\npub mod limits;\npub mod other;\npub mod call;\n",
		"src/kinds.rs":  "pub enum Kind { Alpha, Beta }\npub struct Config;\nimpl Config { pub const SIZE: u32 = 1; }\n",
		"src/limits.rs": "pub const MAX: u32 = 1;\n",
		"src/other.rs":  "#[allow(non_camel_case_types)]\npub struct limits;\npub struct MAX;\n",
		caller: `use crate::kinds::{Config, Kind};
fn take(_: Kind) {}
fn variant() { take(Kind::Alpha); }
fn associated() -> u32 { let size = Config::SIZE; size }
fn constant() -> u32 { let max = crate::limits::MAX; max }
`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for fn, want := range map[string][]string{
		"variant":    {"src/kinds.rs::Kind", "src/kinds.rs::Kind.Alpha"},
		"associated": {"src/kinds.rs::Config"},
		"constant":   {"src/limits.rs::MAX"},
	} {
		for _, to := range want {
			requireEdge(t, g, caller+"::"+fn, to, graph.EdgeReferences, fn)
		}
	}
	for _, edge := range g.GetOutEdges(caller + "::constant") {
		require.False(t, strings.HasPrefix(edge.To, "src/other.rs::"), "constant also leads to %s", edge.To)
	}
}
