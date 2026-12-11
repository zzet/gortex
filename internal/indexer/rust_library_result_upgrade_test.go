package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type preLibraryResultEvidence struct{ parser.Extractor }

func (e preLibraryResultEvidence) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.Extractor.Extract(path, src)
	if err != nil {
		return nil, err
	}
	for _, edge := range res.Edges {
		if edge.Meta["via"] == "rust_library_result" {
			delete(edge.Meta, "via")
			delete(edge.Meta, "rust_library_owner")
			delete(edge.Meta, "rust_library_factory")
			delete(edge.Meta, "rust_library_method")
		}
	}
	for _, node := range res.Nodes {
		delete(node.Meta, "cargo_default_library_root")
	}
	return res, nil
}

func TestRustLibraryResultSQLite(t *testing.T) {
	for _, warm := range []bool{false, true} {
		name := "cold"
		if warm {
			name = "warm extractor upgrade"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			const cargo = "[package]\nname = 'demo'\n"
			for name, contents := range map[string]string{
				"Cargo.toml": cargo,
				"src/lib.rs": "mod service; pub use service::Service;",
				"src/service.rs": `pub struct Service;
impl Service {
    pub fn from_transport() -> Result<Self, ()> { Ok(Self) }
    pub fn prune(&self) {}
}`,
				"tests/exercise.rs": `use demo::Service;
#[test]
fn exercise() { let service = Service::from_transport().unwrap(); service.prune(); }`,
			} {
				file := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
				require.NoError(t, os.WriteFile(file, []byte(contents), 0o644))
			}
			cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
			require.NoError(t, err)
			entry := config.RepoEntry{Path: root, Name: "fixture"}
			cm.Global().ReplaceRepos([]config.RepoEntry{entry})
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			reg := parser.NewRegistry()
			rust, toml := languages.NewRustExtractor(), languages.NewTOMLExtractor()
			reg.Register(rust)
			reg.Register(toml)
			if warm {
				reg.Register(preLibraryResultEvidence{rust})
				reg.Register(preLibraryResultEvidence{toml})
			}
			idx := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
			_, err = idx.ReconcileRepoCtx(t.Context(), entry, nil)
			require.NoError(t, err)
			get := func() *graph.Edge {
				for _, edge := range store.GetOutEdges("fixture/tests/exercise.rs::exercise") {
					if edge.Kind == graph.EdgeCalls && edge.To == "fixture/src/service.rs::Service.prune" {
						return edge
					}
				}
				return nil
			}
			if warm {
				edge := get()
				require.NotNil(t, edge, "the generic method was already linked")
				require.NotEqual(t, "rust_library_result_receiver", edge.Meta["resolution"])
				previous := idx.GetIndexer(entry.Name).FileMtimes()
				state, ok, err := store.GetRepoIndexState(entry.Name)
				require.NoError(t, err)
				require.True(t, ok)
				var versions map[string]int
				require.NoError(t, json.Unmarshal([]byte(state.ExtractorVersions), &versions))
				versions["rust"], versions["toml"] = 11, 3
				encoded, err := json.Marshal(versions)
				require.NoError(t, err)
				state.ExtractorVersions = string(encoded)
				require.NoError(t, store.SetRepoIndexState(state))
				reg.Register(rust)
				reg.Register(toml)
				idx = NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
				result, err := idx.ReconcileRepoCtx(t.Context(), entry, previous)
				require.NoError(t, err)
				require.Equal(t, 4, result.StaleFileCount, "unchanged Cargo and Rust files require fresh extraction")
			}
			edge := get()
			require.NotNil(t, edge)
			require.Equal(t, "rust_library_result_receiver", edge.Meta["resolution"])
			require.Equal(t, true, store.GetNode("fixture/Cargo.toml").Meta["cargo_default_library_root"])

			previous := idx.GetIndexer(entry.Name).FileMtimes()
			manifest := filepath.Join(root, "Cargo.toml")
			require.NoError(t, os.WriteFile(manifest, []byte(cargo+"[lib]\npath = 'src/custom.rs'\n"), 0o644))
			mtime := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(manifest, mtime, mtime))
			// Reconciliation registers an untracked repo after a restart. Calling
			// it on the already-tracked indexer would short-circuit before the edit.
			idx = NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
			result, err := idx.ReconcileRepoCtx(t.Context(), entry, previous)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Empty(t, store.GetNode("fixture/Cargo.toml").Meta["cargo_default_library_root"])
			edge = get()
			require.NotNil(t, edge, "editing only the manifest must preserve the baseline unique method link")
			require.NotEqual(t, "rust_library_result_receiver", edge.Meta["resolution"])
		})
	}
}
