//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// consumerImports lists src/consumer.ts's import and re-export edges as
// target@line, with the attributes of those that name a declaration. Several
// names can fall back to one file row, and which one's attributes it keeps
// is not compared.
func consumerImports(g graph.Reader) []string {
	var out []string
	for _, n := range g.GetFileNodes("src/consumer.ts") {
		for _, e := range g.GetOutEdges(n.ID) {
			if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports {
				row := fmt.Sprintf("%s@%d %s %s", e.To, e.Line, e.Kind, e.From)
				if strings.Contains(e.To, "::") {
					row += fmt.Sprintf(" %q %q %v", e.Alias, e.Origin, e.Meta)
				}
				out = append(out, row)
			}
		}
	}
	slices.Sort(out)
	return out
}

func countPrefixed(list []string, prefix string) int {
	n := 0
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

// A provider save keeps an importer's per-binding import exactly as a cold
// index of the same files binds it, whether the importer spells the module
// relatively or through a tsconfig alias.
func TestJSImportEdgeSurvivesProviderSave(t *testing.T) {
	steps := []struct {
		name string
		lib  string
	}{
		{"export added", "export function foo(){ return 1 }\nexport function bar(){ return 2 }\n"},
		{"body edit", "export function foo(){ return 3 }\nexport function bar(){ return 2 }\n"},
		{"signature change", "export function foo(a: number){ return a }\nexport function bar(){ return 2 }\n"},
		// The per-binding import falls back to the file node.
		{"removed", "export function bar(){ return 2 }\n"},
		// It binds the declaration again, though the row the fallback left
		// no longer names it.
		{"returned", "export function foo(){ return 1 }\nexport function bar(){ return 2 }\n"},
		{"both removed", "export function baz(){ return 3 }\n"},
		{"both returned beside a new import", "import './side'\nexport function foo(){ return 1 }\nexport function bar(){ return 2 }\n"},
	}
	const tsconfig = `{"compilerOptions":{"baseUrl":".","paths":{"@/*":["src/*"]}}}`
	for _, tc := range []struct{ name, consumer string }{
		{"relative/one line", "import { foo } from './lib'\nexport function run(){ return foo() }\n"},
		{"alias/one line", "import { foo } from '@/lib'\nexport function run(){ return foo() }\n"},
		// On its own line the per-binding row keeps its own identity once
		// it falls back to the file node; on the import's line it merges
		// with the module row.
		{"relative/multi line", "import {\n  foo,\n} from './lib'\nexport function run(){ return foo() }\n"},
		{"alias/multi line", "import {\n  foo,\n} from '@/lib'\nexport function run(){ return foo() }\n"},
		{"two names", "import { foo, bar as b } from './lib'\nexport function run(){ return foo() + b() }\n"},
		{"two names on a line of their own", "import {\n  foo, bar as b,\n} from './lib'\nexport function run(){ return foo() + b() }\n"},
		{"type only", "import type { foo } from './lib'\nexport type Foo = typeof foo\n"},
		{"re-export", "export { foo, bar as b } from './lib'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := func(lib string) (*Indexer, string) {
				root := t.TempDir()
				writeFileMk(t, filepath.Join(root, "tsconfig.json"), tsconfig)
				writeFileMk(t, filepath.Join(root, "src", "lib.ts"), lib)
				writeFileMk(t, filepath.Join(root, "src", "side.ts"), "export const side = 1\n")
				writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), tc.consumer)
				idx, _ := newSQLiteIndexer(t)
				_, err := idx.Index(root)
				require.NoError(t, err)
				return idx, root
			}
			const first = "export function foo(){ return 1 }\n"
			batch, batchRoot := index(first)
			file, fileRoot := index(first)
			require.NotZero(t, countPrefixed(consumerImports(batch.Graph()), "src/lib.ts::foo@"), "a cold index binds the import")
			for _, step := range steps {
				advanceMtimeWrite(t, filepath.Join(batchRoot, "src", "lib.ts"), step.lib)
				_, err := batch.incrementalPointWatcherPath(batchRoot, filepath.Join(batchRoot, "src", "lib.ts"))
				require.NoError(t, err, step.name)
				advanceMtimeWrite(t, filepath.Join(fileRoot, "src", "lib.ts"), step.lib)
				require.NoError(t, file.IndexFile(filepath.Join(fileRoot, "src", "lib.ts")), step.name)

				cold, _ := index(step.lib)
				want := consumerImports(cold.Graph())
				assert.Equal(t, want, consumerImports(batch.Graph()), "%s: a watcher save matches a cold index", step.name)
				assert.Equal(t, want, consumerImports(file.Graph()), "%s: a file save matches a cold index", step.name)
			}
		})
	}
}
