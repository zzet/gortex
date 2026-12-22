//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type preArcAssertionEvidence struct{ parser.Extractor }

func (e preArcAssertionEvidence) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.Extractor.Extract(path, src)
	if err == nil {
		res.Edges = slices.DeleteFunc(res.Edges, func(edge *graph.Edge) bool { return edge.Meta["via"] == "rust_assert_arc" })
		for _, node := range res.Nodes {
			delete(node.Meta, "cargo_library_name")
		}
	}
	return res, err
}

func TestRustCallScopeWarmUpgrade(t *testing.T) {
	root := t.TempDir()
	const src = `use std::sync::Arc;
struct Ledger;
impl Ledger { fn new() -> Self { Self } }
fn publish() { Arc::new(1); }
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "lib.rs"), []byte(src), 0o644))
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	entry := config.RepoEntry{Path: root, Name: "fixture"}
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	call := func() *graph.Edge {
		t.Helper()
		for _, edge := range store.GetOutEdges("fixture/lib.rs::publish") {
			if edge.Kind == graph.EdgeCalls && edge.Meta["rust_path"] == "Arc::new" {
				return edge
			}
		}
		t.Fatal("missing Arc::new call")
		return nil
	}

	// Recreate the previous resolver's persisted binding without changing the source.
	edge := call()
	oldTo := edge.To
	edge.To = "fixture/lib.rs::Ledger.new"
	require.NotNil(t, store.GetNode(edge.To))
	store.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: oldTo}})
	require.Equal(t, edge.To, call().To)
	state, ok, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, ok)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"rust": 13})
	require.NoError(t, store.SetRepoIndexState(state))

	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = restarted.ReconcileRepoCtx(t.Context(), entry, seed.GetIndexer(entry.Name).FileMtimes())
	require.NoError(t, err)
	require.True(t, graph.IsUnresolvedTarget(call().To), "unchanged files must shed the old name-only binding")
}

func TestRustArcAssertionWarmUpgrade(t *testing.T) {
	root := t.TempDir()
	for name, contents := range map[string]string{
		"Cargo.toml": "[package]\nname = \"demo\"\n",
		"src/lib.rs": `pub struct Signal;
impl Signal {
    pub fn new() -> Self { Self }
    pub fn is_pending(&self) -> bool { true }
}
`,
		"tests/check.rs": `use demo::Signal;
use std::sync::Arc;
#[test]
fn pending() {
    let signal = Arc::new(Signal::new());
    assert!(signal.is_pending());
}
`,
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	entry := config.RepoEntry{Path: root, Name: "fixture"}
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	rust := languages.NewRustExtractor()
	reg.Register(preArcAssertionEvidence{rust})
	toml := languages.NewTOMLExtractor()
	reg.Register(preArcAssertionEvidence{toml})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	linked := func() bool {
		for _, edge := range store.GetOutEdges("fixture/tests/check.rs::pending") {
			if edge.Kind == graph.EdgeCalls && edge.To == "fixture/src/lib.rs::Signal.is_pending" {
				return true
			}
		}
		return false
	}
	require.False(t, linked())
	previous := seed.GetIndexer(entry.Name).FileMtimes()
	state, ok, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, ok)
	var versions map[string]int
	require.NoError(t, json.Unmarshal([]byte(state.ExtractorVersions), &versions))
	versions["rust"], versions["toml"] = 3, 2
	encoded, err := json.Marshal(versions)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))
	reg.Register(rust)
	reg.Register(toml)
	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, previous)
	require.NoError(t, err)
	require.Equal(t, 3, result.StaleFileCount, "unchanged Rust gets new selector evidence and Cargo gets its library identity")
	require.Equal(t, "demo", store.GetNode("fixture/Cargo.toml").Meta["cargo_library_name"])
	if !linked() {
		for _, id := range []string{"fixture/tests/check.rs", "fixture/tests/check.rs::pending", "fixture/src/lib.rs::Signal", "fixture/src/lib.rs::Signal.new", "fixture/Cargo.toml"} {
			if node := store.GetNode(id); node != nil {
				t.Logf("node %s %s %v", id, node.Kind, node.Meta)
			}
			for _, edge := range store.GetOutEdges(id) {
				t.Logf("edge %s %s -> %s %v", id, edge.Kind, edge.To, edge.Meta)
			}
		}
	}
	require.True(t, linked(), "the upgraded view links the existing assertion")
}
