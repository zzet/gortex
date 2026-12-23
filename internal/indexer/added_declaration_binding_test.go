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
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A call written before its method exists binds by name to another type's
// method. Declaring the method must move the call, as a whole index does.
func TestAddedDeclarationRebindsGuessedCall(t *testing.T) {
	const (
		otherGo = "package p\n\ntype Other struct{}\n\nfunc (o Other) Close() {}\n"
		callGo  = "package p\n\ntype Mine struct{}\n\nfunc Use() {\n\tvar m Mine\n\tm.Close()\n}\n"
		addGo   = "\nfunc (m Mine) Close() {}\n"
		otherTS = "export class Other { close() {} }\n"
		callTS  = "export class Mine {\n}\nexport function use() {\n  const m = new Mine();\n  m.close();\n}\n"
		addedTS = "export class Mine {\n  close() {}\n}\nexport function use() {\n  const m = new Mine();\n  m.close();\n}\n"
	)
	for _, tc := range []struct {
		name          string
		files, edited map[string]string
	}{
		{"go", map[string]string{"other.go": otherGo, "mine.go": callGo}, map[string]string{"mine.go": callGo + addGo}},
		{"go second type in one file", map[string]string{"both.go": otherGo + callGo[len("package p\n"):]},
			map[string]string{"both.go": otherGo + callGo[len("package p\n"):] + addGo}},
		{"typescript", map[string]string{"other.ts": otherTS, "mine.ts": callTS}, map[string]string{"mine.ts": addedTS}},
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
				index := func() (*MultiIndexer, []string) {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					reg := newTestRegistry()
					reg.Register(languages.NewTypeScriptExtractor())
					store := openTestSqlite(t)
					mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi, methodCallTargets(store)
				}
				write(map[string]string{"go.mod": "module example.test/p\n"})
				write(tc.files)
				mi, before := index()
				t.Logf("before: %v", before)
				paths := write(tc.edited)
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", paths)
					require.NoError(t, err)
				} else {
					require.NoError(t, mi.GetIndexer("repo").IndexFile(paths[0]))
				}
				_, want := index()
				require.NotEmpty(t, want)
				require.Equal(t, want, methodCallTargets(mi.graph))
			})
		}
	}
}

func methodCallTargets(store graph.Store) []string {
	var out []string
	for edge := range store.EdgesByKind(graph.EdgeCalls) {
		out = append(out, edge.From+" -> "+edge.To+" "+edge.Origin)
	}
	return out
}
