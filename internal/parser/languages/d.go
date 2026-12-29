package languages

import (
	_ "embed"
	"regexp"

	dgrammar "github.com/gdamore/tree-sitter-d/bindings/go"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/forest"
)

// D migration: the forest walker handles class_declaration /
// struct_declaration / module_declaration via the generic suffix
// matcher. D's `import x.y.z;` idiom stays regex.
var dImportRe = regexp.MustCompile(`(?m)^\s*(?:static\s+|public\s+|private\s+)?import\s+([\w.]+)`)

type DExtractor struct {
	forest *forest.Extractor
}

func NewDExtractor() *DExtractor {
	return &DExtractor{
		// `alias visit = Base.visit;` and a mixin template repeat names
		// that a function or type of the same file declares.
		forest: forest.New("d", []string{".d", ".di"}, dgrammar.Language, dQuery).
			Yielding("alias_declaration", "mixin_template_declaration"),
	}
}

//go:embed d_tags.scm
var dTagsQuery []byte

// dQuery hands the grammar's tags query to the forest walker.
func dQuery(kind string, _ ...byte) []byte {
	if kind != "tags" {
		return nil
	}
	return dTagsQuery
}

func (e *DExtractor) Language() string     { return "d" }
func (e *DExtractor) Extensions() []string { return []string{".d", ".di"} }

func (e *DExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.forest.Extract(filePath, src)
	if err != nil {
		return nil, err
	}
	for _, m := range dImportRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		res.Edges = append(res.Edges, &graph.Edge{
			From: filePath, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	return res, nil
}

var _ parser.Extractor = (*DExtractor)(nil)
