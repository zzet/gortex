//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

func TestClassExpressionJoinsTheHierarchy(t *testing.T) {
	const local = "class Command { run() {} }\n\nregister(class SaveCommand extends Command {\n\trun() { save(); }\n});\n"
	cases := []struct {
		name   string
		files  map[string]string
		parent string
		child  string
	}{
		{"typescript", map[string]string{"a.ts": local}, "a.ts::Command", "a.ts::SaveCommand"},
		{"javascript", map[string]string{"a.js": local}, "a.js::Command", "a.js::SaveCommand"},
		{"parent in another file", map[string]string{
			"command.ts": "export class Command { run() {} }\n",
			"save.ts":    "import { Command } from './command';\n\nexport function make() {\n\treturn class SaveCommand extends Command {\n\t\trun() {}\n\t};\n}\n",
		}, "command.ts::Command", "save.ts::SaveCommand"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range tc.files {
				writeFile(t, filepath.Join(dir, name), src)
			}
			reg := parser.NewRegistry()
			reg.Register(languages.NewTypeScriptExtractor())
			reg.Register(languages.NewJavaScriptExtractor())
			cfg := config.Default().Index
			cfg.Workers = 2
			store := graph.New()
			_, err := New(store, reg, cfg, zap.NewNop()).Index(dir)
			require.NoError(t, err)

			found := store.FindNodesByName("SaveCommand")
			require.Len(t, found, 1)
			assert.Equal(t, tc.child, found[0].ID)

			var members []string
			for _, e := range store.GetInEdges(tc.child) {
				if e.Kind == graph.EdgeMemberOf {
					members = append(members, e.From)
				}
			}
			assert.Equal(t, []string{tc.child + ".run"}, members)

			var ids []string
			for _, n := range query.NewEngine(store).ClassHierarchy(tc.parent, query.HierarchyDown, 3, false, query.QueryOptions{}).Nodes {
				ids = append(ids, n.ID)
			}
			assert.Contains(t, ids, tc.child)
		})
	}
}
