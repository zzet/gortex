//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

func indexRustMounts(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	return newRustMountIndexer(t, t.TempDir(), files).graph
}

func newRustMountIndexer(t *testing.T, dir string, files map[string]string) *Indexer {
	t.Helper()
	for file, body := range files {
		writeWorkspaceFile(t, dir, file, body)
	}
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewTOMLExtractor())
	g := graph.New()
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx
}

func TestRustPathMountNestedCallers(t *testing.T) {
	const fixture = "app/fixtures/release.rs"
	const method = "app/src/domain.rs::Book.decide"
	var input strings.Builder
	input.WriteString("use super::*;\n")
	var want []string
	for i := 0; i < 27; i++ {
		fmt.Fprintf(&input, "#[test]\nfn release_%d() { let b = Book::new(); b.decide(); }\n", i)
		want = append(want, fmt.Sprintf("%s::release_%d", fixture, i))
	}
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml": "[package]\nname = 'app-core'\nedition = '2021'\n",
		"app/src/lib.rs": `mod domain; pub use domain::Book;`,
		"app/src/domain.rs": `pub struct Book;
impl Book {
    pub fn new() -> Self { Self }
    pub fn decide(&self) {}
}`,
		"app/tests/profile.rs": `mod suite;`,
		"app/tests/suite/mod.rs": `use app_core::Book;
#[path = r#"../../fixtures/release.rs"#]
// A comment does not detach the attribute.
mod cases;`,
		fixture: input.String(),
		"app/tests/suite/cases.rs": `pub struct Book;
impl Book { pub fn decide(&self) {} }`,
	})
	var got []string
	for _, e := range g.GetInEdges(method) {
		if e.Kind == graph.EdgeCalls {
			got = append(got, e.From)
		}
	}
	require.ElementsMatch(t, want, got)
	for _, e := range g.GetInEdges("app/tests/suite/cases.rs::Book.decide") {
		require.NotEqual(t, fixture, e.FilePath, "the valid #[path] overrides the ordinary module file")
	}
}

// Modules that glob-import their parent, which re-exports them with globs, form
// circles. A search behind the globs has to end, and it still has to find what
// only one of the modules declares.
func TestRustPathMountGlobCircles(t *testing.T) {
	const fixture = "app/fixtures/cases.rs"
	files := map[string]string{
		"app/Cargo.toml":       "[package]\nname = 'app-core'\nedition = '2021'\n",
		"app/tests/profile.rs": "use app_core::*;\n#[path = \"../fixtures/cases.rs\"]\nmod cases;",
		fixture: `use super::*;
#[test]
fn finds() { step_39(); }
#[test]
fn misses() { step_99(); }`,
		// Only the exact search can tell this one from the library's.
		"other/src/lib.rs": "pub fn step_39() {}\npub fn step_99() {}",
	}
	var root strings.Builder
	for i := range 40 {
		fmt.Fprintf(&root, "mod m%d;\npub use m%d::*;\n", i, i)
		files[fmt.Sprintf("app/src/m%d.rs", i)] = fmt.Sprintf("use super::*;\npub fn step_%d() {}", i)
	}
	files["app/src/lib.rs"] = root.String()

	require.Equal(t, []string{"app/src/m39.rs::step_39"}, rustMountCallsInTime(t, files, fixture+"::finds"))
}

// rustMountCallsInTime returns the calls of one function after a new index that
// has to finish within a minute.
func rustMountCallsInTime(t *testing.T, files map[string]string, from string) []string {
	t.Helper()
	done := make(chan graph.Store, 1)
	go func() { done <- indexRustMounts(t, files) }()
	select {
	case g := <-done:
		var got []string
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeCalls {
				got = append(got, e.To)
			}
		}
		return got
	case <-time.After(time.Minute):
		t.Fatal("the search behind the globs doesn't end")
		return nil
	}
}

