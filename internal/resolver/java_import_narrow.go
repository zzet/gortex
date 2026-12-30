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
// name is imported too, and hides the import: then only the types of the file are left.
// A reference to an annotation that is not in the graph keeps the node that all its uses share.
func (r *Resolver) javaKeepImportedType(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if !strings.HasSuffix(e.FilePath, ".java") {
		return candidates
	}
	imported := r.javaFileImports(e.FilePath)[name]
	if imported == "" {
		return candidates
	}
	var own, named, possible, shared []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		if synthetic, _ := c.Meta["synthetic"].(bool); synthetic {
			shared = append(shared, c) // the node that all uses of an annotation share, not a declaration
			continue
		}
		if c.FilePath == e.FilePath {
			own = append(own, c)
			continue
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
	switch {
	case len(own) > 0:
		return own
	case len(named) > 0:
		return named
	case len(possible) == 0 && e.Kind == graph.EdgeReferences:
		return shared
	}
	return possible
}

// javaFileImports returns the types that a Java file imports one by one, from the simple
// name to the full one. The map is shared: do not change it.
func (r *Resolver) javaFileImports(fileID string) map[string]string {
	r.csharpNSMu.RLock()
	imports, ok := r.javaImportsByFile[fileID]
	r.csharpNSMu.RUnlock()
	if ok {
		return imports
	}
	if file := r.cachedGetNode(fileID); file != nil {
		for _, full := range csharpMetaStrings(file.Meta["java_imports"]) {
			if imports == nil {
				imports = map[string]string{}
			}
			imports[full[strings.LastIndexByte(full, '.')+1:]] = full
		}
	}
	r.csharpNSMu.Lock()
	if r.javaImportsByFile == nil {
		r.javaImportsByFile = map[string]map[string]string{}
	}
	r.javaImportsByFile[fileID] = imports
	r.csharpNSMu.Unlock()
	return imports
}
