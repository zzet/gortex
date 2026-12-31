package languages

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"

	adaforest "github.com/alexaandru/go-sitter-forest/ada"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/forest"
)

// Ada migration: forest's walker (per-language map for
// `function_specification` / `procedure_specification`) catches the
// callable shapes. Package declarations, type declarations, and
// `with` import clauses stay regex.
var (
	adaPackageRe = regexp.MustCompile(`(?im)^[ \t]*(?:private[ \t]+)?package\s+(?:body\s+)?([\w.]+)`)
	// `package IO renames Ada.Text_IO;` gives a package a second name and
	// declares none.
	adaRenamesRe = regexp.MustCompile(`(?i)^\s+renames\b`)
	adaTypeRe    = regexp.MustCompile(`(?im)^[ \t]*(?:sub)?type\s+(\w+)\s+is`)
	// A quoted name is a project file imported by a .gpr file.
	adaWithRe = regexp.MustCompile(`(?i)\b(?:limited\s+)?(?:private\s+)?with\s+((?:[\w.]+|"[^"\n]+")(?:\s*,\s*(?:[\w.]+|"[^"\n]+"))*)\s*;`)
	adaNameRe = regexp.MustCompile(`[\w.]+|"[^"\n]+"`)
)

type AdaExtractor struct {
	forest *forest.Extractor
}

func NewAdaExtractor() *AdaExtractor {
	return &AdaExtractor{
		forest: forest.New("ada", []string{".ada", ".adb", ".ads", ".gpr"}, adaforest.GetLanguage, adaforest.GetQuery),
	}
}

func (e *AdaExtractor) Language() string { return "ada" }
func (e *AdaExtractor) Extensions() []string {
	return []string{".ada", ".adb", ".ads", ".gpr"}
}

func (e *AdaExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.forest.Extract(filePath, src)
	if err != nil {
		return nil, err
	}

	// Only a project file has quoted names in its context clauses.
	src = adaBlankTrivia(src, !strings.EqualFold(filepath.Ext(filePath), ".gpr"))
	starts := lineStartOffsets(src)
	seen := make(map[string]bool)
	for _, n := range res.Nodes {
		seen[n.ID] = true
	}
	add := func(name string, kind graph.NodeKind, line int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		res.Nodes = append(res.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: line, EndLine: line,
			Language: "ada",
		})
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: line,
		})
	}

	for _, m := range adaPackageRe.FindAllSubmatchIndex(src, -1) {
		if adaRenamesRe.Match(src[m[1]:]) {
			continue
		}
		add(string(src[m[2]:m[3]]), graph.KindType, lineForOffset(starts, m[0]))
	}
	for _, m := range adaTypeRe.FindAllSubmatchIndex(src, -1) {
		add(string(src[m[2]:m[3]]), graph.KindType, lineForOffset(starts, m[0]))
	}

	for _, m := range adaWithRe.FindAllSubmatchIndex(src, -1) {
		// A context clause starts the file or follows another clause. After
		// anything else it is an aspect, as in `procedure P with Inline;`.
		if before := bytes.TrimSpace(src[:m[0]]); len(before) > 0 && before[len(before)-1] != ';' {
			continue
		}
		line := lineForOffset(starts, m[0])
		for _, tok := range adaNameRe.FindAllString(string(src[m[2]:m[3]]), -1) {
			tok = strings.Trim(tok, `"`)
			res.Edges = append(res.Edges, &graph.Edge{
				From: filePath, To: "unresolved::import::" + tok,
				Kind: graph.EdgeImports, FilePath: filePath, Line: line,
			})
		}
	}

	return res, nil
}

// adaBlankTrivia returns a copy of src with every `--` comment and every
// preprocessor line, such as `#if Debug then`, replaced by spaces, so offsets
// and lines stay the same. With blankStrings the text of strings goes too.
func adaBlankTrivia(src []byte, blankStrings bool) []byte {
	out := bytes.Clone(src)
	lineStart := true // only spaces so far on this line
	for i := 0; i < len(out); i++ {
		first := lineStart
		lineStart = out[i] == '\n' || first && (out[i] == ' ' || out[i] == '\t' || out[i] == '\r')
		switch {
		case out[i] == '\'' && i+2 < len(out) && out[i+2] == '\'':
			i += 2 // a character literal, such as '"'
		case out[i] == '"':
			for i++; i < len(out) && out[i] != '"' && out[i] != '\n'; i++ {
				if blankStrings {
					out[i] = ' '
				}
			}
			if i < len(out) && out[i] == '\n' {
				i-- // no closing quote, so the next line starts as usual
			}
		case first && out[i] == '#', out[i] == '-' && i+1 < len(out) && out[i+1] == '-':
			for ; i < len(out) && out[i] != '\n'; i++ {
				out[i] = ' '
			}
			i--
		}
	}
	return out
}

var _ parser.Extractor = (*AdaExtractor)(nil)
