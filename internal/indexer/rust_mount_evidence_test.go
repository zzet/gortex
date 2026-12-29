//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

func mountEvidenceCalls(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var got []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
			got = append(got, e.To)
		}
	}
	return got
}

func mountEvidenceCallers(t *testing.T, g graph.Store, to string) []string {
	t.Helper()
	var got []string
	for _, e := range g.GetInEdges(to) {
		if e.Kind == graph.EdgeCalls {
			got = append(got, e.From)
		}
	}
	return got
}

func mountEvidenceTargets(t *testing.T, g graph.Store, from, to string) []string {
	t.Helper()
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.To == to {
			raw, _ := e.Meta["rust_test_targets"].(string)
			if raw == "" {
				return nil
			}
			return strings.Split(raw, "\x00")
		}
	}
	return nil
}

const mountEvidenceLib = "pub struct Book; impl Book { pub fn decide(&self) {} }\npub fn dial() {}"
const mountEvidenceSetup = "use app::dial;\npub fn setup() { dial(); }"

// The library context must exist for every root of a package, not only
// for roots visited after the first #[path] root in map order. Repeated
// fresh indexes must all report every root as a target owner; on the
// order-dependent code this fails unless the #[path] root happens to
// be iterated first in every run.
func TestRustMountEvidenceLibraryForAllRoots(t *testing.T) {
	roots := []string{"app/tests/far.rs"}
	files := map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/far.rs":        "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		file := "app/tests/" + name + ".rs"
		roots = append(roots, file)
		files[file] = "mod common;\n#[test] fn run() { common::setup(); }"
	}
	for i := range 6 {
		g := indexRustMounts(t, files)
		calls := mountEvidenceCalls(t, g, "app/tests/common/mod.rs::setup")
		require.Contains(t, calls, "app/src/lib.rs::dial", "iteration %d", i)
		require.ElementsMatch(t, roots,
			mountEvidenceTargets(t, g, "app/tests/common/mod.rs::setup", "app/src/lib.rs::dial"),
			"iteration %d", i)
	}
}

// A #[path] sibling anchors the fixture in a mounted root; calls from
// an inline module, from a function-local use, directly, and through
// an alias must all keep their (already correct) edge to the fixture.
func TestRustMountEvidenceInlineFunctionLocalDirectAliased(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/profile.rs": `#[path = "common/mod.rs"] mod common;
use common::setup as boot;
mod cases {
    use crate::common::setup;
    #[test] fn inline_run() { setup(); }
}
#[test] fn local_run() { use crate::common::setup; setup(); }
#[test] fn direct_run() { common::setup(); }
#[test] fn alias_run() { boot(); }`,
		"app/tests/other.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	const setup = "app/tests/common/mod.rs::setup"
	for _, caller := range []string{
		"app/tests/profile.rs::inline_run",
		"app/tests/profile.rs::local_run",
		"app/tests/profile.rs::direct_run",
		"app/tests/profile.rs::alias_run",
		"app/tests/other.rs::run",
	} {
		require.Contains(t, mountEvidenceCalls(t, g, caller), setup, caller)
	}
	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
}

// A module declared inside cfg_if! is invisible to the mount index;
// its call into a fixture mounted by a sibling root is unknown here,
// not proven absent, and must be kept.
func TestRustMountEvidenceCfgIfModuleKept(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/profile.rs": `cfg_if! {
    if #[cfg(test)] {
        #[path = "common/mod.rs"] mod common;
    }
}
#[test] fn run() { common::setup(); }`,
		"app/tests/other.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	const setup = "app/tests/common/mod.rs::setup"
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/profile.rs::run"), setup)
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/other.rs::run"), setup)
	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
}

