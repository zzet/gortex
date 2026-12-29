package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

type rustImportReadCounter struct {
	graph.Store
	pointReads int
	readsByID  map[string]int
}

func (s *rustImportReadCounter) GetNode(id string) *graph.Node {
	s.pointReads++
	if s.readsByID != nil {
		s.readsByID[id]++
	}
	return s.Store.GetNode(id)
}

func TestRustAliasImportReadsScaleWithCrateRoots(t *testing.T) {
	g := &rustImportReadCounter{Store: graph.New()}
	const caller = "a/src/lib.rs"
	for _, file := range []string{caller, "b/src/lib.rs", "b/src/codec.rs", "c/src/lib.rs"} {
		repo, _, _ := strings.Cut(file, "/")
		g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: repo, Language: "rust"})
	}
	addManifest := func(repo, library string) {
		id := repo + "/Cargo.toml"
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFile, FilePath: id, RepoPrefix: repo,
			Meta: map[string]any{"cargo_library_name": library}})
	}
	addManifest("b", "provider")
	targets := []string{"b/src/lib.rs", "b/src/codec.rs", "c/src/lib.rs"}
	for i := range resolvePendingPageRows + len(targets) {
		g.AddEdge(&graph.Edge{From: caller, To: targets[i%len(targets)], Kind: graph.EdgeImports,
			FilePath: caller, Line: i + 1, CrossRepo: true, Meta: map[string]any{"rust_source_use_path": "provider::parse"}})
	}
	idx := newRustTypeAliasIndex(g)
	require.True(t, idx.foreign[rustAliasKey{file: caller, name: "provider"}])
	require.Contains(t, idx.rootUses, rustAliasKey{repo: "a", file: caller, name: "parse"})
	require.LessOrEqual(t, g.pointReads, 2, "one manifest lookup per root, including misses across pages")

	addManifest("c", "added")
	require.True(t, newRustTypeAliasIndex(g).foreign[rustAliasKey{file: caller, name: "added"}], "a miss must not outlive the pass")
}

// Keep the real extractor's use trees and the resolver's import pass. The
// extern crate declarations reach the manifests; neither a use of another
// symbol nor a coincidentally named repository proves a particular callee.
func rustWorkspaceGraph(t *testing.T, g graph.Store, caller string) {
	t.Helper()
	for repo, library := range map[string]string{"b": "b", "c": "c", "unreachable": "b"} {
		manifest, err := languages.NewTOMLExtractor().Extract(repo+"/Cargo.toml", []byte("[package]\nname = \""+library+"\"\n"))
		require.NoError(t, err)
		for _, n := range manifest.Nodes {
			n.RepoPrefix = repo
		}
		addRustExtraction(g, manifest)
	}
	for file, source := range map[string]string{
		"a/src/lib.rs": caller,
		"a/src/other.rs": `pub fn parse() {}
struct Book;
impl Book { fn control(&self) {} }`,
		"b/src/lib.rs": `pub fn parse() {}
pub struct Parser;
impl Parser {
    pub fn new() -> Self { Self }
    pub fn inspect(&self) {}
}
pub struct Ledger;
impl Ledger { pub fn new() -> Self { Self } }
fn hidden() {}
pub fn unrelated() {}
pub mod codec;`,
		"b/src/codec.rs":         `pub fn parse() {}`,
		"c/src/lib.rs":           `pub fn parse() {}`,
		"unreachable/src/lib.rs": `pub fn parse() {}`,
	} {
		result, err := languages.NewRustExtractor().Extract(file, []byte(source))
		require.NoError(t, err)
		repo, _, _ := strings.Cut(file, "/")
		for _, n := range result.Nodes {
			n.RepoPrefix = repo
		}
		addRustExtraction(g, result)
	}
}

