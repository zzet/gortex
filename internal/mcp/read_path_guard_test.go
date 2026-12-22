//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// reindexSinks reindex synchronously. A read handler that reaches one waits
// behind the edit pipeline and repeats the watcher's work for the same file.
var reindexSinks = map[string]bool{
	"reindexFileObserved":            true,
	"IncrementalReindexRepo":         true,
	"IncrementalReindexRepoObserved": true,
	"IncrementalReindexPaths":        true,
}

// readPathGuardEnforced turns the guard from a report into a gate once read
// handlers read through pending edits instead of reindexing.
const readPathGuardEnforced = true

// readReindexPaths returns, for every read tool whose handler can reach a
// reindex sink, the shortest reference chain to it.
func readReindexPaths(files map[string]*ast.File, isRead func(tool string) bool) []string {
	refs := packageRefs(files)
	var out []string
	for key := range refs {
		tool, ok := strings.CutPrefix(key, "tool:")
		if !ok || !isRead(tool) {
			continue
		}
		parent := map[string]string{key: ""}
		queue := []string{key}
	search:
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			names := make([]string, 0, len(refs[cur]))
			for name := range refs[cur] {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				if reindexSinks[name] {
					chain := []string{name}
					for at := cur; at != ""; at = parent[at] {
						chain = append(chain, at)
					}
					slices.Reverse(chain)
					out = append(out, strings.Join(chain, " -> "))
					break search
				}
				if _, declared := refs[name]; !declared {
					continue
				}
				if _, seen := parent[name]; !seen {
					parent[name] = cur
					queue = append(queue, name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestReadHandlersNeverReachReindex lists the read tools whose handlers can
// reach a synchronous reindex. It reports until reads go through pending
// edits, then gates.
func TestReadHandlersNeverReachReindex(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		files[path] = file
	}
	isRead := func(tool string) bool { return !daemon.IsEffectful(tool) }
	violations := readReindexPaths(files, isRead)
	for _, violation := range violations {
		t.Log("read handler reaches a reindex: " + violation)
	}
	if readPathGuardEnforced {
		require.Empty(t, violations)
	}

	// The guard must follow a read handler through a helper and leave
	// mutating tools alone.
	fixture, err := parser.ParseFile(fset, "fixture.go", `package mcp
func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("read_fixture"), s.handleReadFixture)
	s.addTool(mcp.NewTool("edit_fixture"), s.handleEditFixture)
}
func (s *Server) handleReadFixture() { s.refresh() }
func (s *Server) refresh()           { s.reindexFileObserved("x", nil) }
func (s *Server) handleEditFixture() { s.reindexFileObserved("x", nil) }
`, parser.SkipObjectResolution)
	require.NoError(t, err)
	require.Equal(t, []string{"tool:read_fixture -> handleReadFixture -> refresh -> reindexFileObserved"},
		readReindexPaths(map[string]*ast.File{"fixture.go": fixture}, func(tool string) bool { return tool == "read_fixture" }))
}
