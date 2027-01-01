package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Nix is a lazy functional expression language. The common shapes
// Gortex extracts are attribute bindings at the top level of an
// attrset (`name = expr;`), lambda-bound names inside bindings
// (`name = { a, b }: expr;` → a one-arg function), and imports
// (`import ./path`, `fetchurl { ... }`, `builtins.fetchTarball`).
//
// Call-site resolution in Nix is ambiguous because function
// application is juxtaposition (`f x`), so we punt on calls in v1
// and only record definition + import structure.
var (
	// The character after `=` tells a binding from the comparison `a == b`.
	nixBindingRe = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_][\w-]*)\s*=(?:[^=]|$)`)
	nixLambdaRe  = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_][\w-]*)\s*=\s*(?:\{[^}]*\}\s*:|[A-Za-z_][\w-]*\s*:)`)
	// Two capture groups: "quoted", relative path, or <angle>. Exactly one
	// of them will match per import occurrence; the handler picks
	// whichever is non-empty.
	nixImportRe = regexp.MustCompile(`\b(?:import|builtins\.fetchTarball|fetchurl|fetchGit|fetchFromGitHub)\s+(?:\(\s*)?(?:"([^"]+)"|(\.?\./[^;\s)]+)|<([^>]+)>)`)
	nixWithRe   = regexp.MustCompile(`(?m)\bwith\s+(\w[\w.]*)\s*;`)
	nixPkgRefRe = regexp.MustCompile(`(?m)\b(?:inherit\s*\(\s*)(\w[\w.]*)\s*\)`)
)

// NixExtractor extracts Nix expressions using regex.
type NixExtractor struct{}

func NewNixExtractor() *NixExtractor { return &NixExtractor{} }

func (e *NixExtractor) Language() string     { return "nix" }
func (e *NixExtractor) Extensions() []string { return []string{".nix"} }

func (e *NixExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	// Read the structure from text without comments and string contents. A
	// build script in a string assigns variables too (`FOO=bar`), and those
	// are no bindings. Offsets and lines are the same as in src.
	code := nixMaskText(src)
	lines := strings.Split(string(code), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "nix",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	lambdaLines := map[int]bool{}

	// First pass: lambda-bound attribute names — treat as functions.
	for _, m := range nixLambdaRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		if isNixKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
		id := filePath + "::" + name
		lambdaLines[line] = true
		if seen[id] {
			continue
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindFunction, Name: name,
			FilePath: filePath, StartLine: line, EndLine: findBlockEnd(lines, line),
			Language: "nix",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: line,
		})
	}

	// Second pass: plain attribute bindings that weren't matched as lambdas.
	for _, m := range nixBindingRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		if isNixKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
		if lambdaLines[line] {
			continue
		}
		id := filePath + "::" + name
		if seen[id] {
			continue
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindVariable, Name: name,
			FilePath: filePath, StartLine: line, EndLine: line,
			Language: "nix",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: line,
		})
	}

	// Imports — `import "path"` / `import ./path` / `import <nixpkgs>` /
	// fetch* variants. The regex has three mutually-exclusive capture
	// groups (quoted, relative path, angle-bracketed); whichever is
	// non-empty is the target. Its text comes from src, since the
	// contents of strings are blank in code.
	for _, m := range nixImportRe.FindAllSubmatchIndex(code, -1) {
		var target string
		for _, g := range []struct{ s, e int }{
			{m[2], m[3]},
			{m[4], m[5]},
			{m[6], m[7]},
		} {
			if g.s >= 0 && g.e > g.s {
				target = string(src[g.s:g.e])
				break
			}
		}
		if target == "" {
			continue
		}
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + target,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	// `with pkgs;` as implicit import reference.
	for _, m := range nixWithRe.FindAllSubmatchIndex(code, -1) {
		target := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::" + target,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	// `inherit (pkgs) name` — track the source alias.
	for _, m := range nixPkgRefRe.FindAllSubmatchIndex(code, -1) {
		target := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::" + target,
			Kind: graph.EdgeReferences, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// nixMaskText returns a copy of src in which comments and the contents of
// strings are spaces. Line breaks, quotes and the code in `${...}` stay.
func nixMaskText(src []byte) []byte {
	out := append([]byte(nil), src...)
	blank := func(from, to int) int {
		to = min(to, len(out))
		for i := from; i < to; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
		return to
	}
	at := func(i int, s string) bool { return bytes.HasPrefix(src[i:], []byte(s)) }

	// quote is 0 in code, '"' in a "string" and '\'' in an ''indented string''.
	// depth counts the open braces of code inside `${...}`.
	type frame struct {
		quote byte
		depth int
	}
	stack := []frame{{}}
	for i := 0; i < len(src); {
		top := &stack[len(stack)-1]
		switch top.quote {
		case 0:
			switch {
			case src[i] == '#':
				end := bytes.IndexByte(src[i:], '\n')
				if end < 0 {
					end = len(src) - i
				}
				i = blank(i, i+end)
			case at(i, "/*"):
				end := bytes.Index(src[i+2:], []byte("*/"))
				if end < 0 {
					end = len(src)
				}
				i = blank(i, i+2+end+2)
			case src[i] == '"':
				stack = append(stack, frame{quote: '"'})
				i++
			case src[i] == '\'':
				// A name can end in primes: x'' is a name, no string.
				if at(i, "''") && (i == 0 || !isNixNameByte(src[i-1])) {
					stack = append(stack, frame{quote: '\''})
					i++
				}
				i++
			case src[i] == '{':
				top.depth++
				i++
			case src[i] == '}':
				if top.depth > 0 {
					top.depth--
				} else if len(stack) > 1 {
					stack = stack[:len(stack)-1]
				}
				i++
			default:
				i++
			}
		default:
			switch {
			case at(i, "${"):
				stack = append(stack, frame{})
				i += 2
			case at(i, "$$"):
				i = blank(i, i+2) // `$${` opens nothing
			case top.quote == '"' && src[i] == '\\':
				i = blank(i, i+2)
			case top.quote == '"' && src[i] == '"':
				stack = stack[:len(stack)-1]
				i++
			case top.quote == '\'' && (at(i, "''$") || at(i, "'''")):
				i = blank(i, i+3)
			case top.quote == '\'' && at(i, "''\\"):
				i = blank(i, i+4)
			case top.quote == '\'' && at(i, "''"):
				stack = stack[:len(stack)-1]
				i += 2
			default:
				i = blank(i, i+1)
			}
		}
	}
	return out
}

func isNixNameByte(c byte) bool {
	return c == '_' || c == '-' || c == '\'' ||
		c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isNixKeyword(s string) bool {
	switch s {
	case "let", "in", "with", "rec", "if", "then", "else", "true", "false",
		"null", "import", "inherit", "or", "assert", "builtins":
		return true
	}
	return false
}

var _ parser.Extractor = (*NixExtractor)(nil)
