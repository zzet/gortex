package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func coldOrchestrationRegistry() *parser.Registry {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	return reg
}

func coldOrchestrationRepos(t *testing.T, count int) []config.RepoEntry {
	t.Helper()
	base := t.TempDir()
	repos := make([]config.RepoEntry, 0, count)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("cold-%02d", i)
		root := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(root, 0o755))
		source := fmt.Sprintf("package p\nfunc F%d() int { return %d }\n", i, i)
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte(source), 0o644))
		repos = append(repos, config.RepoEntry{Name: name, Path: root})
	}
	return repos
}

func newColdOrchestrationMulti(store graph.Store, logger *zap.Logger) *MultiIndexer {
	return NewMultiIndexer(store, coldOrchestrationRegistry(), search.NewNull(), nil, logger)
}
