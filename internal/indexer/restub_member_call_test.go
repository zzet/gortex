//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A save parks the calls other files make to its methods. A parked `x.Close()`
// is still a member call: resolving it as a bare `Close()` reports a guess as
// certain, or picks one of several methods a whole index leaves open.
func TestParkedMemberCallStaysMemberCall(t *testing.T) {
	const (
		other = "package p\n\ntype Other struct{}\n\nfunc (o Other) Close() {}\n"
		mine  = "package p\n\ntype Mine struct{}\n"
	)
	for _, tc := range []struct {
		name          string
		files, edited map[string]string
	}{
		{"receiver type loses the method", map[string]string{
			"other.go": other, "mine.go": mine + "\nfunc (m Mine) Close() {}\n",
			"use.go": "package p\n\nfunc Use() {\n\tvar m Mine\n\tm.Close()\n}\n",
		}, map[string]string{"mine.go": mine}},
		{"unknown receiver gains a second candidate", map[string]string{
			"other.go": other, "mine.go": mine,
			"use.go": "package p\n\nfunc Use(all map[string]Other) {\n\tfor _, v := range all {\n\t\tv.Close()\n\t}\n}\n",
		}, map[string]string{"other.go": "package p\n\ntype Other struct{}\n\nfunc (o Other) Close(n ...int) {}\n\ntype Third struct{}\n\nfunc (t Third) Close() {}\n"}},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				write := func(files map[string]string) (paths []string) {
					for name, body := range files {
						path := filepath.Join(root, name)
						require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
						paths = append(paths, path)
					}
					return paths
				}
				calls := func(store graph.Store) []string {
					var out []string
					for _, edge := range store.GetOutEdges("repo/use.go::Use") {
						if edge.Kind == graph.EdgeCalls {
							out = append(out, edge.To+" "+edge.Origin)
						}
					}
					return out
				}
				index := func() *MultiIndexer {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					mi := NewMultiIndexer(openTestSqlite(t), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi
				}
				write(map[string]string{"go.mod": "module example.test/p\n"})
				write(tc.files)
				mi := index()
				before := calls(mi.graph)
				require.Len(t, before, 1)
				paths := write(tc.edited)
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", paths)
					require.NoError(t, err)
				} else {
					require.NoError(t, mi.GetIndexer("repo").IndexFile(paths[0]))
					mi.GetIndexer("repo").ResolveAll()
				}
				want := calls(index().graph)
				t.Logf("before %v, whole index %v", before, want)
				require.NotEqual(t, before, want)
				require.Equal(t, want, calls(mi.graph))
			})
		}
	}
}
