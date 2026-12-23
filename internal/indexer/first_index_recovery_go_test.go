//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestFirstIndexRecoveryGoConstantValidation(t *testing.T) {
	for _, mode := range []string{"complete", "manifest", "core_manifest", "missing", "mismatched"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := newFirstIndexStore(t)
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "app.go"), "package app\nconst Queue = \"queue\"\nconst Computed = 1+2; const Alias = Queue\nconst SameLine = 1; const Neighbor = 2\nconst Literal = 3; const (Enum = iota; Other)\ntype R struct{}\nfunc Name() string {return \"literal\"}\nfunc (*R) Kind() string {return `kind`}\n")
			if mode == "manifest" || mode == "core_manifest" {
				writeFile(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.24\n")
			}
			initial := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, initial.Close(context.Background())) })
			initial.BeginParallelBatch()
			if mode == "core_manifest" {
				initial.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
			}
			_, err := initial.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root})
			require.NoError(t, err)
			prior := store.LoadFileMtimes("repo")
			if mode == "missing" {
				require.NoError(t, store.DeleteConstantValuesByFiles("repo", []string{"repo/app.go"}))
			}
			if mode == "mismatched" {
				require.NoError(t, store.BulkSetConstantValues("repo", []graph.ConstantValueRow{{NodeID: "repo/app.go::Queue", FilePath: "repo/app.go", Value: "wrong"}}))
			}
			registry := parser.NewRegistry()
			counter := &diskBulkCountingExtractor{Extractor: languages.NewGoExtractor(), paths: make(map[string]int)}
			registry.Register(counter)
			mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			if mode == "core_manifest" {
				mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
			}
			result, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
			require.NoError(t, err)
			complete := mode == "complete" || mode == "manifest" || mode == "core_manifest"
			// Constant inputs the accepted source does not reproduce are not
			// resumed: the repository is re-tracked from source.
			require.Equal(t, !complete, result.FullRetrack)
			if complete {
				require.Empty(t, counter.paths, "AST-only validation must not invoke the language extractor")
			} else {
				require.NotEmpty(t, counter.paths, "the re-track must extract from source")
				values, err := graph.ConstantValuesByNodeIDsContext(t.Context(), store, []string{"repo/app.go::Queue"})
				require.NoError(t, err)
				require.Contains(t, values, "repo/app.go::Queue")
				require.NotEqual(t, "wrong", values["repo/app.go::Queue"])
			}
			_, found, stateErr := store.GetRepoIndexState("repo")
			require.NoError(t, stateErr)
			require.True(t, found)
			if mode == "manifest" || mode == "core_manifest" {
				current := store.LoadFileMtimes("repo")
				require.Contains(t, current, "go.mod")
				for path, stamp := range prior {
					require.Equal(t, stamp, current[path])
				}
			} else {
				require.Equal(t, prior, store.LoadFileMtimes("repo"))
			}
		})
	}
}
