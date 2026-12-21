package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func exactNameAnchorServer(t *testing.T, nodes ...*graph.Node) *Server {
	t.Helper()
	g := graph.New()
	for _, node := range nodes {
		g.AddNode(node)
	}
	return &Server{graph: g}
}

func forEachExactNameAnchorStore(t *testing.T, test func(*testing.T, graph.Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		test(t, graph.New())
	})
	t.Run("sqlite", func(t *testing.T) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		test(t, store)
	})
}

type exactNameAnchorCountingReader struct {
	graph.Reader
	nameLookups    []string
	fileLookups    []string
	fileLimits     []int
	fileScopes     []graph.LocalizationNodeScope
	fileProjection func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error)
}

func (reader *exactNameAnchorCountingReader) FindNodesByName(string) []*graph.Node {
	panic("localization must not use the legacy unbounded exact-name reader")
}

func (reader *exactNameAnchorCountingReader) FindNodesByNameBounded(
	ctx context.Context,
	name string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	reader.nameLookups = append(reader.nameLookups, name)
	bounded, ok := reader.Reader.(graph.BoundedExactNameReader)
	if !ok {
		return graph.BoundedNodeProjection{}, graph.ErrBoundedLocalizationUnavailable
	}
	return bounded.FindNodesByNameBounded(ctx, name, scope, limit)
}

func (*exactNameAnchorCountingReader) GetFileNodes(string) []*graph.Node {
	panic("ranked-file localization must not use full-row GetFileNodes")
}

func (reader *exactNameAnchorCountingReader) FindFileNodesBounded(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	reader.fileLookups = append(reader.fileLookups, path)
	reader.fileLimits = append(reader.fileLimits, limit)
	reader.fileScopes = append(reader.fileScopes, scope)
	if reader.fileProjection != nil {
		return reader.fileProjection(ctx, path, scope, limit)
	}
	bounded, ok := reader.Reader.(graph.BoundedFileNodeReader)
	if !ok {
		return graph.BoundedNodeProjection{}, graph.ErrBoundedLocalizationUnavailable
	}
	return bounded.FindFileNodesBounded(ctx, path, scope, limit)
}

func (*exactNameAnchorCountingReader) FindNodesByNameContaining(string, int) []*graph.Node {
	panic("case-folded exact-name recovery must not scan names")
}

func (*exactNameAnchorCountingReader) AllNodes() []*graph.Node {
	panic("case-folded exact-name recovery must not scan the corpus")
}

type exactNameOnlyBoundedReader struct {
	graph.Reader
}

func (reader *exactNameOnlyBoundedReader) FindNodesByNameBounded(
	ctx context.Context,
	name string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	return reader.Reader.(graph.BoundedExactNameReader).FindNodesByNameBounded(ctx, name, scope, limit)
}
