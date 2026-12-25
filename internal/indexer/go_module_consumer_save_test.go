//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A body-only consumer save reuses the cross-module call binding. The reuse
// must keep go_import, or the call is lost when its provider is untracked and
// not restored when it is tracked again.
func TestGoModuleConsumerSaveKeepsImportMarkerForRelink(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			mi, g, repos := goModuleLifecycleFixture(t, backend)
			for _, entry := range []int{1, 0} {
				_, err := mi.TrackRepoCtx(t.Context(), repos[entry])
				require.NoError(t, err)
			}
			check := func(stage string, parked bool) {
				t.Helper()
				var calls []*graph.Edge
				for _, edge := range g.GetOutEdges("a/main.go::Caller") {
					if edge.Kind == graph.EdgeCalls {
						calls = append(calls, edge)
					}
				}
				assert.Len(t, calls, 1, stage+": call must survive provider eviction")
				for _, edge := range calls {
					if parked {
						assert.Equal(t, "dep::example.org/library::Hello", edge.Meta["go_extern_target"], stage+": terminal keeps symbol identity")
						assert.NotContains(t, edge.Meta, "go_import")
						assert.NotEqual(t, "b/lib.go::Hello", edge.To, stage)
						assert.False(t, edge.CrossRepo, stage)
					} else {
						assert.Equal(t, "example.org/library::Hello", edge.Meta["go_import"], stage+": bound import identity must survive save/reuse")
						assert.Equal(t, "b/lib.go::Hello", edge.To, stage)
						assert.True(t, edge.CrossRepo, stage)
					}
				}
			}
			check("cold", false)
			callerPath := filepath.Join(repos[0].Path, "main.go")
			writeFile(t, callerPath, "package caller\nimport library \"example.org/library\"\nfunc Caller() { library.Hello(); _ = 1 }\n")
			saved, err := mi.IncrementalReindexRepo("a", []string{callerPath})
			require.NoError(t, err)
			require.Equal(t, 1, saved.StaleFileCount)
			check("consumer save", false)
			_, _, err = mi.UntrackRepoChecked(t.Context(), "b")
			require.NoError(t, err)
			check("provider evicted", true)
			_, err = mi.TrackRepoCtx(t.Context(), repos[1])
			require.NoError(t, err)
			check("provider retracked", false)
		})
	}
}

// The root package of a module `…/m/v2` is called as `m`. A save must keep the
// link of such a call without the Go type check, and must not give a call into
// another module to a method of the project that has the same name.
func TestSaveLinksCallsIntoRootOfMajorVersionModule(t *testing.T) {
	const caller = `package sub

import (
	"example.com/m/v2"
	"example.org/other/v3"
)

func Call() {
	m.Run()
	other.Dial()
}
`
	root := t.TempDir()
	path := filepath.Join(root, "sub", "sub.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/m/v2\n\ngo 1.22\n\nrequire example.org/other/v3 v3.0.0\n")
	writeFile(t, filepath.Join(root, "m.go"), "package m\n\ntype Pool struct{}\n\nfunc (Pool) Dial() {}\n\nfunc Run() {}\n")
	writeFileMk(t, path, caller)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	calls := func() (targets []string) {
		for _, e := range store.GetOutEdges("repo/sub/sub.go::Call") {
			if e.Kind == graph.EdgeCalls {
				targets = append(targets, e.To)
			}
		}
		return targets
	}
	want := []string{"repo/m.go::Run", "external-call::dep::example.org/other/v3"}
	require.ElementsMatch(t, want, calls(), "new index")
	writeFile(t, path, strings.Replace(caller, "m.Run()", "_ = 1\n\tm.Run()", 1))
	_, err := mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.ElementsMatch(t, want, calls(), "after a save")
}
