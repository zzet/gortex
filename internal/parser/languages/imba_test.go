package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

const imbaDeclarations = `# Display a value.
export def display(value)
    const localOnly = value
    return escape(value)
export class User < Model
    prop name = 'Ada'
    get label
        name
    def say text
        console.log(text)
        display text
        refresh!
tag my-panel < div
    def render
        <self> <user-card>
mixin Focusable
    def focus
        activate()
const f = do(x)
    display(x)
`

func BenchmarkImbaExtractor(b *testing.B) {
	e := NewImbaExtractor()
	src := []byte(imbaDeclarations)
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.Extract("panel.imba", src); err != nil {
			b.Fatal(err)
		}
	}
}

func TestImbaDeclarations(t *testing.T) {
	res, err := NewImbaExtractor().Extract("panel.imba", []byte(imbaDeclarations))
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	require.Len(t, nodes, len(res.Nodes))
	for name, kind := range map[string]graph.NodeKind{
		"display": graph.KindFunction, "User": graph.KindType, "User.name": graph.KindField,
		"User.label": graph.KindMethod, "User.say": graph.KindMethod,
		"my-panel": graph.KindType, "my-panel.render": graph.KindMethod,
		"Focusable": graph.KindType, "Focusable.focus": graph.KindMethod, "f": graph.KindFunction,
	} {
		id := "panel.imba::" + name
		require.Contains(t, nodes, id)
		assert.Equal(t, kind, nodes[id].Kind, id)
		assert.Equal(t, "imba", nodes[id].Language)
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeDefines, "panel.imba", id), id)
	}
	exports, _ := nodes["panel.imba"].Meta[graph.JSLocalExportsMeta].(string)
	assert.Equal(t, "display", graph.JSBinding(exports, "display"))
	assert.Equal(t, "User", graph.JSBinding(exports, "User"))
	assert.Empty(t, graph.JSBinding(exports, "f"))
	assert.NotContains(t, nodes, "panel.imba::localOnly")
	assert.Equal(t, "Display a value.", nodes["panel.imba::display"].Meta["doc"])
	assert.Equal(t, true, nodes["panel.imba::display"].Meta["exported"])
	assert.Equal(t, "def display(value)", nodes["panel.imba::display"].Meta["signature"])
	assert.Equal(t, "tag", nodes["panel.imba::my-panel"].Meta["type_kind"])
	assert.Equal(t, "mixin", nodes["panel.imba::Focusable"].Meta["type_kind"])
	assert.Equal(t, "User", nodes["panel.imba::User.say"].Meta["receiver"])
	assert.Equal(t, 9, nodes["panel.imba::User.say"].StartLine)
	assert.Equal(t, 12, nodes["panel.imba::User.say"].EndLine)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeExtends, "panel.imba::User", "unresolved::Model"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeMemberOf, "panel.imba::my-panel.render", "panel.imba::my-panel"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeInstantiates, "panel.imba::my-panel.render", "unresolved::user-card"))
	for _, target := range []string{"*.log", "display", "refresh"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "panel.imba::User.say", "unresolved::"+target), target)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "panel.imba::f", "unresolved::display"))
}

func TestImbaDefaultExport(t *testing.T) {
	res, err := NewImbaExtractor().Extract("viewer.imba2", []byte("export default def display(x)\n  return x\n"))
	require.NoError(t, err)
	assert.Equal(t, "display", res.Nodes[0].Meta[graph.DefaultExportMeta])
}

func TestImbaImportsAndVariables(t *testing.T) {
	res, err := NewImbaExtractor().Extract("viewer.imba", []byte(`import {validProfiles as valid} from './profile.js'
import path from 'node:path'
# import item from './fake'
export const options = {}
let selected = 'def fake'
def render(value)
	return valid(value)
def make
	return new Panel()
`))
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	require.Contains(t, nodes, "viewer.imba::options")
	require.Contains(t, nodes, "viewer.imba::selected")
	assert.Equal(t, graph.KindConstant, nodes["viewer.imba::options"].Kind)
	assert.Equal(t, true, nodes["viewer.imba::options"].Meta["exported"])
	assert.Equal(t, graph.KindVariable, nodes["viewer.imba::selected"].Kind)
	assert.NotContains(t, nodes, "viewer.imba::fake")
	assert.Len(t, edgesOfKind(res.Edges, graph.EdgeImports), 3)
	for _, spec := range []string{"./profile.js", "./profile.js::validProfiles", "node:path"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeImports, "viewer.imba", "unresolved::import::"+spec), spec)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "viewer.imba::render", "unresolved::valid"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeInstantiates, "viewer.imba::make", "unresolved::Panel"))
}

