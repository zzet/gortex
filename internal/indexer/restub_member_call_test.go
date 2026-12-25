//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A save parks the references other files make to its methods and fields. A
// parked `x.Close()` is still a member call: resolving it as a bare `Close()`
// reports a guess as certain, or picks one of several methods a whole index
// leaves open. A parked `x.Name` resolved as a bare `Name` never finds the
// field, and can end at another type's method.
func TestParkedMemberReferenceStaysAMember(t *testing.T) {
	const (
		other = "package p\n\ntype Other struct{}\n\nfunc (o Other) Close() {}\n"
		mine  = "package p\n\ntype Mine struct{}\n"
		namer = "package p\n\ntype Other struct{}\n\nfunc (o Other) Name() string { return \"\" }\n"
		named = "package p\n\ntype Mine struct{ Name string }\n"
		third = named + "\ntype Third struct{ Name string }\n"
	)
	for _, tc := range []struct {
		name, member  string
		files, edited map[string]string
		kept          bool // the edit leaves the link as it was
	}{
		{"receiver type loses the method", "Close", map[string]string{
			"other.go": other, "mine.go": mine + "\nfunc (m Mine) Close() {}\n",
			"use.go": "package p\n\nfunc Use() {\n\tvar m Mine\n\tm.Close()\n}\n",
		}, map[string]string{"mine.go": mine}, false},
		{"unknown receiver gains a second candidate", "Close", map[string]string{
			"other.go": other, "mine.go": mine,
			"use.go": "package p\n\nfunc Use(all map[string]Other) {\n\tfor _, v := range all {\n\t\tv.Close()\n\t}\n}\n",
		}, map[string]string{"other.go": "package p\n\ntype Other struct{}\n\nfunc (o Other) Close(n ...int) {}\n\ntype Third struct{}\n\nfunc (t Third) Close() {}\n"}, false},
		{"another type gains the field that is read", "Name", map[string]string{
			"other.go": namer, "mine.go": named,
			"use.go": "package p\n\nfunc Use(m Mine) string {\n\treturn m.Name\n}\n",
		}, map[string]string{"mine.go": third}, true},
		{"another type gains the field that is written", "Name", map[string]string{
			"other.go": namer, "mine.go": named,
			"use.go": "package p\n\nfunc Use(m *Mine) {\n\tm.Name = \"\"\n}\n",
		}, map[string]string{"mine.go": third}, true},
		{"another type gains the field in C#", "Name", map[string]string{
			"other.cs": "class Other { public string Name() { return \"\"; } }\n",
			"mine.cs":  "class Mine { public string Name; }\n",
			"use.cs":   "class User { string Use(Mine m) { return m.Name; } }\n",
		}, map[string]string{"mine.cs": "class Mine { public string Name; }\n\nclass Third { public string Name; }\n"}, true},
		{"another type gains the field in PHP", "name", map[string]string{
			"other.php": "<?php\nclass Other { public function name() { return \"\"; } }\n",
			"mine.php":  "<?php\nclass Mine { public string $name = \"\"; }\n",
			"use.php":   "<?php\nfunction useIt(Mine $m) { return $m->name; }\n",
		}, map[string]string{"mine.php": "<?php\nclass Mine { public string $name = \"\"; }\n\nclass Third { public string $name = \"\"; }\n"}, true},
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
				uses := func(store graph.Store) []string {
					var out []string
					for _, edge := range store.AllEdges() {
						if !strings.HasPrefix(edge.FilePath, "repo/use.") || !strings.HasSuffix(edge.To, "."+tc.member) && !strings.HasSuffix(edge.To, "::"+tc.member) {
							continue
						}
						switch edge.Kind {
						case graph.EdgeCalls, graph.EdgeReferences, graph.EdgeReads, graph.EdgeWrites:
							out = append(out, string(edge.Kind)+" "+edge.To+" "+edge.Origin)
						}
					}
					slices.Sort(out)
					return out
				}
				index := func() *MultiIndexer {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					mi := NewMultiIndexer(openTestSqlite(t), builderRegistry(), search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi
				}
				write(map[string]string{"go.mod": "module example.test/p\n"})
				write(tc.files)
				mi := index()
				before := uses(mi.graph)
				require.NotEmpty(t, before)
				paths := write(tc.edited)
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", paths)
					require.NoError(t, err)
				} else {
					require.NoError(t, mi.GetIndexer("repo").IndexFile(paths[0]))
					mi.GetIndexer("repo").ResolveAll()
				}
				want := uses(index().graph)
				t.Logf("before %v, whole index %v", before, want)
				require.Equal(t, tc.kept, slices.Equal(before, want))
				require.Equal(t, want, uses(mi.graph))
			})
		}
	}
}
