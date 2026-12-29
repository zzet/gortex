//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A save of a Python file must give its import of an in-repo package the
// same target a fresh index does, in a graph without a repo prefix as in a
// prefixed one. Without a prefix the save used to read the file's first
// directory as a repository name and send the import to external::.
func TestSaveKeepsInRepoPythonImport(t *testing.T) {
	const conftest = "import mypkg\n\n\ndef app(send):\n    send(1)\n    return mypkg.Client()\n"
	for _, prefix := range []string{"", "repo"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			root := t.TempDir()
			write := func(rel, body string) string {
				path := filepath.Join(root, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
				return path
			}
			write("mypkg/__init__.py", "from ._client import Client\n")
			write("mypkg/_client.py", "class Client:\n    def send(self, r):\n        return r\n")
			path := write("tests/conftest.py", conftest)
			index := func() (*Indexer, graph.Store) {
				reg := parser.NewRegistry()
				reg.Register(languages.NewPythonExtractor())
				g := graph.New()
				idx := New(g, reg, config.Default().Index, zap.NewNop())
				if prefix != "" {
					idx.SetRepoPrefix(prefix)
				}
				_, err := idx.Index(root)
				require.NoError(t, err)
				idx.ResolveAll()
				return idx, g
			}
			idx, saved := index()
			write("tests/conftest.py", "# edited\n"+conftest)
			require.NoError(t, idx.IndexFile(path))
			_, fresh := index()

			file, pkg := "tests/conftest.py", "mypkg/__init__.py"
			if prefix != "" {
				file, pkg = prefix+"/"+file, prefix+"/"+pkg
			}
			want := importTargets(fresh, file)
			require.Equal(t, []string{pkg}, want)
			require.Equal(t, want, importTargets(saved, file))
		})
	}
}

func importTargets(g graph.Store, file string) []string {
	var out []string
	for _, e := range g.GetOutEdges(file) {
		if e.Kind == graph.EdgeImports {
			out = append(out, e.To)
		}
	}
	sort.Strings(out)
	return out
}
