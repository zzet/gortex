package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestEmacsLispExtractor_Defs(t *testing.T) {
	src := []byte(`;;; my-mode.el -- A sample mode

(require 'cl-lib)
(load "shared-utils")

(defvar my-mode-version "1.0")

(defun my-mode-greet (name)
  "Greet NAME."
  (message "hi %s" name)
  (my-mode-log name))

(defun my-mode-log (x)
  (message "log: %s" x))

(provide 'my-mode)
`)
	e := NewEmacsLispExtractor()
	require.Equal(t, "elisp", e.Language())

	res, err := e.Extract("my-mode.el", src)
	require.NoError(t, err)

	var gotGreet, gotLog, gotVar bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "my-mode-greet":
			gotGreet = true
		case "my-mode-log":
			gotLog = true
		case "my-mode-version":
			gotVar = true
		}
	}
	var gotRequire, gotLoad, gotCall bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::cl-lib" {
			gotRequire = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::shared-utils" {
			gotLoad = true
		}
		if ed.Kind == graph.EdgeCalls && ed.To == "unresolved::my-mode-log" {
			gotCall = true
		}
	}
	assert.True(t, gotGreet)
	assert.True(t, gotLog)
	assert.True(t, gotVar)
	assert.True(t, gotRequire)
	assert.True(t, gotLoad)
	assert.True(t, gotCall)
}

func TestEmacsLispExtractor_EmptyInput(t *testing.T) {
	res, err := NewEmacsLispExtractor().Extract("e.el", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestEmacsLispExtractor_DocstringsAndClLib(t *testing.T) {
	src := []byte(`;;; greet.el --- example (not a call)
;; (require 'ghost)
(defun my-greet (name times)
  "Say hello (to NAME).
The second line starts at the margin, see (my-other)."
  (my-format name ?\( ?\")
  (when times ; (ghost)
    (my-log "x (y)")))

(cl-defun my-fetch (url &key (timeout 3))
  "Fetch URL."
  (my-greet url timeout))
(define-minor-mode my-mode
  "Doc." :lighter " m"
  (my-setup))
(cl-defstruct (my-point (:constructor nil)) x y)
(defvar-local my-cache nil)
(cl-defmethod my-area ((p my-point) &optional scale)
  (my-point-x p))
`)
	res, err := NewEmacsLispExtractor().Extract("greet.el", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	kinds := map[string]graph.NodeKind{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = [2]int{n.StartLine, n.EndLine}
		kinds[n.Name] = n.Kind
	}
	assert.Equal(t, map[string][2]int{
		"my-greet": {3, 8},
		"my-fetch": {10, 12},
		"my-mode":  {13, 15},
		"my-point": {16, 16},
		"my-cache": {17, 17},
		"my-area":  {18, 19},
	}, got)
	assert.Equal(t, graph.KindType, kinds["my-point"])
	assert.Equal(t, graph.KindFunction, kinds["my-mode"])

	callers := map[string]string{}
	for _, ed := range res.Edges {
		if ed.Kind != graph.EdgeDefines {
			callers[ed.To] = ed.From
		}
	}
	assert.Equal(t, map[string]string{
		"unresolved::my-format":  "greet.el::my-greet",
		"unresolved::my-log":     "greet.el::my-greet",
		"unresolved::my-greet":   "greet.el::my-fetch",
		"unresolved::my-setup":   "greet.el::my-mode",
		"unresolved::my-point-x": "greet.el::my-area",
	}, callers)
}

func TestEmacsLispExtractor_NilParametersAndMethods(t *testing.T) {
	src := []byte(`(defun my-init nil
  (let ((x 1)) (my-setup x)))
(cl-defmethod my-area ((s my-square)) (my-side s))
(cl-defmethod my-area :around ((s my-circle)) (my-radius s))
(define-globalized-minor-mode my-global-mode my-mode my-turn-on)
(define-generic-mode my-conf-mode nil nil nil nil nil)
`)
	res, err := NewEmacsLispExtractor().Extract("shapes.el", src)
	require.NoError(t, err)

	calls := map[string]string{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls[ed.To] = ed.From
		}
	}
	delete(calls, "unresolved::x") // a binding of let
	assert.Equal(t, map[string]string{
		"unresolved::my-setup":  "shapes.el::my-init",
		"unresolved::my-side":   "shapes.el::my-area",
		"unresolved::my-radius": "shapes.el::my-area_L4",
	}, calls)
}
