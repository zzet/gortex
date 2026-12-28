package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Emacs Lisp. Definitions are S-expressions; we grab the common `def*`
// forms and module-level `require` / `load` / `provide`. Call sites
// are any `(name ...)` inside a `defun` body; the extractor filters
// against a keyword list to reduce noise. Strings and comments are blanked
// out first: a docstring can hold parentheses, and its lines start at any column.
var (
	elispDefRe     = regexp.MustCompile(`\((?:cl-)?def(?:un|macro|subst|generic|method|advice)\*?\s+([\w:*/+<>?!=.-]+)`)
	elispModeRe    = regexp.MustCompile(`\(define-(?:minor|globalized-minor|derived|generic)-mode\s+([\w:*/+<>?!=.-]+)`)
	elispStructRe  = regexp.MustCompile(`\((?:cl-defstruct|defstruct|defclass)\s+\(?([\w:*/+<>?!=.-]+)`)
	elispVarRe     = regexp.MustCompile(`\(def(?:var|var-local|const|custom|face|group)\s+([\w:*/+<>?!=.-]+)`)
	elispRequireRe = regexp.MustCompile(`\(require\s+'([\w:*/+<>?!=.-]+)`)
	elispLoadRe    = regexp.MustCompile(`\(load(?:-file|-library)?\s+"([^"]+)"`)
	elispCallRe    = regexp.MustCompile(`\(([\w:*/+<>?!=.-]+)`)
)

// EmacsLispExtractor extracts Emacs Lisp source using regex.
type EmacsLispExtractor struct{}

func NewEmacsLispExtractor() *EmacsLispExtractor { return &EmacsLispExtractor{} }

func (e *EmacsLispExtractor) Language() string { return "elisp" }
func (e *EmacsLispExtractor) Extensions() []string {
	return []string{".el", ".elc"}
}

func (e *EmacsLispExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	code := blankElispText(src)
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "elisp",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if kind == graph.KindFunction {
			// The methods of a generic function share its name.
			var ok bool
			if id, ok = disambiguateID(seen, id, start); !ok {
				return
			}
		} else if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "elisp",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	calls := bytes.Clone(code) // without the parameter lists, which are no calls
	for _, m := range elispDefRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		if open := elispParameters(code, m[1]); open >= 0 {
			for i, end := open, elispFormEnd(code, open); i < end; i++ {
				if calls[i] != '\n' {
					calls[i] = ' '
				}
			}
		}
		add(name, graph.KindFunction, line, lineAt(src, elispFormEnd(code, m[0])))
	}
	for _, m := range elispModeRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, lineAt(src, elispFormEnd(code, m[0])))
	}
	for _, m := range elispStructRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindType, line, lineAt(src, elispFormEnd(code, m[0])))
	}
	for _, m := range elispVarRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindVariable, line, line)
	}

	for _, m := range elispRequireRe.FindAllSubmatchIndex(code, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range elispLoadRe.FindAllSubmatchIndex(src, -1) {
		if code[m[0]] != '(' {
			continue // in a comment or a string
		}
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	callerNames := make(map[string]string, len(result.Nodes))
	for _, n := range result.Nodes {
		callerNames[n.ID] = n.Name
	}
	for _, m := range elispCallRe.FindAllSubmatchIndex(calls, -1) {
		name := string(src[m[2]:m[3]])
		if isElispKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || callerNames[callerID] == name {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// blankElispText replaces the text of comments, strings and character literals
// with spaces, so that offsets and line numbers stay as they are.
func blankElispText(src []byte) []byte {
	out := []byte(string(src))
	blank := func(from, to int) {
		for i := from; i < to && i < len(out); i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++ // an escaped character of a symbol
		case '?':
			// `?(` and `?\"` are characters. In `null?` the mark belongs to the name.
			if i > 0 && strings.IndexByte(" \t\r\n()[]'`,", src[i-1]) < 0 {
				continue
			}
			end := i + 2
			if i+1 < len(src) && src[i+1] == '\\' {
				end = i + 3
			}
			blank(i, end)
			i = end - 1
		case ';':
			end := i
			for end < len(src) && src[end] != '\n' {
				end++
			}
			blank(i, end)
			i = end
		case '"':
			end := i + 1
			for end < len(src) && src[end] != '"' {
				if src[end] == '\\' {
					end++
				}
				end++
			}
			blank(i, end+1)
			i = end
		}
	}
	return out
}

// elispParameters returns the offset of the parameter list behind the name of a
// definition, or -1 when it is written `nil`. The qualifiers of a method, such as
// `:around`, come before it.
func elispParameters(code []byte, pos int) int {
	for pos < len(code) {
		switch c := code[pos]; {
		case c == '(':
			return pos
		case strings.IndexByte(" \t\r\n", c) >= 0:
			pos++
		case c == ':':
			for pos < len(code) && strings.IndexByte(" \t\r\n()", code[pos]) < 0 {
				pos++
			}
		default:
			return -1
		}
	}
	return -1
}

// elispFormEnd returns the offset of the parenthesis that closes the form that
// opens at start, or start when nothing closes it.
func elispFormEnd(code []byte, start int) int {
	depth := 0
	for i := start; i < len(code); i++ {
		switch code[i] {
		case '\\':
			i++
		case '(', '[':
			depth++
		case ')', ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return start
}

func isElispKeyword(s string) bool {
	switch s {
	case "if", "when", "unless", "cond", "and", "or", "not", "let", "let*",
		"letrec", "progn", "prog1", "prog2", "lambda", "function", "quote",
		"setq", "setf", "save-excursion", "save-restriction", "while", "dolist",
		"dotimes", "defun", "defmacro", "defvar", "defconst", "defcustom",
		"defface", "defgroup", "defvar-local", "defsubst", "defadvice", "defclass",
		"cl-defun", "cl-defmacro", "cl-defsubst", "cl-defgeneric", "cl-defmethod",
		"cl-defstruct", "defun*", "defmacro*", "defsubst*", "defgeneric", "defmethod", "defstruct",
		"define-minor-mode", "define-globalized-minor-mode", "define-derived-mode", "define-generic-mode", "require", "provide", "load", "t", "nil":
		return true
	}
	return false
}

var _ parser.Extractor = (*EmacsLispExtractor)(nil)
