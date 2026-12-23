//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A caller loses its reference fact while its target is gone and has it again
// when a save of another file declares the target.
func TestReturnedDeclarationRestoresCallerFacts(t *testing.T) {
	const goLib, goGone = "package p\n\nfunc One() int { return 1 }\n", "package p\n\nfunc Uno() int { return 1 }\n"
	for _, tc := range []struct {
		name         string
		files        map[string]string
		edited, gone string
	}{
		{"go", map[string]string{"lib.go": goLib, "caller.go": "package p\n\nfunc Use() int { return One() }\n"}, "lib.go", goGone},
		{"go/another package", map[string]string{"lib/lib.go": goLib, "app/caller.go": "package app\n\nimport p \"example.test/m/lib\"\n\nfunc Use() int { return p.One() }\n"}, "lib/lib.go", goGone},
		{"go/method and type", map[string]string{
			"lib.go":    "package p\n\ntype Shape struct{}\n\nfunc (s Shape) Area() int { return 1 }\n",
			"caller.go": "package p\n\nfunc Use(s Shape) int { return s.Area() }\n",
		}, "lib.go", "package p\n\ntype Form struct{}\n\nfunc (f Form) Size() int { return 1 }\n"},
		{"typescript", map[string]string{
			"lib.ts":    "export function one(): number { return 1; }\nexport class Shape { area(): number { return 1; } }\n",
			"caller.ts": "import { one, Shape } from './lib';\nexport function use(s: Shape): number { return one() + s.area(); }\n",
		}, "lib.ts", "export function uno(): number { return 1; }\n"},
		{"python", map[string]string{"lib.py": "def one():\n    return 1\n", "caller.py": "from lib import one\n\n\ndef use():\n    return one()\n"}, "lib.py", "def uno():\n    return 1\n"},
		// Removing one of two candidates settles the call on the other.
		{"python/two candidates", map[string]string{
			"lib.py":    "def one():\n    return 1\n",
			"other.py":  "def one():\n    return 2\n",
			"caller.py": "def use():\n    return one()\n",
		}, "lib.py", "def uno():\n    return 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := func(edited string) (*Indexer, *store_sqlite.Store, string) {
				root := t.TempDir()
				writeFileMk(t, filepath.Join(root, "go.mod"), "module example.test/m\n\ngo 1.22\n")
				for name, body := range tc.files {
					if name == tc.edited {
						body = edited
					}
					writeFileMk(t, filepath.Join(root, name), body)
				}
				idx, store := newSQLiteIndexer(t)
				_, err := idx.Index(root)
				require.NoError(t, err)
				idx.ResolveAll()
				return idx, store, root
			}
			facts := func(store *store_sqlite.Store) []string {
				rows, err := store.LoadRefFactsByFiles("", nil)
				require.NoError(t, err)
				out := make([]string, 0, len(rows))
				for _, row := range rows {
					out = append(out, fmt.Sprintf("%+v", row))
				}
				slices.Sort(out)
				return out
			}
			first := tc.files[tc.edited]
			batch, batchStore, batchRoot := index(first)
			file, fileStore, fileRoot := index(first)
			// derived rewrites the facts from the stored edges. An edge may
			// keep a better origin than a new index gives it, so the edges are
			// what a save's facts have to match.
			derived := func(store *store_sqlite.Store) []string {
				require.NoError(t, store.RebuildRefFactsForRepos([]string{""}))
				return facts(store)
			}
			before := facts(batchStore)
			require.NotEmpty(t, before)
			for _, text := range []string{tc.gone, first} {
				path := filepath.Join(batchRoot, tc.edited)
				advanceMtimeWrite(t, path, text)
				_, err := batch.incrementalPointWatcherPath(batchRoot, path)
				require.NoError(t, err)
				path = filepath.Join(fileRoot, tc.edited)
				advanceMtimeWrite(t, path, text)
				require.NoError(t, file.IndexFile(path))
				for save, store := range map[string]*store_sqlite.Store{"a watcher save": batchStore, "a file save": fileStore} {
					got := facts(store)
					assert.Equal(t, derived(store), got, save)
					if text == tc.gone {
						assert.NotEqual(t, before, got, save)
					} else {
						assert.Len(t, got, len(before), save)
					}
				}
			}
		})
	}
}