// Two pub-use globs in the library: a name only one provides resolves
// through that glob. A name both provide is a genuine tie — the
// generic pass abstains (no prior link), and the mount pass must not
// guess one either. An explicit named re-export binding still wins.
func TestRustMountEvidenceCompetingPubUse(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml": "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs": "mod a; mod b; pub use a::*; pub use b::*; pub use a::eval as chosen_eval;",
		"app/src/a.rs":   "pub fn dial() {} pub fn eval() {}",
		"app/src/b.rs":   "pub fn ping() {} pub fn eval() {}",
		"app/tests/common/mod.rs": `use app::{dial, ping, eval, chosen_eval};
pub fn setup() { dial(); ping(); eval(); }
pub fn chosen() { chosen_eval(); }`,
		"app/tests/profile.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	// Sole-provider names resolve; the tied name stays unchosen.
	require.ElementsMatch(t, []string{"app/src/a.rs::dial", "app/src/b.rs::ping"},
		mountEvidenceCalls(t, g, "app/tests/common/mod.rs::setup"))
	// Explicit named binding over the same-name globs resolves.
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::chosen"),
		"app/src/a.rs::eval")
}

// A glob can import the module named by another glob. Neither an
// unresolved external prefix nor a cycle may hide a real sibling, and
// finding one provider must not suppress a second one.
func TestRustMountGlobPrefixesThroughParent(t *testing.T) {
	const caller = "app/tests/common/mod.rs::setup"
	const root = "app/tests/profile.rs"
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":           "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":           "pub fn unused() {}",
		"app/tests/tools/mod.rs":   "pub fn dial() {} pub fn tied() {}",
		"app/tests/helpers/mod.rs": "pub fn tied() {}",
		root: `mod tools; mod helpers;
#[path = "common/mod.rs"] mod common;
#[test] fn run() { common::setup(); }`,
		"app/tests/common/mod.rs": `use super::*;
use outside::*;
use tools::*;
use helpers::*;
pub fn setup() { dial(); tied(); }`,
	})
	require.Equal(t, []string{"app/tests/tools/mod.rs::dial"}, mountEvidenceCalls(t, g, caller))
	require.Equal(t, []string{root}, mountEvidenceTargets(t, g, caller, "app/tests/tools/mod.rs::dial"))
}

// Unknown must not lose an established edge: with a single glob the
// fixture's eval link is real; adding the competing glob afterwards
// makes lookup ambiguous, and the preexisting link is kept (not
// detached, not retargeted to the other glob's eval).
func TestRustMountEvidenceCompetingPubUseKeepsEstablishedEdge(t *testing.T) {
	dir := t.TempDir()
	const setup = "app/tests/common/mod.rs::setup"
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          "mod a; mod b; pub use a::*;",
		"app/src/a.rs":            "pub fn dial() {} pub fn eval() {}",
		"app/src/b.rs":            "pub fn ping() {} pub fn eval() {}",
		"app/tests/common/mod.rs": "use app::{dial, eval};\npub fn setup() { dial(); eval(); }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	g := idx.graph
	require.ElementsMatch(t, []string{"app/src/a.rs::dial", "app/src/a.rs::eval"},
		mountEvidenceCalls(t, g, setup))

	writeWorkspaceFile(t, dir, "app/src/lib.rs", "mod a; mod b; pub use a::*; pub use b::*;")
	require.NoError(t, idx.IndexFile(filepath.Join(dir, "app/src/lib.rs")))
	resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{"app/src/lib.rs"}, false)

	require.ElementsMatch(t, []string{"app/src/a.rs::dial", "app/src/a.rs::eval"},
		mountEvidenceCalls(t, g, setup))
}

// An impl block in a different file than the struct, and a trait impl
// on the concrete type, both provide the method the fixture calls.
func TestRustMountEvidenceSplitImplAndTraitMethod(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":   "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":   "mod types; mod domain; pub use types::Book;",
		"app/src/types.rs": "pub struct Book;",
		"app/src/domain.rs": `use super::Book;
impl Book { pub fn decide(&self) {} }
pub trait Judge { fn judge(&self); }
impl Judge for Book { fn judge(&self) {} }`,
		"app/tests/common/mod.rs": `use crate::Book;
pub fn scenario(b: &Book) { b.decide(); b.judge(); Book::decide(b); }`,
		"app/tests/profile.rs": "use app::Book;\n#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::scenario(&Book); }",
	})
	calls := mountEvidenceCalls(t, g, "app/tests/common/mod.rs::scenario")
	require.Contains(t, calls, "app/src/domain.rs::Book.decide")
	require.Contains(t, calls, "app/src/domain.rs::Book.judge")
}

