//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// rustMountSaveParity drives saves through IndexFile alone — the real
// watcher flow, with no manual framework pass — and compares the affected
// callers' edges against a fresh index of the same final files.
type rustMountSaveParity struct {
	t     *testing.T
	dir   string
	idx   *Indexer
	files map[string]string
}

func newRustMountSaveParity(t *testing.T, files map[string]string) *rustMountSaveParity {
	t.Helper()
	own := make(map[string]string, len(files))
	for file, body := range files {
		own[file] = body
	}
	dir := t.TempDir()
	return &rustMountSaveParity{t: t, dir: dir, idx: newRustMountIndexer(t, dir, own), files: own}
}

func (s *rustMountSaveParity) save(file, body string) {
	s.t.Helper()
	writeWorkspaceFile(s.t, s.dir, file, body)
	s.files[file] = body
	require.NoError(s.t, s.idx.IndexFile(filepath.Join(s.dir, filepath.FromSlash(file))))
}

func rustMountParityEdges(g graph.Store, callers ...string) map[string][]string {
	out := make(map[string][]string, len(callers))
	for _, caller := range callers {
		var got []string
		for _, e := range g.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences {
				got = append(got, string(e.Kind)+"->"+e.To)
			}
		}
		slices.Sort(got)
		out[caller] = got
	}
	return out
}

func rustMountParityCalls(g graph.Store, caller string) []string {
	var got []string
	for _, e := range g.GetOutEdges(caller) {
		if e.Kind == graph.EdgeCalls {
			got = append(got, e.To)
		}
	}
	slices.Sort(got)
	return got
}

func (s *rustMountSaveParity) checkParity(callers ...string) {
	s.t.Helper()
	fresh := newRustMountIndexer(s.t, s.t.TempDir(), s.files).graph
	require.Equal(s.t, rustMountParityEdges(fresh, callers...), rustMountParityEdges(s.idx.graph, callers...))
}

const rustMountParityLib = "pub struct Conn; impl Conn { pub fn open() {} } pub fn dial() {}"
const rustMountParityManifest = "[package]\nname = 'app'\nedition = '2021'\n"
const rustMountParityFixture = "use app::{dial, Conn};\npub fn setup() { Conn::open(); dial(); }"

var rustMountParitySetupCalls = []string{"app/src/lib.rs::Conn.open", "app/src/lib.rs::dial"}

// A body-only or comment-only save of the shared fixture (or of a test
// root) must not drop the mount links a fresh index produces.
func TestRustMountSaveParityBodyAndCommentEdits(t *testing.T) {
	const fixture = "app/common/mod.rs"
	const setup = fixture + "::setup"
	const extra = fixture + "::extra"
	const pathMod = "#[path = \"../common/mod.rs\"] mod common;\n"
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml": rustMountParityManifest,
		"app/src/lib.rs": rustMountParityLib,
		fixture:          rustMountParityFixture,
		"app/tests/a.rs": pathMod + "#[test] fn run() { common::setup(); }",
		"app/tests/b.rs": pathMod + "#[test] fn run_b() { common::setup(); }",
	})
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))

	s.save(fixture, "// shared fixture\n"+rustMountParityFixture)
	s.checkParity(setup, "app/tests/a.rs::run", "app/tests/b.rs::run_b")
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))

	s.save(fixture, "use app::{dial, Conn};\npub fn setup() { let _n = 1; Conn::open(); dial(); }")
	s.checkParity(setup, "app/tests/a.rs::run", "app/tests/b.rs::run_b")
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup),
		"a body edit keeps both call sites on the library")

	s.save("app/tests/a.rs", pathMod+"#[test] fn run() { /* go */ common::setup(); }")
	s.checkParity(setup, "app/tests/a.rs::run")

	s.save(fixture, "use app::{dial, Conn};\npub fn setup() { Conn::open(); dial(); }\npub fn extra() { dial(); }")
	s.checkParity(setup, extra)
	require.Equal(t, []string{"app/src/lib.rs::dial"}, rustMountParityCalls(s.idx.graph, extra))
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))

	s.save(fixture, "use app::{dial, Conn};\npub fn setup() { Conn::open(); dial(); }\npub fn extra() { let _n = 2; dial(); }")
	s.checkParity(setup, extra)
	require.Equal(t, []string{"app/src/lib.rs::dial"}, rustMountParityCalls(s.idx.graph, extra))
}

