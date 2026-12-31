package languages

import (
	"bytes"
	"regexp"
	"strings"

	nimforest "github.com/alexaandru/go-sitter-forest/nim"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/forest"
)

// Nim migration: walker (with per-language map for
// `proc_declaration`, `type_declaration`, `object_declaration`)
// covers the structural shape. Imports use a directive idiom
// (`import` / `include` / `from`) tags.scm doesn't tag, so they
// are read by hand.
var (
	nimImportRe = regexp.MustCompile(`(?m)^[ \t]*(?:import|include)\b`)
	nimFromRe   = regexp.MustCompile(`(?m)^[ \t]*from\s+([\w./]+)`)
)

type NimExtractor struct {
	forest *forest.Extractor
}

func NewNimExtractor() *NimExtractor {
	return &NimExtractor{
		forest: forest.New("nim", []string{".nim", ".nims", ".nimble"}, nimforest.GetLanguage, nimforest.GetQuery),
	}
}

func (e *NimExtractor) Language() string     { return "nim" }
func (e *NimExtractor) Extensions() []string { return []string{".nim", ".nims", ".nimble"} }

func (e *NimExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.forest.Extract(filePath, src)
	if err != nil {
		return nil, err
	}

	// Strip Nim's `*` export marker from forest-emitted names.
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction || n.Kind == graph.KindType {
			n.Name = strings.TrimSuffix(n.Name, "*")
		}
	}

	addImport := func(mod string, line int) {
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range nimImportRe.FindAllIndex(src, -1) {
		nimImportList(src, m[1], lineAt(src, m[0]), addImport)
	}
	for _, m := range nimFromRe.FindAllSubmatchIndex(src, -1) {
		addImport(string(src[m[2]:m[3]]), lineAt(src, m[0]))
	}
	return res, nil
}

// nimImportList reads the modules of an import or include statement whose
// keyword ends at src[i]. The list is comma separated and goes on at the next
// line after a comma or after a bare keyword. `std/[os, strutils]` names
// std/os and std/strutils; `m as n` and `m except x` name m. Anything that
// cannot be part of a list ends it.
func nimImportList(src []byte, i, line int, add func(mod string, line int)) {
	var prefixes []string
	name, nameLine := "", 0
	more, renamed, excluded := true, false, false
	flush := func() {
		if name != "" && !excluded {
			add(strings.Join(prefixes, "")+name, nameLine)
		}
		name, renamed = "", false
	}
	defer flush()
	for i < len(src) {
		switch c := src[i]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '"':
			i++
		case c == '#':
			end := nimCommentEnd(src, i)
			line += bytes.Count(src[i:end], []byte{'\n'})
			i = end
		case c == '\n':
			if len(prefixes) == 0 && !more {
				return
			}
			line++
			i++
		case c == ',':
			flush()
			more = true
			i++
		case c == '[' && strings.HasSuffix(name, "/"):
			prefixes = append(prefixes, name)
			name = ""
			i++
		case c == ']' && len(prefixes) > 0:
			flush()
			prefixes = prefixes[:len(prefixes)-1]
			more = false
			i++
		case isNimPathByte(c):
			j := i
			for j < len(src) && isNimPathByte(src[j]) {
				j++
			}
			word := string(src[i:j])
			i = j
			more = false
			switch {
			case excluded || renamed:
			case name == "":
				name, nameLine = word, line
			case strings.HasSuffix(name, "/") || strings.HasPrefix(word, "/"):
				name += word
			case word == "as":
				renamed = true
			case word == "except":
				flush()
				excluded = true
			default:
				return
			}
		default:
			return
		}
	}
}

// nimCommentEnd returns the end of the comment at src[i]: past `]#` for a
// block comment, at the line break for any other.
func nimCommentEnd(src []byte, i int) int {
	stop, skip := "\n", 0
	if bytes.HasPrefix(src[i:], []byte("#[")) {
		stop, skip = "]#", 2
	}
	if n := bytes.Index(src[i:], []byte(stop)); n >= 0 {
		return i + n + skip
	}
	return len(src)
}

func isNimPathByte(c byte) bool {
	return c == '_' || c == '.' || c == '/' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

var _ parser.Extractor = (*NimExtractor)(nil)
