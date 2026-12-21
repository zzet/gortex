package indexer

import (
	"fmt"
	"sort"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func newContentSourceIndexer(t *testing.T, g graph.Store) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	return New(g, reg, cfg, zap.NewNop())
}

// graphShape renders a graph as two sorted, comparable projections. Node
// identity plus span plus file is what an equality check on "the same
// parse" needs; edge identity carries the resolver's binding.
func graphShape(g graph.Store) (nodes, edges []string) {
	for _, n := range g.AllNodes() {
		if n == nil {
			continue
		}
		nodes = append(nodes, fmt.Sprintf("%s|%s|%s|%s|%d-%d",
			n.ID, n.Kind, n.Language, n.FilePath, n.StartLine, n.EndLine))
	}
	for _, e := range g.AllEdges() {
		if e == nil {
			continue
		}
		edges = append(edges, fmt.Sprintf("%s|%s|%s|%s|%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	sort.Strings(nodes)
	sort.Strings(edges)
	return nodes, edges
}
