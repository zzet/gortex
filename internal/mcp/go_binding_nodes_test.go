package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
)

// goBindingNodesSrc reads each binding on one line after its declaration:
// the go-types pass records the first use line of a caller, target and kind.
const goBindingNodesSrc = `package main

type Server struct{ port int }

func (srv *Server) Port() int {
	total := srv.port + 1
	return total
}
`

// goBindingServer indexes and resolves one Go module with one file, a.go, in
// a temp dir, and applies the go-types pass, which links each read of a
// parameter or local to its node.
func goBindingServer(t *testing.T, src string) (*Server, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/bind\n\ngo 1.22\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err = idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	_, err = goanalysis.NewProvider(goanalysis.ModeTypeCheck, false, zap.NewNop()).Enrich(g, dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()
	return srv, dir
}

// usageLines returns the distinct lines find_usages lists for id.
func usageLines(t *testing.T, srv *Server, id string) []int {
	t.Helper()
	res := callToolByName(t, srv, context.Background(), "find_usages", map[string]any{"id": id})
	require.False(t, res.IsError, toolText(res))
	seen := map[int]bool{}
	var lines []int
	for _, e := range srv.engineFor(context.Background()).FindUsages(id).Edges {
		if e.Line > 0 && !seen[e.Line] {
			seen[e.Line] = true
			lines = append(lines, e.Line)
		}
	}
	return lines
}

// renameIn renames id to newName through rename_symbol and returns a.go.
func renameIn(t *testing.T, srv *Server, dir, id, newName string) string {
	t.Helper()
	resp := decodeRenameResp(t, callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{"id": id, "new_name": newName}))
	require.Equal(t, "applied", resp["status"], "%v", resp)
	got, err := os.ReadFile(filepath.Join(dir, "a.go"))
	require.NoError(t, err)
	return string(got)
}

// Given an indexed method whose named receiver srv and local total are each
// read once, when an agent searches for each, asks for its usages and renames
// it, then search_symbols finds the binding's node, find_usages lists its
// read line, and rename_symbol rewrites its declaration and its read.
func TestGoBindingSearchUsagesAndRename(t *testing.T) {
	const (
		method   = "a.go::Server.Port"
		receiver = method + "#param:srv"
		local    = method + "#local:total@+2"
	)
	for _, tc := range []struct {
		id, query, newName string
		read               int
		want               string
	}{
		{receiver, "srv", "s", 6, "func (s *Server) Port() int {\n\ttotal := s.port + 1\n\treturn total\n}\n"},
		{local, "total", "sum", 7, "func (srv *Server) Port() int {\n\tsum := srv.port + 1\n\treturn sum\n}\n"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			srv, dir := goBindingServer(t, goBindingNodesSrc)
			found := toolText(callToolByName(t, srv, context.Background(), "search_symbols", map[string]any{"query": tc.query}))
			assert.Contains(t, found, tc.id)
			assert.Equal(t, []int{tc.read}, usageLines(t, srv, tc.id))
			assert.Equal(t, "package main\n\ntype Server struct{ port int }\n\n"+tc.want, renameIn(t, srv, dir, tc.id, tc.newName))
		})
	}
}
