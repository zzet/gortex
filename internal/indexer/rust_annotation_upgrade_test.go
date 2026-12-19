//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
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

type preRustAnnotationRange struct{ parser.Extractor }

func (e preRustAnnotationRange) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.Extractor.Extract(path, src)
	if err == nil {
		for _, edge := range res.Edges {
			delete(edge.Meta, "annotation_end_line")
		}
	}
	return res, err
}

func TestRustAnnotationWarmUpgrade(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "lib.rs"), []byte(`#[derive(
    Debug,
)]
pub struct Model;
`), 0o644))
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	entry := config.RepoEntry{Path: root, Name: "fixture"}
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	rust := languages.NewRustExtractor()
	reg.Register(preRustAnnotationRange{rust})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	annotation := func() *graph.Edge {
		for _, edge := range store.GetOutEdges("fixture/lib.rs::Model") {
			if edge.Kind == graph.EdgeAnnotated {
				return edge
			}
		}
		return nil
	}
	require.NotNil(t, annotation())
	require.NotContains(t, annotation().Meta, "annotation_end_line")
	previous := seed.GetIndexer(entry.Name).FileMtimes()
	state, ok, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, ok)
	var versions map[string]int
	require.NoError(t, json.Unmarshal([]byte(state.ExtractorVersions), &versions))
	versions["rust"] = 2
	encoded, err := json.Marshal(versions)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))
	reg.Register(rust)
	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, previous)
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "the unchanged Rust file must be restaged")
	require.NotNil(t, annotation())
	require.EqualValues(t, 3, annotation().Meta["annotation_end_line"], "the new source range survives indexing")
}