func TestImbaRangesAndMixedObjectSeparators(t *testing.T) {
	src := []byte("import test from 'node:test'\nconst item = {\n\ttag, dataset: {}, attrs: {},\n\tchildren: []\n}\nfor i in [0...100]\n\trender(i)\ndef after\n\tdone()\n")
	e := NewImbaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	assert.False(t, tree.RootNode().HasError())
	res, err := e.Extract("preview.test.imba", src)
	require.NoError(t, err)
	assert.Equal(t, "node-test", res.Nodes[0].Meta["test_runner"])
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "preview.test.imba::after", "unresolved::done"))
}

func TestImbaIndentationState(t *testing.T) {
	// Tree-sitter restores the scanner state between tokens. Check both
	// calls within a block and the caller after returning to column zero.
	for _, tc := range []struct{ name, indent, newline string }{
		{"CRLF with spaces", "    ", "\r\n"},
		{"CRLF with tabs", "\t", "\r\n"},
		{"256 columns", strings.Repeat("\t", 32), "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(strings.Join([]string{
				"def display(value)",
				tc.indent + "console.log(value)",
				tc.indent + "return escape(value)",
				"",
				"export def next",
				tc.indent + "display(42)",
				"",
			}, tc.newline))
			e := NewImbaExtractor()
			tree, err := parser.ParseFile(src, e.lang)
			require.NoError(t, err)
			defer tree.Close()
			require.False(t, tree.RootNode().HasError())
			res, err := e.Extract("tab.imba", src)
			require.NoError(t, err)
			assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "tab.imba::display", "unresolved::escape"))
			assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "tab.imba::next", "unresolved::display"))
		})
	}
}

func TestImbaCRLFKeepsCallbacksAndInterpolation(t *testing.T) {
	// A raw argument token can consume "do" before CRLF without causing
	// a parse error. Verify node identity as well as successful parsing.
	const src = "spec.it \"counter\" do\n\tincr()\n" +
		"def info(name)\n\tconst desc = \"\"\"\n\tWelcome {name}\n\n\tAgain\n\t\"\"\"\n\treturn desc\n"
	e := NewImbaExtractor()
	parse := func(code string) string {
		t.Helper()
		tree, err := parser.ParseFile([]byte(code), e.lang)
		require.NoError(t, err)
		defer tree.Close()
		require.False(t, tree.RootNode().HasError())
		return tree.RootNode().String()
	}
	want := parse(src)
	require.Contains(t, want, "parenless_do_statement")
	require.Contains(t, want, "string_interpolation")
	require.Equal(t, want, parse(strings.ReplaceAll(src, "\n", "\r\n")))
}

func TestImbaNestedBlocksAndContinuations(t *testing.T) {
	src := []byte(`def convert(items)
    const rows = items.map(do(item)
        const [name, id] = item.split(',')
        { name, id: Number(id) })
    const href = new URL('page', base).href
    const opts = {
        stderr: do(bytes) if bytes then collect(bytes)
        preRun: [
            do(mod)
                init(mod)
        ]
    }
    count++ if ready
    if rows?.length != 0
        start!
    else
        pause!
    return header() +
        body() +
        footer()
def after
    return finish()
`)
	e := NewImbaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	require.False(t, tree.RootNode().HasError())
	res, err := e.Extract("blocks.imba", src)
	require.NoError(t, err)
	for _, target := range []string{"*.split", "collect", "init", "start", "pause", "header", "body", "footer"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "blocks.imba::convert", "unresolved::"+target), target)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeInstantiates, "blocks.imba::convert", "unresolved::URL"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "blocks.imba::after", "unresolved::finish"))
}

func TestImbaTagsKeepBindingsAndCalls(t *testing.T) {
	src := []byte(`tag preview-pane
    def render
        <self>
            <div.title> Preview title
            <p>Showing {visibleRows().length} matches. <a href={root + '/next'}>More</a>
            <section><strong>123</strong><span>Today</span>
            <button @click={active = true}> Show again
            if selected.page
                <user-card> showRow(selected)
            <div> title or fallback
            <div> item if active
            <li> for item in rows
                display(item)
def ready
    return check()
`)
	e := NewImbaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	require.False(t, tree.RootNode().HasError())
	res, err := e.Extract("tags.imba", src)
	require.NoError(t, err)
	for _, target := range []string{"visibleRows", "showRow", "display"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "tags.imba::preview-pane.render", "unresolved::"+target), target)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "tags.imba::ready", "unresolved::check"))
}

