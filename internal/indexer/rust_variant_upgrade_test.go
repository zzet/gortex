//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

type preVariantEvidence struct{ parser.Extractor }

func (e preVariantEvidence) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.Extractor.Extract(path, src)
	if err == nil {
		res.Edges = slices.DeleteFunc(res.Edges, func(edge *graph.Edge) bool { return strings.HasPrefix(edge.To, "unresolved::rust_variant::") })
		for _, n := range res.Nodes {
			delete(n.Meta, "cargo_library_name")
		}
	}
	return res, err
}

func writeRustVariantFixture(t *testing.T) (*config.ConfigManager, config.RepoEntry, *store_sqlite.Store) {
	t.Helper()
	root := t.TempDir()
	for name, contents := range map[string]string{
		"Cargo.toml":     "[package]\nname = \"demo-package\"\n[lib]\nname = \"demo\"\n",
		"src/lib.rs":     "pub enum Payload { Present { required: u8 } }\n",
		"tests/check.rs": "use demo::Payload;\n#[test]\nfn payload() {\n    let _value = Payload::Present { required: 1 };\n}\n",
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
	return cm, entry, store
}

func rustVariantPayloadLinked(store *store_sqlite.Store) bool {
	for _, edge := range store.GetOutEdges("fixture/tests/check.rs::payload") {
		if edge.Kind == graph.EdgeReferences && edge.To == "fixture/src/lib.rs::Payload.Present.required" {
			return true
		}
	}
	return false
}

// The root-manifest dependency pass writes its own Cargo.toml file node. A
// plain cold index must still carry the library name the resolver reads.
func TestRustVariantCargoColdIndex(t *testing.T) {
	cm, entry, store := writeRustVariantFixture(t)
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewTOMLExtractor())
	_, err := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop()).ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	require.Equal(t, "demo", store.GetNode("fixture/Cargo.toml").Meta["cargo_library_name"])
	require.True(t, rustVariantPayloadLinked(store))
}

func TestRustVariantAndCargoWarmUpgrade(t *testing.T) {
	cm, entry, store := writeRustVariantFixture(t)
	reg := parser.NewRegistry()
	rust, toml := languages.NewRustExtractor(), languages.NewTOMLExtractor()
	reg.Register(preVariantEvidence{rust})
	reg.Register(preVariantEvidence{toml})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err := seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	linked := func() bool { return rustVariantPayloadLinked(store) }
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
	require.Equal(t, 3, result.StaleFileCount, "unchanged Rust and Cargo.toml both need replacement payloads")
	require.Equal(t, "demo", store.GetNode("fixture/Cargo.toml").Meta["cargo_library_name"])
	if !linked() {
		for _, edge := range store.GetOutEdges("fixture/tests/check.rs::payload") {
			t.Logf("upgraded edge %s -> %s (%v)", edge.Kind, edge.To, edge.Meta)
		}
	}
	require.True(t, linked(), "the upgraded view uses the Cargo library binding")
}
