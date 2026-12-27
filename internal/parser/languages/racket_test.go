package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRacketExtractor_Defs(t *testing.T) {
	src := []byte(`#lang racket

(require "utils.rkt")
(require racket/list)

(define-struct point (x y))

(define pi 3.14159)

(define (area r)
  (* pi r r))

(define-syntax (my-if stx) #'stx)
`)
	e := NewRacketExtractor()
	require.Equal(t, "racket", e.Language())

	res, err := e.Extract("geo.rkt", src)
	require.NoError(t, err)

	var gotStruct, gotPi, gotArea, gotSyntax bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "point":
			gotStruct = true
		case "pi":
			gotPi = true
		case "area":
			gotArea = true
		case "my-if":
			gotSyntax = true
		}
	}
	var gotReqFile, gotReqMod bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::utils.rkt" {
			gotReqFile = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::racket/list" {
			gotReqMod = true
		}
	}
	assert.True(t, gotStruct)
	assert.True(t, gotPi)
	assert.True(t, gotArea)
	assert.True(t, gotSyntax)
	assert.True(t, gotReqFile)
	assert.True(t, gotReqMod)
}

func TestRacketExtractor_EmptyInput(t *testing.T) {
	res, err := NewRacketExtractor().Extract("e.rkt", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestRacketExtractor_FormRanges(t *testing.T) {
	src := []byte(`#lang racket/base
; (define (ghost x) x)
#| (define (ghost2) 1) |#
(struct point (x y) #:transparent)
(define (area p)
  (let ([x (point-x p)] [c #\(])
    (printf "area ( ~a" x)
    (* x x)))

(define ((curried a) b)
  (+ a b))
(define-syntax-rule (swap! a b)
  (let ([t a])
    (set! a b)))
(define table
  (hash 'a 1
        'b 2))
`)
	res, err := NewRacketExtractor().Extract("shapes.rkt", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"point":   {4, 4},
		"area":    {5, 8},
		"curried": {10, 11},
		"swap!":   {12, 14},
		"table":   {15, 17},
	}, got)
}

func TestRacketExtractor_RequireForms(t *testing.T) {
	src := []byte(`#lang racket/base
(require racket/list "util.rkt" (only-in racket/string string-join)
         (prefix-in s: "shapes.rkt")
         (for-syntax racket/base syntax/parse)
         (submod ".." test))
; (require "ghost.rkt")
`)
	res, err := NewRacketExtractor().Extract("main.rkt", src)
	require.NoError(t, err)

	got := map[string]int{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got[ed.To] = ed.Line
		}
	}
	assert.Equal(t, map[string]int{
		"unresolved::import::racket/list":   2,
		"unresolved::import::util.rkt":      2,
		"unresolved::import::racket/string": 2,
		"unresolved::import::shapes.rkt":    3,
		"unresolved::import::racket/base":   4,
		"unresolved::import::syntax/parse":  4,
	}, got)
}

func TestRacketExtractor_ExportsAndText(t *testing.T) {
	src := []byte(`#lang racket/base
(provide (contract-out (struct point ([x real?] [y real?]))) area)
(module shapes racket/base
  #;(define (old)
      body)
  (define usage #<<END
He said "hi (define (ghost) 1)
END
    )
  (define (area p) p))
(struct point (x y)
  #:transparent)
(require 'shapes (only-in 'shapes area) racket/list)
`)
	res, err := NewRacketExtractor().Extract("shapes.rkt", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"shapes": {3, 10},
		"usage":  {6, 9},
		"area":   {10, 10},
		"point":  {11, 12},
	}, got)

	var imports []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			imports = append(imports, ed.To)
		}
	}
	assert.Equal(t, []string{"unresolved::import::racket/list"}, imports)
}

func TestRacketExtractor_ScribbleProse(t *testing.T) {
	src := []byte(`#lang scribble/manual
A 5" disk.
@(define (twice x)
   (* 2 x))
A 3" disk.
`)
	res, err := NewRacketExtractor().Extract("disks.scrbl", src)
	require.NoError(t, err)
	require.Len(t, res.Nodes, 2)
	assert.Equal(t, "twice", res.Nodes[1].Name)
	assert.Equal(t, 4, res.Nodes[1].EndLine)
}