// The first name of a glob's path can be a library that is not indexed, or come
// from another glob.
func TestRustPathMountGlobTargets(t *testing.T) {
	const fixture = "app/fixtures/cases.rs"
	for _, tc := range []struct {
		name, lib, uses, call string
		more                  map[string]string
		want                  []string
	}{
		{
			name: "globs on other libraries",
			lib:  "use engine::prelude::*;\nuse protocol::*;\npub mod inner;",
			uses: "use app_core::inner::*;\nuse engine::prelude::*;\nuse protocol::*;\nuse shell::values::*;",
			more: map[string]string{"app/src/inner.rs": "use super::*;\nuse engine::prelude::*;\nuse protocol::*;\npub fn step() {}"},
			call: "step()", want: []string{"app/src/inner.rs::step"},
		},
		{
			name: "module from the parent's glob",
			lib:  "pub mod shapes;",
			uses: "use app_core::*;",
			more: map[string]string{"app/src/shapes.rs": "pub fn step() {}", fixture: "use super::*;\nuse shapes::*;\n"},
			call: "step()", want: []string{"app/src/shapes.rs::step"},
		},
		{
			name: "module behind a glob that needs another one first",
			lib:  "pub mod outer;",
			uses: "use app_core::*;",
			more: map[string]string{
				"app/src/outer.rs":        "pub mod shapes;",
				"app/src/outer/shapes.rs": "pub fn step() {}",
				fixture:                   "use shapes::*;\nuse outer::*;\nuse super::*;\n",
			},
			call: "step()", want: []string{"app/src/outer/shapes.rs::step"},
		},
		{
			name: "function beside a module of the same name",
			lib:  "pub mod one;\npub mod two;\npub mod three;",
			uses: "use app_core::one::*;\nuse app_core::two::*;",
			more: map[string]string{
				"app/src/one.rs":   "pub fn step() {}",
				"app/src/two.rs":   "pub use super::three as step;",
				"app/src/three.rs": "",
			},
			call: "step()", want: []string{"app/src/one.rs::step"},
		},
		{
			name: "enum",
			lib:  "pub enum Shape { Round }\nimpl Shape { pub fn step() {} }",
			uses: "use app_core::Shape::*;",
			call: "step()", want: []string{"app/src/lib.rs::Shape.step"},
		},
		{
			name: "item that is not public",
			lib:  "pub mod shapes;",
			uses: "use app_core::shapes::*;",
			more: map[string]string{"app/src/shapes.rs": "pub(crate) fn step() {}"},
			call: "step()",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"app/Cargo.toml":       "[package]\nname = 'app-core'\nedition = '2021'\n",
				"app/src/lib.rs":       tc.lib,
				"app/tests/profile.rs": tc.uses + "\n#[path = \"../fixtures/cases.rs\"]\nmod cases;",
				fixture:                "use super::*;\n",
				// Only the exact search can tell these from the library's.
				"other/src/lib.rs": "pub fn step() {}",
				"third/src/lib.rs": "pub fn step() {}",
			}
			maps.Copy(files, tc.more)
			files[fixture] += "#[test]\nfn runs() { " + tc.call + "; }\n"
			var got []string
			for _, to := range rustMountCallsInTime(t, files, fixture+"::runs") {
				if !graph.IsUnresolvedTarget(to) {
					got = append(got, to)
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Two modules glob-import each other, and both name a module that only one of
// them gets from a third one. The links must not depend on which is asked first.
func TestRustPathMountGlobCircleOrder(t *testing.T) {
	for _, order := range [][2]string{{"m1", "m2"}, {"m2", "m1"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			g := indexRustMounts(t, map[string]string{
				"app/Cargo.toml":          "[package]\nname = 'app-core'\nedition = '2021'\n",
				"app/src/lib.rs":          "pub mod m1;\npub mod m2;\npub mod outer;",
				"app/src/m1.rs":           "use super::m2::*;\npub use shapes::*;",
				"app/src/m2.rs":           "use super::m1::*;\npub use super::outer::*;\npub use shapes::*;",
				"app/src/outer.rs":        "pub mod shapes;",
				"app/src/outer/shapes.rs": "pub fn step() {}",
				"app/tests/profile.rs":    "#[path = \"../fixtures/a.rs\"]\nmod a;\n#[path = \"../fixtures/b.rs\"]\nmod b;",
				"app/fixtures/a.rs":       "use app_core::" + order[0] + "::*;\n#[test]\nfn runs() { step(); }",
				"app/fixtures/b.rs":       "use app_core::" + order[1] + "::*;\n#[test]\nfn runs() { step(); }",
				// Only the exact search can tell this one from the library's.
				"other/src/lib.rs": "pub fn step() {}",
			})
			var got []string
			for _, e := range g.GetInEdges("app/src/outer/shapes.rs::step") {
				if e.Kind == graph.EdgeCalls {
					got = append(got, e.From)
				}
			}
			require.ElementsMatch(t, []string{"app/fixtures/a.rs::runs", "app/fixtures/b.rs::runs"}, got)
		})
	}
}

func TestRustPathMountScopedSaves(t *testing.T) {
	const shared = "common/checks.rs"
	const scenario = shared + "::scenario"
	const one = "one/tests/profile.rs"
	const two = "two/checks/smoke.rs"
	const library = "pub struct Book; impl Book { pub fn decide(&self) {} }"
	const fixture = "use crate::Book;\npub fn scenario(book: &Book) { Book::decide(book); }"
	const mount = `#[path = "../../common/checks.rs"] mod checks;
#[test]
fn run() { checks::scenario(&Book); }`
	dir := t.TempDir()
	idx := newRustMountIndexer(t, dir, map[string]string{
		"one/Cargo.toml": "[package]\nname = 'one'\nedition = '2021'\n",
		"one/src/lib.rs": library,
		one:              "use one::Book;\n" + mount,
		"two/Cargo.toml": "[package]\nname = 'two'\nautotests = false\n[[test]]\nname = 'smoke'\npath = 'checks/smoke.rs'\n",
		"two/src/lib.rs": library,
		two:              "use two::Book;\n" + mount,
		shared:           fixture,
	})
	g := idx.graph
	save := func(file, body string) {
		t.Helper()
		writeWorkspaceFile(t, dir, file, body)
		require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
		resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{file}, false)
	}
	check := func(roots, owners []string) {
		t.Helper()
		var callers, calls, refs []string
		for _, e := range g.GetInEdges(scenario) {
			if e.Kind == graph.EdgeCalls {
				callers = append(callers, e.From)
			}
		}
		for _, e := range g.GetOutEdges(scenario) {
			if graph.IsUnresolvedTarget(e.To) {
				continue
			}
			switch e.Kind {
			case graph.EdgeCalls:
				calls = append(calls, strings.TrimSuffix(e.To, ".decide"))
			case graph.EdgeReferences:
				refs = append(refs, e.To)
			}
		}
		require.ElementsMatch(t, roots, callers)
		require.ElementsMatch(t, owners, calls)
		require.ElementsMatch(t, owners, refs)
	}
	both := []string{one + "::run", two + "::run"}
	owners := []string{"one/src/lib.rs::Book", "two/src/lib.rs::Book"}
	check(both, owners)
	save(shared, "\n"+fixture)
	check(both, owners)
	save(two, "use two::Book;\n\n"+mount)
	check(both, owners)
	save(two, "#[test] fn other() {}")
	check(both[:1], owners[:1])
	save(one, "#[test] fn other() {}")
	check(nil, nil)
	// The first #[path] may be added below an existing mod declaration.
	save(one, "use one::Book;\nmod suite;")
	save("one/tests/suite/mod.rs", "use crate::Book;\n"+strings.Replace(mount, "../../common", "../../../common", 1))
	nested := "one/tests/suite/mod.rs::run"
	check([]string{nested}, owners[:1])
	save(two, "use two::Book;\n"+mount)
	check([]string{nested, two + "::run"}, owners)
}

type rustMountReadTracker struct {
	graph.Store
	reads map[string]bool
}

func (g *rustMountReadTracker) GetFileNodes(file string) []*graph.Node {
	g.reads[file] = true
	return g.Store.GetFileNodes(file)
}

func (g *rustMountReadTracker) GetFileNodesByPaths(files []string) map[string][]*graph.Node {
	for _, file := range files {
		g.reads[file] = true
	}
	return g.Store.GetFileNodesByPaths(files)
}

func (g *rustMountReadTracker) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	for _, id := range ids {
		file, _, _ := strings.Cut(id, "::")
		g.reads[file] = true
	}
	return g.Store.GetOutEdgesByNodeIDs(ids)
}

func TestRustPathMountScopedPackages(t *testing.T) {
	dir := t.TempDir()
	const root = `#[path = "../common/mod.rs"] mod common;
#[test] fn run() { common::check(); }`
	idx := newRustMountIndexer(t, dir, map[string]string{
		"Cargo.toml":          "[package]\nname = 'outer'\n[workspace]\nmembers = ['inner']\n",
		"tests/profile.rs":    root,
		"common/mod.rs":       "pub fn check() { outer::verify(); }",
		"src/lib.rs":          "pub fn verify() {}",
		"inner/Cargo.toml":    "[package]\nname = 'inner'\n",
		"inner/tests/run.rs":  root,
		"inner/common/mod.rs": "pub fn check() { inner::verify(); }",
		"inner/src/lib.rs":    "pub fn verify() {}",
	})
	g := &rustMountReadTracker{Store: idx.graph, reads: make(map[string]bool)}
	const file = "inner/src/lib.rs"
	writeWorkspaceFile(t, dir, file, "pub fn verify() { let _ = 1; }")
	require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
	resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{file}, false)
	require.True(t, g.reads["inner/common/mod.rs"])
	require.NotContains(t, g.reads, "common/mod.rs")
	require.NotContains(t, g.reads, "tests/profile.rs")
	for _, pkg := range []string{"", "inner/"} {
		var got []string
		for _, e := range g.GetOutEdges(pkg + "common/mod.rs::check") {
			if e.Kind == graph.EdgeCalls {
				got = append(got, e.To)
			}
		}
		require.Equal(t, []string{pkg + "src/lib.rs::verify"}, got)
	}
}