// The library linked by an integration test is built without
// cfg(test): #[cfg(not(test))] modules exist there, #[cfg(test)]
// modules are proven absent there.
func TestRustMountEvidenceCfgNotTestLibrary(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          "#[cfg(not(test))] pub mod net;\n#[cfg(test)] pub mod hidden;",
		"app/src/net.rs":          "pub fn fast() {}",
		"app/src/hidden.rs":       "pub fn secret() {}",
		"app/tests/common/mod.rs": "use app::net::fast;\nuse app::hidden::secret;\npub fn setup() { fast(); secret(); }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	calls := mountEvidenceCalls(t, g, "app/tests/common/mod.rs::setup")
	require.Contains(t, calls, "app/src/net.rs::fast")
	require.NotContains(t, calls, "app/src/hidden.rs::secret")
}

// A src file compiled both into its library and into a test crate via
// #[path] keeps both crate:: resolutions.
func TestRustMountEvidenceSrcFileAlsoCompiledAsTest(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":       "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":       "mod lexer; mod parser; pub use parser::parse;",
		"app/src/lexer.rs":     "pub fn tokenize() {}",
		"app/src/parser.rs":    "pub fn parse() { crate::lexer::tokenize(); }",
		"app/tests/lexer.rs":   "pub fn tokenize() {}",
		"app/tests/profile.rs": "#[path = \"../src/parser.rs\"] mod parser;\nmod lexer;\n#[test] fn run() { parser::parse(); }",
	})
	calls := mountEvidenceCalls(t, g, "app/src/parser.rs::parse")
	require.Contains(t, calls, "app/src/lexer.rs::tokenize")
	require.Contains(t, calls, "app/tests/lexer.rs::tokenize")
}

// A #[path] inside a mounted file overrides the default module file;
// the decoy at the default location gets no edge.
func TestRustMountEvidenceNestedPathOverridesDefault(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":               "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":               mountEvidenceLib,
		"app/common/suite.rs":          "#[path = \"fixtures/cases.rs\"] pub mod checks;",
		"app/common/fixtures/cases.rs": "use app::Book;\npub fn scenario(b: &Book) { Book::decide(b); }",
		"app/common/checks.rs":         "pub fn scenario() { decoy(); }\nfn decoy() {}",
		"app/tests/profile.rs":         "use app::Book;\n#[path = \"../common/suite.rs\"] mod suite;\n#[test] fn run() { suite::checks::scenario(&Book); }",
	})
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/profile.rs::run"),
		"app/common/fixtures/cases.rs::scenario")
	require.Empty(t, mountEvidenceCallers(t, g, "app/common/checks.rs::scenario"))
	require.Contains(t, mountEvidenceCalls(t, g, "app/common/fixtures/cases.rs::scenario"),
		"app/src/lib.rs::Book.decide")
}

// Proven invisibility still detaches: a private library item called
// from a fixture cannot be reached through the library, while its
// public sibling resolves normally.
func TestRustMountEvidenceProvenInvisibility(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          "pub mod net { pub fn shown() {} fn hidden() {} }",
		"app/tests/common/mod.rs": "use app::net::{shown, hidden};\npub fn setup() { shown(); hidden(); }",
		"app/tests/profile.rs":    "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	calls := mountEvidenceCalls(t, g, "app/tests/common/mod.rs::setup")
	require.Contains(t, calls, "app/src/lib.rs::shown")
	require.NotContains(t, calls, "app/src/lib.rs::hidden")
}

// A function can have the name of the private module it is re-exported from.
// The call means the function.
func TestRustMountEvidenceFunctionNamedLikeItsModule(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          "pub mod time;",
		"app/src/time.rs":         "mod timeout;\npub use timeout::timeout;",
		"app/src/time/timeout.rs": "pub fn timeout() {}",
		"app/tests/profile.rs":    "use app::time::timeout;\n#[test] fn short() { timeout(); }\n#[test] fn long() { app::time::timeout(); }",
	})
	for _, caller := range []string{"short", "long"} {
		require.Equal(t, []string{"app/src/time/timeout.rs::timeout"}, mountEvidenceCalls(t, g, "app/tests/profile.rs::"+caller), caller)
	}
}

