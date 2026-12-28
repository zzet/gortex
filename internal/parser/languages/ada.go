package languages

import (
	"bytes"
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
	adaPackageRe = regexp.MustCompile(`(?im)^[ \t]*(?:private\s+)?package\s+(?:body\s+)?([\w.]+)`)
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

	src = adaBlankComments(src)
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

// adaBlankComments returns a copy of src with every `--` comment replaced by
// spaces, so offsets and lines stay the same. A `--` inside a string is kept.
func adaBlankComments(src []byte) []byte {
	out := bytes.Clone(src)
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == '\'' && i+2 < len(out) && out[i+2] == '\'':
			i += 2 // a character literal, such as '"'
		case out[i] == '"':
			for i++; i < len(out) && out[i] != '"' && out[i] != '\n'; i++ {
			}
		case out[i] == '-' && i+1 < len(out) && out[i+1] == '-':
			for ; i < len(out) && out[i] != '\n' && out[i] != '\r'; i++ {
				out[i] = ' '
			}
		}
	}
	return out
}

var _ parser.Extractor = (*AdaExtractor)(nil)
