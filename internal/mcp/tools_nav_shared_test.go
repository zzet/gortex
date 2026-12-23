package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// setupNavServer indexes a Go source with a deeper call graph and a type
// carrying several methods, so the nav tool's into / up / sibling moves
// have real candidates to choose between.
func setupNavServer(t *testing.T) (*Server, graph.Store) {
	t.Helper()
	dir := t.TempDir()
	src := `package svc

type Service struct {
	name string
}

func (s *Service) Start() {
	s.boot()
	s.warm()
}

func (s *Service) Stop() {}

func (s *Service) boot() {}

func (s *Service) warm() {}

func run() {
	svc := &Service{}
	svc.Start()
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "svc.go"), []byte(src), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()
	return srv, g
}

// navFindMethod returns the graph ID of a method named `name`.
func navFindMethod(t *testing.T, g graph.Store, name string) string {
	t.Helper()
	for _, n := range g.AllNodes() {
		if n.Name == name && (n.Kind == graph.KindMethod || n.Kind == graph.KindFunction) {
			return n.ID
		}
	}
	t.Fatalf("no method/function named %q in the test graph", name)
	return ""
}

func navCursorCurrent(payload map[string]any) string {
	cursor, _ := payload["cursor"].(map[string]any)
	if cursor == nil {
		return ""
	}
	s, _ := cursor["current"].(string)
	return s
}
