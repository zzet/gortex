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
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// readImports returns what binding a returned import again uses: every named
// import with its attributes, and where the other imports stand.
func readImports(t *testing.T, ext parser.Extractor, src []byte) (out []graph.Edge, clean bool) {
	t.Helper()
	result, err := ext.Extract("a.ts", src)
	require.NoError(t, err)
	defer result.ReleaseTree()
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
			continue
		}
		if !strings.Contains(strings.TrimPrefix(e.To, graph.UnresolvedMarker+"import::"), "::") {
			e = &graph.Edge{From: e.From, To: e.To, Kind: e.Kind, Line: e.Line}
		}
		out = append(out, *e)
	}
	return out, parsedCleanly(result)
}

// Reading only the head of an importer loses and changes no import.
func TestJSImportHeadKeepsEveryImport(t *testing.T) {
	ext := languages.NewTypeScriptExtractor()
	body := "export function run() {\n  return `${a}`;\n}\n"
	for name, tc := range map[string]struct {
		head, rest string
		whole      bool // the head alone will not do
	}{
		"plain":            {head: "import { a, b as c } from \"./x\";\n", rest: body},
		"several lines":    {head: "import d, {\n  a,\n  type T,\n} from './x'\nexport * from './y'\nexport { q as r } from './z'\n", rest: body},
		"comment after":    {head: "import { a } from './x';\n", rest: "/* a */\n" + body},
		"exported later":   {head: "import { a, c } from './x';\n", rest: body + "export { a as b };\nexport default c;\n"},
		"in a comment":     {head: "import { a } from './x';\n/* /*\nimport { b } from './y';\n", rest: "*/\n" + body, whole: true},
		"in a template":    {head: "import { a } from './x';\nconst s = `\\`\nimport { b } from './y';\n", rest: "`;\n" + body, whole: true},
		"in a block":       {head: "import { a } from './x';\ndeclare module 'm' {\nimport { b } from './y';\n", rest: "}\n" + body, whole: true},
		"text in the body": {head: "import { a } from './x';\nfunction f() {\n  say(\"from 'here'\");\n", rest: "}\n" + body, whole: true},
		"required later":   {head: "import { a } from './x';\n" + body + "const { b } = require('./y');\n", whole: true},
		"imported later":   {head: "import { a } from './x';\n" + body + "import './y';\n", whole: true},
		"no line end":      {head: "import { a } from './x';", whole: true},
	} {
		t.Run(name, func(t *testing.T) {
			src := []byte(tc.head + tc.rest)
			head, cut := jsImportHead(src)
			require.Equal(t, tc.head, string(head))
			want, _ := readImports(t, ext, src)
			require.NotEmpty(t, want)
			got, clean := readImports(t, ext, head)
			require.Equal(t, tc.whole, !cut || !clean)
			if !tc.whole {
				require.Equal(t, want, got)
			}
		})
	}
}

// While a module is away, an import of it goes to its neighbour: the statement and each of its
// names, all to one row. The row must stay the statement's, because the calls find their way back
// by the names it lists. That must not depend on which file named the module first, a file that
// exports one name of it again or one that imports it whole.
func TestCallsReturnToAModuleThatAnotherFileExportsAgain(t *testing.T) {
	files := map[string]string{
		"package.json":                 "{\"name\": \"root\", \"private\": true, \"workspaces\": [\"packages/*\"]}\n",
		"tsconfig.json":                "{\"compilerOptions\": {\"baseUrl\": \".\", \"paths\": {\"@app/*\": [\"./packages/*/src\"]}}}\n",
		"packages/shared/package.json": "{\"name\": \"@app/shared\", \"main\": \"index.js\"}\n",
		"packages/shared/index.js":     "module.exports = {}\n",
		"packages/shared/src/index.ts": "export * from './text'\n",
		"packages/shared/src/text.ts":  "export function frame() { return 1 }\nexport function list() { return 2 }\n",
		"packages/core/src/index.ts":   "export { frame } from '@app/shared'\n",
		"packages/form/src/use.ts":     "import { list, frame } from '@app/shared'\nexport function use() {\n  frame()\n  list()\n}\n",
	}
	calls := func(g graph.Reader) []string {
		return slices.DeleteFunc(linksOfFile(g, "use.ts"), func(link string) bool { return !strings.Contains(link, " calls ") })
	}
	for name, before := range map[string]string{"a name first": "export const all = 1\n", "the module first": "import * as shared from '@app/shared'\nexport const all = shared\n"} {
		t.Run(name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			tree := maps.Clone(files)
			tree["packages/all/src/index.ts"] = before
			builderWriteTree(t, dir, tree)
			store := builderOpenStore(t, "saves")
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			want := calls(store)
			require.Equal(t, []string{"3 calls repo/packages/shared/src/text.ts::frame", "4 calls repo/packages/shared/src/text.ts::list"}, want)

			const module = "packages/shared/src/index.ts"
			path := filepath.Join(dir, filepath.FromSlash(module))
			require.NoError(t, os.Remove(path))
			_, err = idx.IncrementalReindexPaths(dir, []string{module})
			require.NoError(t, err)
			require.NotEqual(t, want, calls(store), "the calls are open while the module is away")
			require.NoError(t, os.WriteFile(path, []byte(files[module]), 0o600))
			_, err = idx.IncrementalReindexPaths(dir, []string{module})
			require.NoError(t, err)
			require.Equal(t, want, calls(store))
		})
	}
}
