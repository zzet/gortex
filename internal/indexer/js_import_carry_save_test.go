//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// consumerImports lists src/consumer.ts's import edges as target@line.
func consumerImports(g graph.Reader) []string {
	var out []string
	for _, e := range g.GetOutEdges("src/consumer.ts") {
		if e.Kind == graph.EdgeImports {
			out = append(out, fmt.Sprintf("%s@%d", e.To, e.Line))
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
	}
	const tsconfig = `{"compilerOptions":{"baseUrl":".","paths":{"@/*":["src/*"]}}}`
	for _, tc := range []struct{ name, spec, layout string }{
		{"relative", "./lib", "one line"},
		{"alias", "@/lib", "one line"},
		// On its own line the per-binding row keeps its own identity once
		// it falls back to the file node; on the import's line it merges
		// with the module row.
		{"relative", "./lib", "multi line"},
		{"alias", "@/lib", "multi line"},
	} {
		t.Run(tc.name+"/"+tc.layout, func(t *testing.T) {
			consumer := "import { foo } from '" + tc.spec + "'\nexport function run(){ return foo() }\n"
			if tc.layout == "multi line" {
				consumer = "import {\n  foo,\n} from '" + tc.spec + "'\nexport function run(){ return foo() }\n"
			}
			root := t.TempDir()
			lib := filepath.Join(root, "src", "lib.ts")
			writeFileMk(t, filepath.Join(root, "tsconfig.json"), tsconfig)
			writeFileMk(t, lib, "export function foo(){ return 1 }\n")
			writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), consumer)
			idx, _ := newSQLiteIndexer(t)
			_, err := idx.Index(root)
			require.NoError(t, err)
			require.Equal(t, 1, countPrefixed(consumerImports(idx.Graph()), "src/lib.ts::foo@"), "a cold index binds the import")

			for _, step := range steps {
				advanceMtimeWrite(t, lib, step.lib)
				_, err := idx.incrementalPointWatcherPath(root, lib)
				require.NoError(t, err, step.name)

				coldRoot := t.TempDir()
				writeFileMk(t, filepath.Join(coldRoot, "tsconfig.json"), tsconfig)
				writeFileMk(t, filepath.Join(coldRoot, "src", "lib.ts"), step.lib)
				writeFileMk(t, filepath.Join(coldRoot, "src", "consumer.ts"), consumer)
				cold, _ := newSQLiteIndexer(t)
				_, err = cold.Index(coldRoot)
				require.NoError(t, err, step.name)

				require.Equal(t, consumerImports(cold.Graph()), consumerImports(idx.Graph()),
					"%s: the consumer's imports after the save match a cold index", step.name)
			}
		})
	}
}
