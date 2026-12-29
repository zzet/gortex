package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestParentImportEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ex        parser.Extractor
		file, src string
		kind      graph.EdgeKind
		module    string
	}{
		{"late import", NewJavaScriptExtractor(), "sub.js", "class Sub extends Base {}\nimport {Base} from './b2'", graph.EdgeExtends, "./b2"},
		{"vue", NewVueExtractor(), "sub.vue", "<script>import {Base} from './b2'; class Sub extends Base {}</script>", graph.EdgeExtends, "./b2"},
		{"svelte", NewSvelteExtractor(), "sub.svelte", "<script>import {Base} from './b2'; class Sub extends Base {}</script>", graph.EdgeExtends, "./b2"},
		{"astro", NewAstroExtractor(), "sub.astro", "---\nimport {Base} from './b2'; class Sub extends Base {}\n---\n", graph.EdgeExtends, "./b2"},
		{"type-only import", NewTypeScriptExtractor(), "sub.ts", "import type {Base} from './b2'; class Sub implements Base<number> {}", graph.EdgeImplements, "./b2"},
		{"qualified JS", NewJavaScriptExtractor(), "sub.js", "import {Base} from './other'; class Sub extends ns.Base {}", graph.EdgeExtends, ""},
		{"qualified TS", NewTypeScriptExtractor(), "sub.ts", "import {Base} from './other'; interface Sub extends ns.Base<number> {}", graph.EdgeExtends, ""},
		{"different export", NewTypeScriptExtractor(), "sub.ts", "import {Other as Base} from './other'; class Sub extends Base {}", graph.EdgeExtends, ""},
		{"nested import", NewPythonExtractor(), "sub.py", "from b2 import Base\ndef f():\n    from other import Base\nclass Sub(Base): pass\n", graph.EdgeExtends, "b2"},
		{"later rebinding", NewPythonExtractor(), "sub.py", "from b2 import Base\nclass Sub(Base): pass\nfrom other import Base\n", graph.EdgeExtends, "b2"},
		{"qualified Python", NewPythonExtractor(), "sub.py", "import b2 as b\nclass Sub(b.Base): pass\n", graph.EdgeExtends, "b2"},
		{"embedded pointer", NewGoExtractor(), "sub.go", "package sub\nimport \"example.org/m/b2\"\ntype Sub struct { *b2.Base[int] }\n", graph.EdgeComposes, "example.org/m/b2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.ex.Extract(tc.file, []byte(tc.src))
			require.NoError(t, err)
			var imports []string
			for _, e := range result.Edges {
				if e.Kind == tc.kind && e.To == "unresolved::Base" {
					module, _ := e.Meta[graph.ParentImportMeta].(string)
					imports = append(imports, module)
				}
			}
			require.Equal(t, []string{tc.module}, imports)
		})
	}
}
