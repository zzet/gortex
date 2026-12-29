package resolver

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// javaKeepImportedType returns the candidates that can be the type which the Java file
// of e imports by this name, and all candidates if it imports none.
//
// A file can only import one type of a name, and the import wins over a type of the
// same package and over an `import x.*;`. So if the result is empty, the name means a
// type that is not in the graph. A type that the file declares itself is nested if its
// name is imported too, and hides the import.
func (r *Resolver) javaKeepImportedType(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if !strings.HasSuffix(e.FilePath, ".java") {
		return candidates
	}
	file := r.cachedGetNode(e.FilePath)
	if file == nil {
		return candidates
	}
	imported := ""
	for _, full := range csharpMetaStrings(file.Meta["java_imports"]) {
		if strings.HasSuffix(full, "."+name) {
			imported = full
			break
		}
	}
	if imported == "" {
		return candidates
	}
	var named, possible []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		if synthetic, _ := c.Meta["synthetic"].(bool); synthetic {
			continue // the node that all uses of an annotation share, not a declaration
		}
		if c.FilePath == e.FilePath {
			return candidates
		}
		pkg, _ := c.Meta["scope_pkg"].(string)
		if pkg == "" {
			if c.Language != "java" {
				possible = append(possible, c) // the extractor may not record the package
			}
			continue
		}
		inPackage, ok := strings.CutPrefix(imported, pkg+".")
		if !ok {
			continue
		}
		outer, _, nested := strings.Cut(inPackage, ".")
		stem := strings.TrimSuffix(path.Base(c.FilePath), path.Ext(c.FilePath))
		first, _ := utf8.DecodeRuneInString(outer)
		switch {
		case !nested || outer == stem:
			named = append(named, c)
		case unicode.IsUpper(first):
			possible = append(possible, c) // the outer class may be in a file of another name
		}
	}
	if len(named) > 0 {
		return named
	}
	return possible
}
