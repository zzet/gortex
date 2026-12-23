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

// The pass across repositories does not bind a call through an interface from
// outside the repository to a method of that name in the caller's own. The one
// method a call on a value of unknown type can mean keeps its link.
func TestGoExternalInterfaceCallBindsNoNamesake(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":    "module example.com/app\n",
		"p/a.go":    "package p\n\nimport \"io\"\n\nfunc Caller(c io.Closer) { _ = c.Close() }\n",
		"p/kept.go": "package p\n\nimport \"example.com/app/r\"\n\nfunc Kept(all []r.T) { all[0].Only() }\n",
		"r/r.go":    "package r\n\ntype T struct{}\n\nfunc (T) Close(force bool) {}\nfunc (T) Only() {}\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}
	for name, open := range map[string]func(t *testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store { return openTestSqlite(t) },
	} {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{{Path: dir, Name: "app"}})
			_, err := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop()).IndexAll()
			require.NoError(t, err)

			callers := func(id string) (from []string) {
				require.NotNil(t, store.GetNode(id))
				for _, e := range store.GetInEdges(id) {
					if e.Kind == graph.EdgeCalls {
						from = append(from, e.From)
					}
				}
				return from
			}
			require.Empty(t, callers("app/r/r.go::T.Close"))
			require.Equal(t, []string{"app/p/kept.go::Kept"}, callers("app/r/r.go::T.Only"))
		})
	}
}
