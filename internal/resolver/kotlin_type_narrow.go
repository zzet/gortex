package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinNarrowByImport returns the candidates that the single, unaliased import
// of this name in the Kotlin file of e can mean, or nil when the file imports
// no such name or no candidate matches it. A type the file declares itself wins
// over the import. Narrowing only: an import of a type outside the repository
// leaves the ordinary ranking in place, like the PHP and C# passes.
func (r *Resolver) kotlinNarrowByImport(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if !strings.HasSuffix(e.FilePath, ".kt") && !strings.HasSuffix(e.FilePath, ".kts") {
		return nil
	}
	file := r.cachedGetNode(e.FilePath)
	if file == nil {
		return nil
	}
	imported := ""
	for _, full := range csharpMetaStrings(file.Meta["kotlin_imports"]) {
		if full[strings.LastIndexByte(full, '.')+1:] == name {
			imported = full
			break
		}
	}
	if imported == "" {
		return nil
	}
	var own, named []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		if c.FilePath == e.FilePath {
			own = append(own, c)
			continue
		}
		pkg := scopePkgOf(c)
		if pkg == "" {
			continue
		}
		if pkg+"."+c.Name == imported {
			named = append(named, c)
			continue
		}
		if recv := nodeReceiverType(c); recv != "" && pkg+"."+recv+"."+c.Name == imported {
			named = append(named, c) // a nested type imported through its owner
		}
	}
	if len(own) > 0 {
		return own
	}
	return named
}
