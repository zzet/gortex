//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A bare name imported with `from mylib import get` and the module-qualified
// `mylib.get` are two calls. A save that changes neither leaves both where a
// fresh index puts them: when one function uses both forms, on one line or on
// two, and next to an open member call of the same name, `s.post()`, with or
// without the other form (#3045).
func TestPythonImportFormsSurviveASave(t *testing.T) {
	cases := map[string]map[string]string{
		"package in the repository": {
			"src/mylib/__init__.py": "from .api import get\n",
			"src/mylib/api.py":      "def get(url):\n    return url\n",
			"tests/test_use.py": "import mylib\nfrom mylib import get\n\n\n" +
				"def only_bare():\n    return get(\"u\")\n\n\n" +
				"def only_qual():\n    return mylib.get(\"u\")\n\n\n" +
				"def both_lines():\n    a = get(\"u\")\n    return a, mylib.get(\"u\")\n\n\n" +
				"def one_line():\n    return get(\"u\"), mylib.get(\"u\")\n",
		},
		"outside package": {
			"tests/test_use.py": "import requests\nfrom requests import post\n\n\n" +
				"def test_mix(s):\n    s.post(\"u\")\n    return post(\"u\"), requests.post(\"u\")\n\n\n" +
				"def test_alias(session):\n    session.post(\"u\")\n    return post(\"u\")\n",
		},
	}
	const caller = "tests/test_use.py"
	calls := func(store graph.Store) []string {
		out := []string{}
		for _, e := range store.AllEdges() {
			if e.Kind == graph.EdgeCalls && e.FilePath == "repo/"+caller {
				out = append(out, fmt.Sprintf("%s -> %s L%d", e.From, e.To, e.Line))
			}
		}
		sort.Strings(out)
		return out
	}
	for name, files := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					for rel, body := range files {
						writeFileMk(t, filepath.Join(dir, rel), body)
					}
					store, idx := indexPythonRepo(t, storeKind, dir)
					fresh := calls(store)
					path := filepath.Join(dir, caller)
					writeFileMk(t, path, files[caller]+"# saved\n")
					if batch {
						_, err := idx.IncrementalReindexPaths(dir, []string{caller})
						require.NoError(t, err)
					} else {
						require.NoError(t, idx.IndexFile(path))
					}
					assert.Equal(t, fresh, calls(store), "a comment-only save keeps every call")
				})
			}
		}
	}
}
