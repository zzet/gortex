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

		// Two types have a get, so s.get() stays open next to the call that is known.
		sessionsPy = "class Session:\n    def get(self, url):\n        return url\n\n\nclass Adapter:\n    def get(self, url):\n        return url\n"
		modulePy   = "import os\n\nimport requests\n\n\ndef env(url):\n    return os.environ.get(url)\n\n\ndef use(s, url):\n    s.get(url)\n    return requests.get(url)\n"
		fromPy     = "from requests.api import get\n\n\ndef use(s, url):\n    s.get(url)\n    return get(url)\n"
		addPy      = "\n\nclass Fake:\n    def get(self, url):\n        return url\n"
		sessionsTS = "export class Session { get(url: string) { return url; } }\nexport class Adapter { get(url: string) { return url; } }\n"
		importTS   = "import { get } from './api';\nexport function use(s: any, url: string) {\n  s.get(url);\n  return get(url);\n}\n"
		addTS      = "class Fake {\n  get(url: string) { return url; }\n}\n"

		// The fields and the methods of a builder have the same names and so the same IDs.
		builderRS = "pub struct Arg {\n    short: u8,\n    long: u8,\n}\nimpl Arg {\n    pub fn new() -> Self {\n        Arg { short: 1, long: 1 }\n    }\n" +
			"    pub fn short(mut self, s: u8) -> Self {\n        self.short = s;\n        self\n    }\n    pub fn long(mut self, l: u8) -> Self {\n        self.long = l;\n        self\n    }\n}\n" +
			"pub fn make() -> Arg {\n    Arg::new().short(1).long(2)\n}\n"
		groupRS = "pub struct Group {}\nimpl Group {\n    pub fn short(self, s: u8) -> Self {\n        self\n    }\n    pub fn long(self, l: u8) -> Self {\n        self\n    }\n}\n"
	)
	requestsPy := func(use string) map[string]string {
		return map[string]string{"use.py": use, "sessions.py": sessionsPy, "requests/__init__.py": "from .api import get\n",
			"requests/api.py": "def get(url):\n    return url\n"}
	}
	for _, tc := range []struct {
		name          string
		files, edited map[string]string
		calls         []string // some of the calls that have to be there
	}{
		{"go", map[string]string{"other.go": otherGo, "mine.go": callGo}, map[string]string{"mine.go": callGo + addGo}, nil},
		{"go second type in one file", map[string]string{"both.go": otherGo + callGo[len("package p\n"):]},
			map[string]string{"both.go": otherGo + callGo[len("package p\n"):] + addGo}, nil},
		{"typescript", map[string]string{"other.ts": otherTS, "mine.ts": callTS}, map[string]string{"mine.ts": addedTS}, nil},
		{"python module next to an open call", requestsPy(modulePy), map[string]string{"use.py": modulePy + addPy},
			[]string{"requests/api.py::get", "stdlib::os::get", "unresolved::*.get"}},
		{"python name next to an open call", requestsPy(fromPy), map[string]string{"use.py": fromPy + addPy},
			[]string{"requests/api.py::get", "unresolved::*.get"}},
		{"typescript name next to an open call", map[string]string{"api.ts": "export function get(url: string) { return url; }\n", "sessions.ts": sessionsTS, "use.ts": importTS},
			map[string]string{"use.ts": importTS + addTS}, []string{"api.ts::get", "unresolved::*.get"}},
		{"rust builder, nothing added", map[string]string{"Cargo.toml": "[package]\nname = \"p\"\n", "src/lib.rs": "pub mod arg;\npub mod group;\n", "src/arg.rs": builderRS, "src/group.rs": groupRS},
			map[string]string{"src/arg.rs": builderRS + "\n"}, []string{"arg.rs::Arg.short", "arg.rs::Arg.long"}},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				write := func(files map[string]string) (paths []string) {
					for name, body := range files {
						path := filepath.Join(root, name)
						require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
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
					reg.Register(languages.NewPythonExtractor())
					reg.Register(languages.NewRustExtractor())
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
				var saves [][]string
				for _, end := range []string{"", "\n"} { // the second save changes nothing that counts
					for name := range tc.edited {
						tc.edited[name] += end
					}
					paths := write(tc.edited)
					if entry == "batch" {
						_, err := mi.IncrementalReindexRepo("repo", paths)
						require.NoError(t, err)
					} else {
						require.NoError(t, mi.GetIndexer("repo").IndexFile(paths[0]))
					}
					saves = append(saves, methodCallTargets(mi.graph))
				}
				_, want := index()
				require.NotEmpty(t, want)
				for _, call := range tc.calls {
					require.Contains(t, strings.Join(want, "\n")+" ", call+" ")
				}
				require.Equal(t, [][]string{want, want}, saves)
			})
		}
	}
}

func methodCallTargets(store graph.Store) []string {
	var out []string
	for edge := range store.EdgesByKind(graph.EdgeCalls) {
		out = append(out, edge.From+" -> "+edge.To+" "+edge.Origin)
	}
	slices.Sort(out)
	return out
}