// Save the fixture with a new function, then remove the #[path] mount: the
// fixture's calls follow the plain-`mod` sibling that still mounts it, in
// both directions (re-adding the mount restores the same targets).
func TestRustMountSaveParityPathRemovalKeepsRegularSibling(t *testing.T) {
	const fixture = "app/tests/common/mod.rs"
	const setup = fixture + "::setup"
	const extra = fixture + "::extra"
	const withPath = "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }"
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml": rustMountParityManifest,
		"app/src/lib.rs": rustMountParityLib,
		fixture:          rustMountParityFixture,
		"app/tests/a.rs": withPath,
		"app/tests/b.rs": "mod common;\n#[test] fn run_b() { common::setup(); }",
	})
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))
	s.checkParity(setup, "app/tests/a.rs::run", "app/tests/b.rs::run_b")

	// The fixture gains a function before the mount is removed.
	s.save(fixture, rustMountParityFixture+"\npub fn extra() { dial(); }")
	s.checkParity(setup, extra)
	require.Equal(t, []string{"app/src/lib.rs::dial"}, rustMountParityCalls(s.idx.graph, extra))

	// Remove the #[path] mount entirely; b.rs still mounts the fixture
	// with a plain mod, so neither setup nor extra may detach or keep a
	// stale a.rs contribution.
	s.save("app/tests/a.rs", "#[test] fn run() {}")
	s.checkParity(setup, extra, "app/tests/a.rs::run", "app/tests/b.rs::run_b")
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))
	require.Equal(t, []string{"app/src/lib.rs::dial"}, rustMountParityCalls(s.idx.graph, extra))
	require.NotContains(t, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"), setup)

	// A further body save of the fixture keeps the regular sibling's mount.
	s.save(fixture, "use app::{dial, Conn};\npub fn setup() { let _n = 3; Conn::open(); dial(); }\npub fn extra() { dial(); }")
	s.checkParity(setup, extra)
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))

	// Re-add the #[path] mount: same targets, no duplicated call sites.
	s.save("app/tests/a.rs", withPath)
	s.checkParity(setup, extra, "app/tests/a.rs::run")
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))
	require.Equal(t, []string{setup}, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"))

	// Remove both mounts: the fixture follows a fresh index exactly.
	s.save("app/tests/a.rs", "#[test] fn run() {}")
	s.save("app/tests/b.rs", "#[test] fn run_b() {}")
	s.checkParity(setup, extra, "app/tests/a.rs::run", "app/tests/b.rs::run_b")
	require.NotContains(t, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"), setup)
	require.NotContains(t, rustMountParityCalls(s.idx.graph, "app/tests/b.rs::run_b"), setup)
}

// Rewriting the #[path] literal retargets the mount: the old fixture keeps
// fresh-index edges, and the root must never keep calling into it.
func TestRustMountSaveParityPathChange(t *testing.T) {
	const fixture = "app/tests/common/mod.rs"
	const setup = fixture + "::setup"
	const other = "app/tests/other.rs"
	const shifted = other + "::shifted"
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml": rustMountParityManifest,
		"app/src/lib.rs": rustMountParityLib,
		fixture:          rustMountParityFixture,
		other:            "use app::dial;\npub fn shifted() { dial(); }",
		"app/tests/a.rs": "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }",
	})
	require.Equal(t, []string{setup}, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"))
	s.checkParity("app/tests/a.rs::run", setup)

	s.save("app/tests/a.rs", "#[path = \"other.rs\"] mod common;\n#[test] fn run() { common::shifted(); }")
	s.checkParity("app/tests/a.rs::run", shifted, setup)
	require.Equal(t, []string{shifted}, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"))
	require.Equal(t, []string{"app/src/lib.rs::dial"}, rustMountParityCalls(s.idx.graph, shifted))

	// Independent saves of both fixtures after the retarget.
	s.save(other, "// other\nuse app::dial;\npub fn shifted() { dial(); }")
	s.checkParity("app/tests/a.rs::run", shifted, setup)
	s.save(fixture, strings.Replace(rustMountParityFixture, "dial(); }", "let _n = 4; dial(); }", 1))
	s.checkParity("app/tests/a.rs::run", shifted, setup)
	require.Equal(t, []string{shifted}, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"))

	// And back: re-adding the original path restores the original call.
	s.save("app/tests/a.rs", "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }")
	s.checkParity("app/tests/a.rs::run", shifted, setup)
	require.Equal(t, []string{setup}, rustMountParityCalls(s.idx.graph, "app/tests/a.rs::run"))
	require.Equal(t, rustMountParitySetupCalls, rustMountParityCalls(s.idx.graph, setup))
}

// The same saves must hold through the MultiIndexer paths: the batch
// entry (IncrementalReindexRepo) and the per-repository single-file
// entry (the repo Indexer's IndexFile, which delegates to the owner).
func TestRustMountSaveParityMultiIndexer(t *testing.T) {
	const fixture = "tests/common/mod.rs"
	const setup = fixture + "::setup"
	const extra = fixture + "::extra"
	const withPath = "#[path = \"common/mod.rs\"] mod common;\n#[test] fn run() { common::setup(); }"
	wantSetup := []string{"src/lib.rs::Conn.open", "src/lib.rs::dial"}

	normID := func(id string) string {
		for _, seg := range []string{"src/", "tests/"} {
			if i := strings.Index(id, seg); i > 0 {
				return id[i:]
			}
		}
		return id
	}
	collect := func(g graph.Store) map[string][]string {
		wanted := map[string]bool{
			setup: true, extra: true,
			"tests/a.rs::run": true, "tests/b.rs::run_b": true,
		}
		out := make(map[string][]string)
		for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences} {
			for e := range g.EdgesByKind(kind) {
				if e == nil {
					continue
				}
				from := normID(e.From)
				if !wanted[from] {
					continue
				}
				out[from] = append(out[from], string(kind)+"->"+normID(e.To))
			}
		}
		for k := range out {
			slices.Sort(out[k])
		}
		return out
	}
	calls := func(g graph.Store, caller string) []string {
		var got []string
		for _, tagged := range collect(g)[caller] {
			if strings.HasPrefix(tagged, "calls->") {
				got = append(got, strings.TrimPrefix(tagged, "calls->"))
			}
		}
		return got
	}

	for _, entry := range []string{"batch", "file"} {
		t.Run(entry, func(t *testing.T) {
			files := map[string]string{
				"Cargo.toml": rustMountParityManifest,
				"src/lib.rs": rustMountParityLib,
				fixture:      rustMountParityFixture,
				"tests/a.rs": withPath,
				"tests/b.rs": "mod common;\n#[test] fn run_b() { common::setup(); }",
			}
			build := func(root string) *MultiIndexer {
				t.Helper()
				cm := newTestConfigManager(t)
				cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
				reg := parser.NewRegistry()
				reg.Register(languages.NewRustExtractor())
				reg.Register(languages.NewTOMLExtractor())
				mi := NewMultiIndexer(openTestSqlite(t), reg, search.NewNull(), cm, zap.NewNop())
				_, err := mi.IndexAll()
				require.NoError(t, err)
				mi.ResetBatch()
				return mi
			}
			root := t.TempDir()
			for rel, body := range files {
				writeWorkspaceFile(t, root, rel, body)
			}
			mi := build(root)
			save := func(rel, body string) {
				t.Helper()
				writeWorkspaceFile(t, root, rel, body)
				files[rel] = body
				abs := filepath.Join(root, filepath.FromSlash(rel))
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", []string{abs})
					require.NoError(t, err)
				} else {
					require.NoError(t, mi.GetIndexer("repo").IndexFile(abs))
				}
			}
			checkParity := func() {
				t.Helper()
				freshRoot := t.TempDir()
				for rel, body := range files {
					writeWorkspaceFile(t, freshRoot, rel, body)
				}
				require.Equal(t, collect(build(freshRoot).graph), collect(mi.graph))
			}

			require.Equal(t, wantSetup, calls(mi.graph, setup))
			checkParity()

			// Body-only fixture save, then a new function in the fixture.
			save(fixture, "use app::{dial, Conn};\npub fn setup() { let _n = 1; Conn::open(); dial(); }")
			checkParity()
			require.Equal(t, wantSetup, calls(mi.graph, setup))

			save(fixture, "use app::{dial, Conn};\npub fn setup() { Conn::open(); dial(); }\npub fn extra() { dial(); }")
			checkParity()
			require.Equal(t, []string{"src/lib.rs::dial"}, calls(mi.graph, extra))

			// Removing the #[path] keeps the plain-mod sibling's mount.
			save("tests/a.rs", "#[test] fn run() {}")
			checkParity()
			require.Equal(t, wantSetup, calls(mi.graph, setup))
			require.Equal(t, []string{"src/lib.rs::dial"}, calls(mi.graph, extra))
			require.NotContains(t, calls(mi.graph, "tests/a.rs::run"), setup)
		})
	}
}
