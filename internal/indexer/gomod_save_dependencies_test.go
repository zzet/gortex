//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A save of go.mod alone leaves the dependency entries and the imports of the
// files it did not touch as a whole index of the saved tree has them.
func TestSavedGoModKeepsItsDependencies(t *testing.T) {
	const (
		head   = "module example.com/app\n\ngo 1.22\n\nrequire (\n"
		kept   = "\texample.org/kept v1.0.0\n"
		parent = "\texample.org/parent v1.0.0\n"
	)
	for _, tc := range []struct{ name, before, after string }{
		{"version changed", kept + "\texample.org/other v1.0.0\n", kept + "\texample.org/other v1.1.0\n"},
		{"dependency removed", kept + parent, kept},
		{"dependency added", kept, kept + parent},
		{"nested module added", kept + parent, kept + parent + "\texample.org/parent/nested v1.0.0\n"},
		{"nested module removed", kept + parent + "\texample.org/parent/nested v1.0.0\n", kept + parent},
	} {
		for _, journal := range []bool{true, false} {
			name := tc.name + "/contracts inline"
			if journal {
				name = tc.name + "/contracts deferred"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				goMod := filepath.Join(root, "go.mod")
				writeFile(t, goMod, head+tc.before+")\n")
				writeFile(t, filepath.Join(root, "a.go"), "package app\n\nimport (\n\t\"fmt\"\n\n\t\"example.org/kept/sub\"\n)\n\nfunc A() { fmt.Println(sub.V()) }\n")
				writeFile(t, filepath.Join(root, "b.go"), "package app\n\nimport (\n\t\"example.org/parent\"\n\t\"example.org/parent/nested/deep\"\n)\n\nfunc B() { parent.V(); deep.V() }\n")

				mi, store := goModSaveIndexer(t, root, journal)
				before := goModDependencyRows(store)
				require.NotEmpty(t, before.entries)
				require.NotEmpty(t, before.imports)
				writeFile(t, goMod, head+tc.after+")\n")
				_, err := mi.IncrementalReindexRepo("repo", []string{goMod})
				require.NoError(t, err)

				_, fresh := goModSaveIndexer(t, root, journal)
				require.Equal(t, goModDependencyRows(fresh), goModDependencyRows(store))
			})
		}
	}
}

type goModRows struct{ entries, imports []string }

func goModDependencyRows(store graph.Store) goModRows {
	var entries []*graph.Node
	for _, node := range store.AllNodes() {
		if node.Kind == graph.KindContract {
			entries = append(entries, node)
		}
	}
	var imports []*graph.Edge
	for _, edge := range store.AllEdges() {
		if edge.Kind == graph.EdgeImports {
			imports = append(imports, edge)
		}
	}
	return goModRows{builderRenderNodes(entries), builderRenderEdges(imports)}
}

// goModSaveIndexer indexes root as the daemon does: with journal, contracts
// are analysed after the save instead of inside it.
func goModSaveIndexer(t *testing.T, root string, journal bool) (*MultiIndexer, graph.Store) {
	t.Helper()
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(t, err)
	_, store := newSQLiteIndexer(t)
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	if journal {
		mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	}
	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Empty(t, results["repo"].FailedFiles)
	return mi, store
}
