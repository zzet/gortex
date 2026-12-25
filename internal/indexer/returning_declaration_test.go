//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A declaration disappears in one save and comes back in a later one, as undoing
// an edit does. The files that call it don't change in between, so their calls
// must be linked again, as a whole index links them. Python's call of the class
// itself is left out: a parked name is never looked up among classes.
func TestReturningDeclarationGetsItsCallsBack(t *testing.T) {
	const (
		classPy  = "def rest(x):\n    return x\n\n\nclass Options:\n    def insert(self, a):\n        return a\n"
		gonePy   = "def rest(x):\n    return x\n"
		callerPy = "from app.options import Options\n\n\ndef make():\n    o = Options()\n    o.insert('a')\n    return o\n"
		otherPy  = "\n\nclass Options:\n    pass\n\n\nclass Other:\n    def insert(self, a):\n        return a\n"
		funcPy   = "from app.options import rest\n\n\ndef make():\n    return rest(1)\n"
		noFuncPy = "\n\nclass Options:\n    def insert(self, a):\n        return a\n"
		classTS  = "export function rest(x: number) { return x }\nexport class Options {\n  insert(a: string) { return a }\n}\n"
		goneTS   = "export function rest(x: number) { return x }\n"
		callerTS = "import { Options } from '@x/core'\nexport function make() {\n  const o = new Options()\n  o.insert('a')\n  return o\n}\n"
		otherTS  = "export class Options {}\nexport class Other {\n  insert(a: string) { return a }\n}\n"
	)
	python := map[string]string{"app/__init__.py": "", "web/__init__.py": "", "app/options.py": classPy,
		"web/one.py": callerPy, "web/two.py": callerPy, "web/three.py": callerPy}
	function := maps.Clone(python)
	for _, name := range []string{"web/one.py", "web/two.py", "web/three.py"} {
		function[name] = funcPy
	}
	typescript := map[string]string{"packages/core/package.json": `{"name":"@x/core","main":"src/index.ts"}`,
		"packages/core/src/index.ts": "export { Options } from './options'\n", "packages/core/src/options.ts": classTS,
		"packages/dom/package.json": `{"name":"@x/dom","dependencies":{"@x/core":"*"}}`, "packages/dom/src/make.ts": callerTS}
	for _, tc := range []struct {
		name       string
		files      map[string]string
		file       string
		gone, back string
		calls      int // to insert or rest, after the return
	}{
		{"python", python, "app/options.py", gonePy, classPy, 3},
		{"python, another class has the method now", python, "app/options.py", gonePy, gonePy + otherPy, 0},
		{"python function", function, "app/options.py", noFuncPy, classPy, 3},
		{"typescript package name", typescript, "packages/core/src/options.ts", goneTS, classTS, 1},
		{"typescript package name, another class has the method now", typescript, "packages/core/src/options.ts", goneTS, goneTS + otherTS, 0},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				write := func(name, body string) string {
					path := filepath.Join(root, name)
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
					require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
					return path
				}
				index := func() *MultiIndexer {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					reg := newTestRegistry()
					reg.Register(languages.NewTypeScriptExtractor())
					reg.Register(languages.NewPythonExtractor())
					mi := NewMultiIndexer(openTestSqlite(t), reg, search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi
				}
				calls := func(mi *MultiIndexer) (linked []string) {
					for e := range mi.graph.EdgesByKind(graph.EdgeCalls) {
						if !graph.IsUnresolvedTarget(e.To) && (strings.HasSuffix(e.To, ".insert") || strings.HasSuffix(e.To, "::rest")) {
							linked = append(linked, e.From+" -> "+e.To+" "+e.EffectiveOrigin())
							require.NotContains(t, e.Meta, "lost_target")
						}
					}
					slices.Sort(linked)
					return linked
				}
				for name, body := range tc.files {
					write(name, body)
				}
				mi := index()
				require.NotEmpty(t, calls(mi))
				for _, body := range []string{tc.gone, tc.back} {
					path := write(tc.file, body)
					if entry == "batch" {
						_, err := mi.IncrementalReindexRepo("repo", []string{path})
						require.NoError(t, err)
					} else {
						require.NoError(t, mi.GetIndexer("repo").IndexFile(path))
					}
					if body == tc.gone {
						require.Empty(t, calls(mi))
					}
				}
				got := calls(mi)
				require.Len(t, got, tc.calls)
				if tc.calls > 0 {
					require.Equal(t, calls(index()), got)
				}
			})
		}
	}
}
