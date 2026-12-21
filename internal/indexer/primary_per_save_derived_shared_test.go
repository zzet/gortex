package indexer

import (
	"encoding/json"
	"fmt"
	"sort"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// indexWithRegistry is builderIndex through reg.
func indexWithRegistry(t testing.TB, store *store_sqlite.Store, dir string, reg *parser.Registry) {
	t.Helper()
	idx := New(store, reg, config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatalf("index %s: %v", dir, err)
	}
}

// goIndex is builderIndex for a fixture whose whole source inventory is Go.
func goIndex(t testing.TB, store *store_sqlite.Store, dir string) {
	t.Helper()
	indexWithRegistry(t, store, dir, builderGoRegistry())
}

// goTSRegistry is builderGoRegistry plus a fresh TypeScript extractor, for
// fixtures whose source inventory is Go and TypeScript.
func goTSRegistry() *parser.Registry {
	reg := builderGoRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	return reg
}

// builderWithRegistry is builderNewBuilder through reg.
func builderWithRegistry(store *store_sqlite.Store, reg *parser.Registry) *SparseGenerationBuilder {
	return &SparseGenerationBuilder{Store: store, Registry: reg, Config: config.Default().Index, Logger: zap.NewNop()}
}

func capabilityRows(t *testing.T, store *store_sqlite.Store) []string {
	t.Helper()
	var rows []string
	for _, kind := range []graph.EdgeKind{graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess} {
		for edge := range store.EdgesByKind(kind) {
			meta, _ := json.Marshal(edge.Meta)
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%d|%s|%s",
				edge.Kind, edge.From, edge.To, edge.FilePath, edge.Line, edge.Origin, meta))
		}
	}
	sort.Strings(rows)
	return rows
}

func diffRows(left, right []string) (onlyLeft, onlyRight []string) {
	seen := make(map[string]int, len(right))
	for _, row := range right {
		seen[row]++
	}
	for _, row := range left {
		if seen[row] > 0 {
			seen[row]--
			continue
		}
		onlyLeft = append(onlyLeft, row)
	}
	for row, n := range seen {
		for ; n > 0; n-- {
			onlyRight = append(onlyRight, row)
		}
	}
	sort.Strings(onlyRight)
	return onlyLeft, onlyRight
}
