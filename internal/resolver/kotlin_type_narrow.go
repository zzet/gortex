package resolver

import (
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinNarrowByImport reports which candidates the single, unaliased import
// of this name in the Kotlin file of e can mean. imported is true when the
// file carries such an import: the caller must then leave the edge unresolved
// when narrowed is empty, because an explicit import names exactly one type —
// a same-named rival in another package, a function or a parent is never what
// the source means, and an open link lets a later save bind the type again
// once its file appears. imported is false when the file imports no such name
// (or is not Kotlin), and ordinary ranking applies. A real type the file
// declares itself wins over the import.
func (r *Resolver) kotlinNarrowByImport(e *graph.Edge, name string, candidates []*graph.Node) (narrowed []*graph.Node, imported bool) {
	if !strings.HasSuffix(e.FilePath, ".kt") && !strings.HasSuffix(e.FilePath, ".kts") {
		return nil, false
	}
	file := r.cachedGetNode(e.FilePath)
	if file == nil {
		return nil, false
	}
	full := ""
	for _, imp := range csharpMetaStrings(file.Meta["kotlin_imports"]) {
		if imp[strings.LastIndexByte(imp, '.')+1:] == name {
			full = imp
			break
		}
	}
	if full == "" {
		return nil, false
	}
	var own, named []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		// Shared annotation nodes (annotation::kotlin::Name) and external
		// stubs are not type definitions; the annotation node's FilePath is
		// the emitting file, so it would otherwise land in own and hijack
		// every type use of the name. Annotation edges target it directly
		// and never pass through here.
		if nodeIsSyntheticOrExternal(c) {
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
		if pkg+"."+c.Name == full {
			named = append(named, c)
			continue
		}
		// A nested type imported through its owner (app.Outer.Test). The JVM
		// extractors flatten nested classes to file::Name with no receiver
		// metadata, so the owner is the declaring file's base name. A unique
		// top-level Java declaration (file_scope_type) is not a nested type
		// even when it sits in a file named after the imported owner.
		if c.Meta[graph.MetaFileScopeType] == true {
			continue
		}
		base := filepath.Base(c.FilePath)
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if pkg+"."+stem+"."+c.Name == full {
			named = append(named, c)
		}
	}
	if len(own) > 0 {
		return own, true
	}
	return named, true
}