// Competing declarations of one module name are undecidable for the
// mount index: the generic edge (both decls name the same file, so
// the generic pass resolves it) is kept, not detached.
func TestRustMountEvidenceConflictingModuleDeclsKept(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":        "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":        mountEvidenceLib,
		"app/tests/common/a.rs": mountEvidenceSetup,
		"app/tests/profile.rs": `#[cfg(test)] #[path = "common/a.rs"] mod common;
#[cfg(not(test))] #[path = "common/a.rs"] mod common;
#[test] fn run() { common::setup(); }`,
	})
	calls := mountEvidenceCalls(t, g, "app/tests/profile.rs::run")
	require.Equal(t, []string{"app/tests/common/a.rs::setup"}, calls)
}

// A disabled autotests target is proven not to compile the shared
// fixture; after its only enabled sibling root is evicted, the
// mount-created library edge is stale and detaches.
func TestRustMountEvidenceDisabledTargetAndStaleMountEdge(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"Cargo.toml":             "[workspace]\nmembers = ['app', 'other']\n",
		"app/Cargo.toml":         "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":         mountEvidenceLib,
		"app/tests/run.rs":       "#[path = \"../../common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
		"other/Cargo.toml":       "[package]\nname = 'other'\nautotests = false\n",
		"other/src/lib.rs":       mountEvidenceLib,
		"other/tests/ignored.rs": "#[path = \"../../common/mod.rs\"] mod common;\n#[test] fn ignored() { common::setup(); }",
		"common/mod.rs":          "use app::dial;\npub fn setup() { dial(); }",
	})
	const setup = "common/mod.rs::setup"
	require.Equal(t, []string{"app/tests/run.rs::run"}, mountEvidenceCallers(t, g, setup))
	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")

	g.EvictFile("app/tests/run.rs")
	resolver.RunFrameworkSynthesizers(g)
	require.NotContains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
}

// Save parity for regular-only targets: after the last explicit
// #[path] root is saved without it, the shared fixture compiled into
// an ordinary sibling root (`mod common;`) keeps its library edge.
func TestRustMountEvidenceRegularOnlyTargetsAfterPathRemoval(t *testing.T) {
	dir := t.TempDir()
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/profile.rs":    "mod common;\n#[test] fn run() { common::setup(); }",
		"app/tests/far.rs":        "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	g := idx.graph
	const setup = "app/tests/common/mod.rs::setup"
	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
	require.ElementsMatch(t, []string{"app/tests/profile.rs", "app/tests/far.rs"},
		mountEvidenceTargets(t, g, setup, "app/src/lib.rs::dial"))

	writeWorkspaceFile(t, dir, "app/tests/far.rs", "#[test] fn other() {}")
	require.NoError(t, idx.IndexFile(filepath.Join(dir, "app/tests/far.rs")))
	resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{"app/tests/far.rs"}, false)

	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
	require.Equal(t, []string{"app/tests/profile.rs"},
		mountEvidenceTargets(t, g, setup, "app/src/lib.rs::dial"))
}

// A same-named decoy type's impl must not supply the real type's
// method: the impl file imports decoy::Book, not book::Book. The
// decoy itself resolves normally when it is the actual receiver type.
func TestRustMountEvidenceSameNameDecoyNotMethodOwner(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":   "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":   "mod book; mod decoy; mod impls; pub use book::Book; pub use decoy::Book as DecoyBook;",
		"app/src/book.rs":  "pub struct Book;",
		"app/src/decoy.rs": "pub struct Book;",
		"app/src/impls.rs": "use crate::decoy::Book;\nimpl Book { pub fn decide(&self) {} }",
		"app/tests/common/mod.rs": `use app::{Book, DecoyBook};
pub fn scenario(b: &Book) { b.decide(); }
pub fn present(b: &DecoyBook) { b.decide(); }`,
		"app/tests/profile.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() {}",
	})
	const decoyImpl = "app/src/impls.rs::Book.decide"
	require.NotContains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::scenario"), decoyImpl)
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/common/mod.rs::present"), decoyImpl)
}

