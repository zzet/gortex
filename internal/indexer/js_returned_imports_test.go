//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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
