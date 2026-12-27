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
