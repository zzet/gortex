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

func TestRustCargoValueCrossRepo(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		blocked       bool
	}{
		{"reachable library", "client", false},
		{"unrelated project", "unrelated", false},
		{"workspace boundary", "client", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for file, source := range map[string]string{
				"a/src/lib.rs": `extern crate b;
use b::{Config, LIMIT};
fn build() { let _ = Config { n: LIMIT }; }`,
				"b/src/lib.rs": `pub struct Config { pub n: u32 }
pub const LIMIT: u32 = 4;`,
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
			manifest, err := languages.NewTOMLExtractor().Extract("b/Cargo.toml", []byte("[package]\nname = \"b\"\n"))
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
			for kind, name := range map[graph.EdgeKind]string{graph.EdgeInstantiates: "Config", graph.EdgeReferences: "LIMIT"} {
				edge := storedOutEdge(t, g, "a/src/lib.rs::build", kind)
				if tc.blocked || tc.project != "client" {
					require.True(t, graph.IsUnresolvedTarget(edge.To), "false project hit: %s", edge.To)
				} else {
					require.Equal(t, "b/src/lib.rs::"+name, edge.To)
					require.True(t, edge.CrossRepo)
				}
			}
		})
	}
}
