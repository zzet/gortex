package languages

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAssemblyExtractor_NASMStyle(t *testing.T) {
	src := []byte(`%include "macros.inc"
global _start
extern printf

section .text
_start:
    mov rax, 1
    call print_hello
    ret

print_hello:
    lea rdi, [msg]
    call printf
    ret

section .data
msg: db "hi", 0
`)
	e := NewAssemblyExtractor()
	require.Equal(t, "assembly", e.Language())

	res, err := e.Extract("hello.asm", src)
	require.NoError(t, err)

	funcs := 0
	imports := 0
	calls := 0
	var startNode *graph.Node
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			funcs++
			if n.Name == "_start" {
				startNode = n
			}
		}
	}
	for _, ed := range res.Edges {
		switch ed.Kind {
		case graph.EdgeImports:
			imports++
		case graph.EdgeCalls:
			calls++
		}
	}

	assert.GreaterOrEqual(t, funcs, 2, "_start + print_hello")
	assert.GreaterOrEqual(t, imports, 2, "%include + extern printf")
	assert.GreaterOrEqual(t, calls, 2)
	require.NotNil(t, startNode)
	assert.True(t, startNode.Meta["global"] == true, "_start should be marked global")
}

func TestAssemblyExtractor_GASStyle(t *testing.T) {
	src := []byte(`.include "defs.s"
.globl main
.extern puts

.text
main:
    pushq %rbp
    call greet
    xorl %eax, %eax
    popq %rbp
    ret

greet:
    leaq msg(%rip), %rdi
    call puts
    ret

.data
msg:
    .asciz "hi"
`)
	res, err := NewAssemblyExtractor().Extract("g.s", src)
	require.NoError(t, err)
	funcs, calls, imports := 0, 0, 0
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			funcs++
		}
	}
	for _, e := range res.Edges {
		switch e.Kind {
		case graph.EdgeCalls:
			calls++
		case graph.EdgeImports:
			imports++
		}
	}
	assert.GreaterOrEqual(t, funcs, 2)
	assert.GreaterOrEqual(t, calls, 2)
	assert.GreaterOrEqual(t, imports, 2)
}

func TestAssemblyExtractor_ARM(t *testing.T) {
	src := []byte(`.global main
main:
    bl helper
    bx lr

helper:
    bx lr
`)
	res, err := NewAssemblyExtractor().Extract("a.S", src)
	require.NoError(t, err)

	calls := 0
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls {
			calls++
		}
	}
	assert.GreaterOrEqual(t, calls, 1, "bl helper must produce a call edge")
}

func TestAssemblyExtractor_EmptyInput(t *testing.T) {
	res, err := NewAssemblyExtractor().Extract("empty.asm", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// asmLinks returns the edges of one kind as "from -> to@line".
func asmLinks(t *testing.T, src string, kind graph.EdgeKind) []string {
	t.Helper()
	res, err := NewAssemblyExtractor().Extract("f.S", []byte(src))
	require.NoError(t, err)
	var links []string
	for _, ed := range res.Edges {
		if ed.Kind == kind {
			links = append(links, fmt.Sprintf("%s -> %s@%d", ed.From, ed.To, ed.Line))
		}
	}
	return links
}

func TestAssemblyExtractor_CallLine(t *testing.T) {
	assert.Equal(t, []string{
		"f.S::main -> unresolved::first@3",
		"f.S::main -> unresolved::second@6",
		"f.S::next -> unresolved::third@8",
		"f.S::next -> unresolved::fourth@9",
	}, asmLinks(t, `main:

	call first

	nop
	call second

next:	call third
1:	call fourth
`, graph.EdgeCalls))
}

func TestAssemblyExtractor_CallThroughPLT(t *testing.T) {
	assert.Equal(t, []string{
		"f.S::main -> unresolved::puts@2",
		"f.S::main -> unresolved::helper@3",
		"f.S::main -> unresolved::_Sleep@4@4",
	}, asmLinks(t, `main:
	call puts@PLT
	bl helper@notoc
	call _Sleep@4
`, graph.EdgeCalls))
}

func TestAssemblyExtractor_BlockComments(t *testing.T) {
	src := `/*
old:
	call unused
*/
main:	# see src/*.S
	call one /* not
	call two
	*/ ; call it
	.ascii "/*"
	call three
	.ascii "*/"
`
	assert.Equal(t, []string{
		"f.S::main -> unresolved::one@6",
		"f.S::main -> unresolved::three@10",
	}, asmLinks(t, src, graph.EdgeCalls))
	assert.Equal(t, []string{"f.S -> f.S::main@5"}, asmLinks(t, src, graph.EdgeDefines))
}

func TestAssemblyExtractor_BlockCommentOpenerInLineComment(t *testing.T) {
	src := `main:	@ see arch/*/entry.S
	call one
	mov r0, r1 @see arch/*/entry.S
	call two
	mov r0, r1 #see arch/*/entry.S
	call three
	mov r0, #4 /*
	call unused
	*/
	call four@PLT /*
	call unused
	*/
`
	assert.Equal(t, []string{
		"f.S::main -> unresolved::one@2",
		"f.S::main -> unresolved::two@4",
		"f.S::main -> unresolved::three@6",
		"f.S::main -> unresolved::four@10",
	}, asmLinks(t, src, graph.EdgeCalls))
}

func TestAssemblyExtractor_NameLists(t *testing.T) {
	src := `global main:function, helper ; and, more
extern printf, puts:proc, _exit
main:
helper:
other:
`
	assert.Equal(t, []string{
		"f.S -> unresolved::printf@2",
		"f.S -> unresolved::puts@2",
		"f.S -> unresolved::_exit@2",
	}, asmLinks(t, src, graph.EdgeImports))

	res, err := NewAssemblyExtractor().Extract("f.asm", []byte(src))
	require.NoError(t, err)
	var global []string
	for _, n := range res.Nodes {
		if n.Meta["global"] == true {
			global = append(global, n.Name)
		}
	}
	assert.Equal(t, []string{"main", "helper"}, global)
}