func TestRustPathMountManifestOnly(t *testing.T) {
	dir := t.TempDir()
	const manifest = "app/Cargo.toml"
	const pkg = "[package]\nname = 'app'\nedition = '2021'\n"
	const disabled = pkg + "autotests = false\n"
	const test = "[[test]]\nname = 'smoke'\npath = 'checks/smoke.rs'\n"
	const root = `use app::Book;
#[path = "../../shared"] mod suite {
    #[path = "cases.rs"] mod checks;
    #[test] fn run() { checks::scenario(&crate::Book); }
}`
	const fixture = "use crate::Book;\npub fn scenario(book: &Book) { Book::decide(book); }"
	idx := newRustMountIndexer(t, dir, map[string]string{
		manifest:              pkg,
		"app/src/lib.rs":      "pub struct Book; impl Book { pub fn decide(&self) {} }",
		"app/tests/auto.rs":   root,
		"app/checks/smoke.rs": root,
		"shared/cases.rs":     fixture,
	})
	g := idx.graph
	save := func(file, body string) {
		t.Helper()
		writeWorkspaceFile(t, dir, file, body)
		require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
		resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{file}, false)
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, e := range g.GetOutEdges("shared/cases.rs::scenario") {
			if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
				require.Equal(t, "app/src/lib.rs::Book.decide", e.To)
				got = append(got, e.Meta["rust_test_targets"].(string))
			}
		}
		require.Equal(t, want, got)
	}
	check("app/tests/auto.rs")
	save("shared/cases.rs", "\n"+fixture)
	check("app/tests/auto.rs")
	save(manifest, disabled)
	check()
	save(manifest, disabled+test)
	check("app/checks/smoke.rs")
	save(manifest, disabled+strings.Replace(test, "checks/smoke.rs", "tests/auto.rs", 1))
	check("app/tests/auto.rs")
	save(manifest, disabled)
	check()
}

