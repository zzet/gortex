//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser/languages"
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

func Count() (count int) {
	return count + 1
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
// read once, and a function whose named result count is read once, when an
// agent searches for each binding, asks for its usages and renames it, then
// search_symbols finds the binding's node, find_usages lists its read line,
// and rename_symbol rewrites its declaration and its read and nothing else.
func TestGoBindingSearchUsagesAndRename(t *testing.T) {
	for _, tc := range []struct {
		id, query, newName string
		read               int
		rewrites           [][2]string
	}{
		{"a.go::Server.Port#param:srv", "srv", "s", 6, [][2]string{
			{"func (srv *Server)", "func (s *Server)"}, {"total := srv.port", "total := s.port"}}},
		{"a.go::Server.Port#local:total@+2", "total", "sum", 7, [][2]string{
			{"total := srv.port", "sum := srv.port"}, {"return total", "return sum"}}},
		{"a.go::Count#param:count", "count", "n", 11, [][2]string{
			{"(count int)", "(n int)"}, {"return count + 1", "return n + 1"}}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			srv, dir := goBindingServer(t, goBindingNodesSrc)
			found := toolText(callToolByName(t, srv, context.Background(), "search_symbols", map[string]any{"query": tc.query}))
			assert.Contains(t, found, tc.id)
			assert.Equal(t, []int{tc.read}, usageLines(t, srv, tc.id))
			want := goBindingNodesSrc
			for _, rw := range tc.rewrites {
				require.Contains(t, want, rw[0])
				want = strings.Replace(want, rw[0], rw[1], 1)
			}
			assert.Equal(t, want, renameIn(t, srv, dir, tc.id, tc.newName))
		})
	}
}

// Given an unused Go method with a named receiver, one declared parameter and
// two named results, extracted as the indexer stores it, then its change-contract
// parameter count is 1, the file summary lists none of the binding nodes,
// explore never offers one as a place to edit, and dead code still reports
// the method: the bindings are no parameters and no uses of it.
func TestGoBindingNodesLeaveTheFunctionConsumers(t *testing.T) {
	const method = "pkg/foo.go::T.run"
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

type T struct{}

func (t *T) run(x int) (n int, err error) {
	f := func(v int) int {
		y := v
		return y
	}
	n = f(x)
	return
}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	bindings := []string{method + "#param:t", method + "#param:n", method + "#param:err"}
	for _, id := range bindings {
		require.NotNil(t, g.GetNode(id), id)
	}

	s := newTestServer(t)
	s.graph = g
	assert.Equal(t, 1, s.paramCount(context.Background(), method))

	summary := stripNonDefinitionNodes(&query.SubGraph{Nodes: g.GetFileNodes("pkg/foo.go")})
	require.NotEmpty(t, summary.Nodes)
	for _, n := range summary.Nodes {
		assert.NotContains(t, bindings, n.ID)
	}
	for _, id := range bindings {
		assert.False(t, exploreLocalizableKind(g.GetNode(id).Kind), id)
	}

	var dead []string
	for _, entry := range analysis.FindDeadCode(g, nil, nil) {
		dead = append(dead, entry.ID)
	}
	assert.Contains(t, dead, method)
}

// Given an indexed iota block, whose constants the Go extractor stores as
// enum members, and functions that read each constant once, when an agent
// asks for an enum member's usages after the go-types pass ran, then
// find_usages lists the line that reads it: go-types maps the constant's
// definition to its enum-member node.
func TestGoIotaConstantUsagesListTheirReads(t *testing.T) {
	srv, _ := goBindingServer(t, `package main

type Color int

const (
	Red Color = iota
	Green
)

func Paint() Color {
	return Red
}

func Pick(c Color) bool {
	return c == Green
}
`)
	for _, tc := range []struct {
		id   string
		read int
	}{
		{"a.go::Red", 11},
		{"a.go::Green", 15},
	} {
		t.Run(tc.id, func(t *testing.T) {
			node := srv.graph.GetNode(tc.id)
			require.NotNil(t, node, tc.id)
			require.Equal(t, graph.KindEnumMember, node.Kind)
			assert.Equal(t, []int{tc.read}, usageLines(t, srv, tc.id))
		})
	}
}