func TestRustCrossRepoCallsRequireMatchingImportAndOwner(t *testing.T) {
	const caller = "a/src/lib.rs"
	const source = `extern crate b;
extern crate c;
use b::parse;
use b::{parse as decode, Parser};
use std::sync::Arc;
mod left { mod tests {} }
mod right {
    pub mod tests { pub fn new() {} }
    pub mod helpers {}
}
fn mixed() { crate::right::tests::new(); b::Parser::new(); b::Ledger::new(); }
fn bare() { parse(); }
fn qualified() { b::parse(); }
fn alias() { decode(); }
fn nested() { b::codec::parse(); }
fn other() { c::parse(); }
fn factory() { Parser::new(); }
fn inspect(value: &Parser) { value.inspect(); }
fn opaque(value: &Opaque) { value.inspect(); }
fn publish() { Arc::new(1); }
fn wrong_owner() { b::Unknown::new(); }
fn private_item() { b::hidden(); }
fn not_imported() { unrelated(); }
fn local_value(parse: impl FnOnce()) { parse(); }
fn fixture() { control(); }`
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"full", "incremental"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				var g graph.Store
				if backend == "sqlite" {
					g = openIdentitySQLite(t)
				} else {
					g = graph.New()
				}
				rustWorkspaceGraph(t, g, source)
				r, cr := New(g), NewCrossRepo(g)
				if mode == "full" {
					r.ResolveAll()
					cr.ResolveAll()
				} else {
					r.ResolveFilesAndIncoming([]string{caller})
					cr.ResolveFilesAndIncoming([]string{caller})
				}
				ResolveRustScopeCalls(g)
				// The same-line calls must remain distinct and only the imported
				// paths may leave the caller's repository.
				type call struct {
					path, target string
					crossRepo    bool
				}
				var mixed []call
				for _, e := range g.GetOutEdges(caller + "::mixed") {
					if e.Kind == graph.EdgeCalls {
						path, _ := e.Meta["rust_path"].(string)
						mixed = append(mixed, call{path, e.To, e.CrossRepo})
					}
				}
				require.ElementsMatch(t, []call{
					{"crate::right::tests::new", caller + "::new", false},
					{"b::Parser::new", "b/src/lib.rs::Parser.new", true},
					{"b::Ledger::new", "b/src/lib.rs::Ledger.new", true},
				}, mixed)

				for fn, want := range map[string]string{
					"bare":      "b/src/lib.rs::parse",
					"qualified": "b/src/lib.rs::parse",
					"alias":     "b/src/lib.rs::parse",
					"nested":    "b/src/codec.rs::parse",
					"other":     "c/src/lib.rs::parse",
					"factory":   "b/src/lib.rs::Parser.new",
					"inspect":   "b/src/lib.rs::Parser.inspect",
				} {
					e := storedOutEdge(t, g, caller+"::"+fn, graph.EdgeCalls)
					require.Equal(t, want, e.To, fn)
					require.True(t, e.CrossRepo, fn)
				}
				for _, fn := range []string{"publish", "wrong_owner", "private_item", "not_imported", "local_value", "fixture", "opaque"} {
					e := storedOutEdge(t, g, caller+"::"+fn, graph.EdgeCalls)
					require.True(t, graph.IsUnresolvedTarget(e.To), "%s incorrectly bound to %s", fn, e.To)
					require.False(t, e.CrossRepo, fn)
				}
			})
		}
	}
}

func TestRustCrossRepoCallsRefuseAmbiguousOrBlockedProviders(t *testing.T) {
	for _, tc := range []struct {
		name, imports, call string
		block               bool
	}{
		{"ambiguous use", "extern crate b; extern crate c; use b::parse; use c::parse;", "parse()", false},
		{"two reachable libraries named b", "extern crate b; extern crate unreachable;", "b::parse()", false},
		{"workspace boundary", "extern crate b;", "b::parse()", true},
		{"unreachable provider", "extern crate c; use b::parse;", "parse()", false},
		{"absent extern crate", "extern crate missing;", "missing::parse()", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			rustWorkspaceGraph(t, g, tc.imports+"\nfn run() { "+tc.call+"; }")
			r, cr := New(g), NewCrossRepo(g)
			if tc.block {
				deny := func(string) []CrossWorkspaceDepRule { return nil }
				r.SetCrossWorkspaceDepLookup(deny)
				cr.SetCrossWorkspaceDepLookup(deny)
			}
			r.ResolveAll()
			cr.ResolveAll()
			ResolveRustScopeCalls(g)
			e := storedOutEdge(t, g, "a/src/lib.rs::run", graph.EdgeCalls)
			require.True(t, graph.IsUnresolvedTarget(e.To), "unexpected target: %s", e.To)
		})
	}
}