func TestImbaRegistryAndRecovery(t *testing.T) {
	reg := parser.NewRegistry()
	RegisterAll(reg)
	for _, tc := range []struct{ path, lang, broken string }{
		{"app.imba", "imba", "def keep\n\tok()\ndef broken(\n"},
		{"app.imba2", "imba", "def keep\n\tok()\ndef broken(\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			lang, ok := reg.DetectLanguage(tc.path)
			require.True(t, ok)
			assert.Equal(t, tc.lang, lang)
			lang, ok = reg.DetectLanguageContent("tool", []byte("#!/usr/bin/env "+tc.lang+"\n"))
			require.True(t, ok)
			assert.Equal(t, tc.lang, lang)
			e, ok := reg.GetByLanguage(tc.lang)
			require.True(t, ok)
			empty, err := e.Extract(tc.path, nil)
			require.NoError(t, err)
			assert.True(t, empty.ParseChecked)
			assert.Zero(t, empty.ParseErrors)
			require.Len(t, empty.Nodes, 1)
			assert.Equal(t, graph.KindFile, empty.Nodes[0].Kind)
			res, err := e.Extract(tc.path, []byte(tc.broken))
			require.NoError(t, err)
			assert.True(t, res.ParseChecked)
			assert.Positive(t, res.ParseErrors)
			assert.Contains(t, nodesByID(res.Nodes), tc.path+"::keep")
		})
	}
}

func TestImbaAliasedExportsAndForwardTags(t *testing.T) {
	res, err := NewImbaExtractor().Extract("panel.imba", []byte(`def draw
    <widget>
    <div>
class User
mixin Active
tag widget
export {User as PublicUser, widget as Widget, Active as Act, missing as Gone}
`))
	require.NoError(t, err)
	exports, _ := res.Nodes[0].Meta[graph.JSLocalExportsMeta].(string)
	for alias, name := range map[string]string{"PublicUser": "User", "Widget": "widget", "Act": "Active", "Gone": ""} {
		assert.Equal(t, name, graph.JSBinding(exports, alias), alias)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeInstantiates, "panel.imba::draw", "unresolved::widget"))
	assert.False(t, hasEdgeBetween(res.Edges, graph.EdgeInstantiates, "panel.imba::draw", "unresolved::div"))
}

func TestImbaTypedNameAndPropertyCalls(t *testing.T) {
	src := []byte(`def format\String(value)
    let saved = @save(value)
    return normalize(saved)
export {format as convert}
`)
	res, err := NewImbaExtractor().Extract("typed.imba", src)
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	fn := "typed.imba::format"
	require.Contains(t, nodes, fn)
	assert.Equal(t, `def format\String(value)`, nodes[fn].Meta["signature"])
	exports, _ := res.Nodes[0].Meta[graph.JSLocalExportsMeta].(string)
	assert.Equal(t, "format", graph.JSBinding(exports, "convert"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, fn, "unresolved::normalize"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, fn, "unresolved::*.save"))
	for _, edge := range edgesOfKind(res.Edges, graph.EdgeCalls) {
		if edge.To == "unresolved::*.save" {
			assert.Equal(t, "self", edge.Meta["receiver"])
		}
	}
}

func TestImbaLexicalBindings(t *testing.T) {
	src := []byte(`import {work} from './worker'
def normal
    work()
    require('./real')
def run(work, require)
    work()
    require('./hidden')
def typed(work\Function)
    work()
def localWork
    const work = factory()
    work()
const callback = do(work, require)
    work()
    require('./not-a-module')
const nested = do(x)
    let work = x
    work()
`)
	res, err := NewImbaExtractor().Extract("app.imba", src)
	require.NoError(t, err)
	calls := map[string]any{}
	for _, edge := range res.Edges {
		if edge.Kind == graph.EdgeImports {
			assert.NotContains(t, edge.To, "hidden")
			assert.NotContains(t, edge.To, "not-a-module")
		}
		if edge.Kind == graph.EdgeCalls && (edge.To == "unresolved::work" || edge.To == "unresolved::require") {
			calls[strings.TrimPrefix(edge.From, "app.imba::")+"."+strings.TrimPrefix(edge.To, "unresolved::")] = edge.Meta[graph.JSLexicalBindingMeta]
		}
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeImports, "app.imba", "unresolved::import::./real"))
	assert.Equal(t, map[string]any{
		"normal.work":      nil,
		"run.work":         graph.JSPendingParameter,
		"run.require":      graph.JSPendingParameter,
		"typed.work":       graph.JSPendingParameter,
		"localWork.work":   graph.JSLexicalLocal,
		"callback.work":    graph.JSPendingParameter,
		"callback.require": graph.JSPendingParameter,
		"nested.work":      graph.JSLexicalLocal,
	}, calls)
}

func TestImbaSelfCallsAndDecorators(t *testing.T) {
	src := []byte(`class Store
    field @ref(Other)
    def run(value)
        @save(value)
        @flush!
        return @load(value)
`)
	e := NewImbaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	require.False(t, tree.RootNode().HasError())
	res, err := e.Extract("store.imba", src)
	require.NoError(t, err)
	calls := edgesOfKind(res.Edges, graph.EdgeCalls)
	require.Len(t, calls, 3)
	for i, target := range []string{"save", "flush", "load"} {
		assert.Equal(t, "store.imba::Store.run", calls[i].From)
		assert.Equal(t, "unresolved::*."+target, calls[i].To)
		assert.Equal(t, "self", calls[i].Meta["receiver"])
	}
}
