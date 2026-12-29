package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestVimExtractor_FunctionsAndLet(t *testing.T) {
	src := []byte(`source ~/.vim/plugins.vim
let g:plugin_name = 'gortex'

function! s:setup()
  let l:flags = 'rnw'
endfunction

function g:MyPlugin#init()
  call s:setup()
endfunction

command! -nargs=1 Greet echo "hi"
`)
	e := NewVimExtractor()
	require.Equal(t, "vim", e.Language())

	res, err := e.Extract("plugin.vim", src)
	require.NoError(t, err)

	var gotSetup, gotInit, gotVar, gotCmd bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "setup":
			gotSetup = true
		case "MyPlugin#init":
			gotInit = true
		case "plugin_name":
			gotVar = true
		case "Greet":
			gotCmd = true
		}
	}
	var gotSource bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::~/.vim/plugins.vim" {
			gotSource = true
		}
	}
	assert.True(t, gotSetup)
	assert.True(t, gotInit)
	assert.True(t, gotVar)
	assert.True(t, gotCmd)
	assert.True(t, gotSource)
}

func TestVimExtractor_EmptyInput(t *testing.T) {
	res, err := NewVimExtractor().Extract("e.vim", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestVimExtractor_CallsAndLocals(t *testing.T) {
	src := []byte(`" call Ghost()

function! s:setup(x) abort
  let l:flags = 'rnw'
  let count = 1
  let s:done = 1
  let g:foo_loaded = 1
  call foo#bar#Run(a:x, "Ghost()") " Ghost()
  if strlen(a:x) && s:check(1) | call <SID>reset() | endif
  let l:n = l:Done(1) + Helper('it''s Ghost()') + self.other(2)
endfunction

function! foo#bar#Run(x)
  call s:obj.go()
endfunction
function! s:obj.go() dict
endfunction
let top = 1
`)
	res, err := NewVimExtractor().Extract("plugin.vim", src)
	require.NoError(t, err)

	got := map[string]int{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = n.StartLine
	}
	assert.Equal(t, map[string]int{
		"setup": 3, "foo#bar#Run": 13, "obj.go": 16,
		"done": 6, "foo_loaded": 7, "top": 18,
	}, got)

	callers := map[string]string{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			callers[ed.To] = ed.From
		}
	}
	assert.Equal(t, map[string]string{
		"unresolved::foo#bar#Run": "plugin.vim::setup",
		"unresolved::check":       "plugin.vim::setup",
		"unresolved::reset":       "plugin.vim::setup",
		"unresolved::Helper":      "plugin.vim::setup",
		"unresolved::obj.go":      "plugin.vim::foo#bar#Run",
	}, callers)
}

func TestVimExtractor_FunctionEnds(t *testing.T) {
	for _, end := range []string{"endf", "endfu", "endfun", "endfunc", "endfunct", "endfunction"} {
		src := []byte("func s:run()\n  let count = 1\n  call s:go()\n" + end + "\nlet top = 1\n")
		res, err := NewVimExtractor().Extract("run.vim", src)
		require.NoError(t, err)
		require.Len(t, res.Nodes, 3, end)
		assert.Equal(t, 4, res.Nodes[1].EndLine, end)
		assert.Equal(t, "top", res.Nodes[2].Name, end)
	}
}

func TestVimExtractor_CallsWithoutBlanks(t *testing.T) {
	src := []byte(`function! Join(a)
  return 'x'.s:name().a:a..s:suffix()..Upper(1).a:a.Method()
endfunction
function! Both(x)
  return a:x&&s:valid()&&Known(2)
endfunction
`)
	res, err := NewVimExtractor().Extract("join.vim", src)
	require.NoError(t, err)
	var calls []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, ed.To)
		}
	}
	assert.Equal(t, []string{
		"unresolved::name", "unresolved::suffix", "unresolved::Upper",
		"unresolved::valid", "unresolved::Known",
	}, calls)
}