// Scoped control: a body-only save of the shared fixture must not
// detach the inline-module caller's edge (unknown context, kept
// original), while the mounted sibling's library edge is preserved
// through the same scoped rerun.
func TestRustMountEvidenceScopedUnknownKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	const setupFile = "app/tests/common/mod.rs"
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/profile.rs": `#[path = "common/mod.rs"] mod common;
mod cases {
    use crate::common::setup;
    #[test] fn inline_run() { setup(); }
}`,
		"app/tests/other.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	g := idx.graph
	const setup = "app/tests/common/mod.rs::setup"
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/profile.rs::inline_run"), setup)

	writeWorkspaceFile(t, dir, setupFile, "\n"+mountEvidenceSetup)
	require.NoError(t, idx.IndexFile(filepath.Join(dir, setupFile)))
	resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{setupFile}, false)

	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/profile.rs::inline_run"), setup)
	require.Contains(t, mountEvidenceCalls(t, g, "app/tests/other.rs::run"), setup)
	require.Contains(t, mountEvidenceCalls(t, g, setup), "app/src/lib.rs::dial")
	require.ElementsMatch(t, []string{"app/tests/other.rs", "app/tests/profile.rs"},
		mountEvidenceTargets(t, g, setup, "app/src/lib.rs::dial"))
}

// Retarget assert: a fixture function added by body edit adopts
// autonomously (same target), and after the #[path] retargets away
// its original generic resolution (origin/confidence/rust_resolution)
// is intact with mount markers gone — restoration is unstamping only.
func TestRustMountEvidenceRetargetRestoresAutonomousExtra(t *testing.T) {
	dir := t.TempDir()
	const fixture = "app/tests/common/mod.rs"
	const setup = fixture + "::setup"
	const extra = fixture + "::extra"
	const dial = "app/src/lib.rs::dial"
	idx := newRustMountIndexer(t, dir, map[string]string{
		"app/Cargo.toml":          "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":          mountEvidenceLib,
		"app/tests/common/mod.rs": mountEvidenceSetup,
		"app/tests/other.rs":      "use app::dial;\npub fn shifted() { dial(); }",
		"app/tests/a.rs":          "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	g := idx.graph
	save := func(file, body string) {
		t.Helper()
		writeWorkspaceFile(t, dir, file, body)
		require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
		resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{file}, false)
	}
	edgeTo := func(from string) *graph.Edge {
		t.Helper()
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeCalls && e.To == dial {
				return e
			}
		}
		return nil
	}

	setupEdge := edgeTo(setup)
	require.NotNil(t, setupEdge)
	origOrigin, origConfidence := setupEdge.Origin, setupEdge.Confidence
	origResolution := setupEdge.Meta["rust_resolution"]

	// Body edit adds extra(); adoption must keep generic resolution.
	save(fixture, mountEvidenceSetup+"\npub fn extra() { dial(); }")
	extraEdge := edgeTo(extra)
	require.NotNil(t, extraEdge)
	require.Equal(t, dial, extraEdge.Meta["rust_mount_autonomous"])
	extraOrigin, extraConfidence := extraEdge.Origin, extraEdge.Confidence
	extraResolution := extraEdge.Meta["rust_resolution"]

	// Retarget the mount away: both fixture edges stay resolved to
	// dial with their original resolution and no mount markers.
	save("app/tests/a.rs", "#[path = \"other.rs\"] mod common;\n#[test] fn run() { common::shifted(); }")
	require.Equal(t, []string{"app/tests/other.rs::shifted"}, mountEvidenceCalls(t, g, "app/tests/a.rs::run"))
	for _, tc := range []struct {
		from       string
		origin     string
		confidence float64
		resolution any
	}{
		{setup, origOrigin, origConfidence, origResolution},
		{extra, extraOrigin, extraConfidence, extraResolution},
	} {
		e := edgeTo(tc.from)
		require.NotNil(t, e, tc.from)
		require.Equal(t, tc.origin, e.Origin, tc.from)
		require.Equal(t, tc.confidence, e.Confidence, tc.from)
		require.Equal(t, tc.resolution, e.Meta["rust_resolution"], tc.from)
		require.NotContains(t, e.Meta, "via", tc.from)
		require.NotContains(t, e.Meta, "rust_mount_autonomous", tc.from)
		require.NotContains(t, e.Meta, "rust_test_targets", tc.from)
	}
}
