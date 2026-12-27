package languages

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func classExprExtractors() map[string]parser.Extractor {
	return map[string]parser.Extractor{
		"a.ts": NewTypeScriptExtractor(),
		"a.js": NewJavaScriptExtractor(),
	}
}

func classExprShape(result *parser.ExtractionResult) (symbols, links []string) {
	for _, n := range result.Nodes {
		if n.Kind == graph.KindType || n.Kind == graph.KindMethod || n.Kind == graph.KindVariable || n.Kind == graph.KindFunction {
			symbols = append(symbols, string(n.Kind)+" "+n.ID)
		}
	}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeMemberOf || e.Kind == graph.EdgeExtends {
			links = append(links, e.From+" "+string(e.Kind)+" "+e.To)
		}
	}
	slices.Sort(symbols)
	slices.Sort(links)
	return symbols, links
}

func TestClassExpression_Shapes(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		symbols []string
		links   []string
	}{
		{
			name: "argument",
			src:  "class Command { run() {} }\nregister(class SaveCommand extends Command {\n\trun() { save(); }\n});\n",
			symbols: []string{
				"method F::Command.run", "method F::SaveCommand.run",
				"type F::Command", "type F::SaveCommand",
			},
			links: []string{
				"F::Command.run member_of F::Command",
				"F::SaveCommand extends unresolved::Command",
				"F::SaveCommand.run member_of F::SaveCommand",
			},
		},
		{
			name: "returned inside a method of another class",
			src:  "class Factory {\n\tbuild() {\n\t\treturn class Built {\n\t\t\trun() {}\n\t\t};\n\t}\n}\n",
			symbols: []string{
				"method F::Built.run", "method F::Factory.build",
				"type F::Built", "type F::Factory",
			},
			links: []string{
				"F::Built.run member_of F::Built",
				"F::Factory.build member_of F::Factory",
			},
		},
		{
			name: "unnamed inside a method of another class",
			src:  "class Factory {\n\tbuild() {\n\t\tregister(class extends Command {\n\t\t\trun() {}\n\t\t});\n\t}\n}\n",
			symbols: []string{
				"method F::Factory.build", "type F::Factory",
			},
			links: []string{
				"F::Factory.build member_of F::Factory",
			},
		},
		{
			name:    "unnamed bound to a const",
			src:     "const X = class { run() {} };\n",
			symbols: []string{"variable F::X"},
		},
		{
			name: "unnamed default export",
			src:  "export default class { run() {} }\n",
		},
		{
			name:    "object literal method inside an unnamed class",
			src:     "register(class {\n\trun() { return { stop() {} }; }\n});\n",
			symbols: []string{"function F::stop@2"},
		},
		{
			name:    "named after its const",
			src:     "export const Save = class Save { run() {} };\n",
			symbols: []string{"method F::Save.run", "type F::Save"},
			links:   []string{"F::Save.run member_of F::Save"},
		},
		{
			name: "name already declared in the file",
			src:  "class Save { run() {} }\nregister(class Save { run() {} });\n",
			symbols: []string{
				"method F::Save.run", "method F::Save_L2.run",
				"type F::Save", "type F::Save_L2",
			},
			links: []string{
				"F::Save.run member_of F::Save",
				"F::Save_L2.run member_of F::Save_L2",
			},
		},
		{
			name: "name already held by a const",
			src:  "const Save = observer(class Save { run() {} });\n",
			symbols: []string{
				"method F::Save_L1.run", "type F::Save_L1", "variable F::Save",
			},
			links: []string{"F::Save_L1.run member_of F::Save_L1"},
		},
	}
	for path, extractor := range classExprExtractors() {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				result, err := extractor.Extract(path, []byte(tc.src))
				require.NoError(t, err)
				symbols, links := classExprShape(result)
				assert.Equal(t, inFile(path, tc.symbols), symbols)
				assert.Equal(t, inFile(path, tc.links), links)
			})
		}
	}
}

func inFile(path string, rows []string) []string {
	var out []string
	for _, row := range rows {
		out = append(out, strings.ReplaceAll(row, "F::", path+"::"))
	}
	return out
}

func TestClassExpression_MembersStayOutOfTheOuterClass(t *testing.T) {
	src := []byte(`class Factory {
	build() {
		return class Built {
			@Inject(TOKEN) dep: Dep;
			constructor(@Inject(OTHER) other: Other) {}
		};
	}
}
export const Kept = class Kept {};
`)
	result, err := NewTypeScriptExtractor().Extract("a.ts", src)
	require.NoError(t, err)

	consumers := map[string]bool{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeConsumes {
			consumers[e.From] = true
		}
	}
	assert.Equal(t, map[string]bool{"a.ts::Built": true}, consumers)

	for _, n := range result.Nodes {
		if n.ID == "a.ts::Kept" {
			assert.Equal(t, graph.KindType, n.Kind)
			assert.Equal(t, VisibilityPublic, n.Meta["visibility"])
		}
	}
}

func TestClassExpression_ImplementsStartsAtTheClass(t *testing.T) {
	src := []byte("interface Cmd {}\nregister(class Save implements Cmd {});\n")
	result, err := NewTypeScriptExtractor().Extract("a.ts", src)
	require.NoError(t, err)

	var links []string
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeImplements {
			links = append(links, e.From+" -> "+e.To)
		}
	}
	assert.Equal(t, []string{"a.ts::Save -> unresolved::Cmd"}, links)
	assert.True(t, slices.ContainsFunc(result.Nodes, func(n *graph.Node) bool {
		return n.ID == "a.ts::Save" && n.Kind == graph.KindType
	}))
}