func TestRustPathMountSharedTargets(t *testing.T) {
	const shared = "common/scenarios.rs"
	const scenario = shared + "::scenario"
	const library = `pub struct Book;
impl Book { pub fn decide(&self) {} }`
	g := indexRustMounts(t, map[string]string{
		"Cargo.toml":     "[workspace]\nmembers = ['app', 'storage', 'other']\n",
		"app/Cargo.toml": "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs": library,
		"app/tests/profile/main.rs": `use app::Book;
#[path = "../../../common/scenarios.rs"] mod checks;
#[test]
fn app_check() { checks::scenario(&Book); }`,
		"app/tests/second.rs": `use app::Book;
#[path = "../../common/scenarios.rs"] mod again;
use again::scenario as verify;
#[test]
fn second_check() { verify(&Book); }`,
		"storage/Cargo.toml": `[package]
name = "storage"
edition = "2021"
autotests = false
[lib]
name = "backend"
path = "engine.rs"
[[test]]
name = "smoke"
path = "checks/smoke.rs"`,
		"storage/engine.rs": library,
		"storage/checks/smoke.rs": `use backend::Book;
#[path = "../../common/scenarios.rs"] mod shared;
#[test]
fn storage_check() { shared::scenario(&Book); }`,
		"other/Cargo.toml": "[package]\nname = 'other'\nautotests = false\n",
		"other/src/lib.rs": library,
		"other/tests/ignored.rs": `use other::Book;
#[path = "../../common/scenarios.rs"] mod shared;
#[test]
fn ignored() { shared::scenario(&Book); }`,
		shared: `use crate::Book;
pub fn scenario(book: &Book) {
    book.decide();
    Book::decide(book);
}`,
	})
	var callers []string
	for _, e := range g.GetInEdges(scenario) {
		if e.Kind == graph.EdgeCalls {
			callers = append(callers, e.From)
		}
	}
	require.ElementsMatch(t, []string{
		"app/tests/profile/main.rs::app_check", "app/tests/second.rs::second_check", "storage/checks/smoke.rs::storage_check",
	}, callers)
	assertTargets := func(want ...string) {
		t.Helper()
		var calls, refs []string
		for _, e := range g.GetOutEdges(scenario) {
			switch e.Kind {
			case graph.EdgeCalls:
				if !graph.IsUnresolvedTarget(e.To) {
					calls = append(calls, strings.TrimSuffix(e.To, ".decide"))
				}
			case graph.EdgeReferences:
				if !graph.IsUnresolvedTarget(e.To) {
					refs = append(refs, e.To)
				}
			}
		}
		require.ElementsMatch(t, append(append([]string{}, want...), want...), calls, "both call sites per reachable owner")
		require.ElementsMatch(t, want, refs, "the static access also references its owner")
	}
	assertTargets("app/src/lib.rs::Book", "storage/engine.rs::Book")
	g.EvictFile("storage/checks/smoke.rs")
	resolver.RunFrameworkSynthesizers(g)
	assertTargets("app/src/lib.rs::Book")
	g.EvictFile("app/tests/profile/main.rs")
	resolver.ResolveRustScopeCalls(g)
	assertTargets("app/src/lib.rs::Book")
	g.EvictFile("app/tests/second.rs")
	resolver.RunFrameworkSynthesizers(g)
	assertTargets()
}
