package resolver

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/zzet/gortex/internal/graph"
)

// javaCallQualifier returns the name written in front of a Java call whose
// type the extractor does not know: the class of `Type.method()`, or a
// constant that the file does not declare. It is "" for a bare call and for a
// receiver with a known type.
func javaCallQualifier(e *graph.Edge) string {
	if e == nil || e.Meta == nil || !strings.HasSuffix(e.FilePath, ".java") || edgeReceiverType(e) != "" {
		return ""
	}
	name, _ := e.Meta["receiver_name"].(string)
	return name
}

// javaNamesType reports whether a qualifier is written like a type and not
// like a constant.
func javaNamesType(qualifier string) bool {
	return strings.ContainsFunc(qualifier, unicode.IsLower)
}

// javaQualifiedMethod returns the method that `qualifier.method()` calls: the
// one that the class of this name declares, or else inherits. Of several
// classes with the name, the caller's file must see exactly one. It is nil if
// the qualifier names no class of the repository, or if no such method is known.
// If the method is overloaded, it is the first of the overloads.
func (r *Resolver) javaQualifiedMethod(e *graph.Edge, qualifier string, candidates []*graph.Node) (pick *graph.Node, overloaded bool) {
	// An import of exactly this name decides which class it is. That class may
	// be outside the repository, and then a namesake here is not meant.
	var imported []string
	for _, p := range r.javaImportsOf(e.FilePath) {
		if path.Base(p) == qualifier {
			imported = append(imported, p)
		}
	}
	mayMean := func(file string) bool {
		return len(imported) == 0 || file == e.FilePath || importsJavaTypeIn(imported, file, qualifier)
	}
	var named []*graph.Node
	for _, c := range candidates {
		if c.Kind == graph.KindMethod && c.Language == "java" && nodeReceiverType(c) == qualifier && mayMean(c.FilePath) {
			named = append(named, c)
		}
	}
	if len(named) > 0 {
		pick = r.methodOfVisibleType(e, named)
	} else if class := r.typeNear(e, qualifier, e.FilePath); class != nil && mayMean(class.FilePath) {
		pick = r.inheritedMethod(e, qualifier, candidates)
	}
	return pick, pick != nil && slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		return c.ID != pick.ID && c.Kind == graph.KindMethod && overloadsOfOne(pick, c)
	})
}

// javaTypeOutside reports whether the file of a Java call imports the qualifier
// as a class of a package, and the repository has no such class. The method is
// not in the repository then, whatever else has its name:
// `Objects.equals(a, b)` is no call of TagSet.equals.
func (r *Resolver) javaTypeOutside(e *graph.Edge, qualifier string) bool {
	imported := slices.ContainsFunc(r.javaImportsOf(e.FilePath), func(p string) bool {
		dir, name := path.Split(p)
		// The member of a class can be imported too, and a constant has a type
		// that the import does not tell.
		pkg := path.Base(dir)
		return name == qualifier && pkg != "" && unicode.IsLower(rune(pkg[0]))
	})
	return imported && !slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(qualifier, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return n.Kind == graph.KindType || n.Kind == graph.KindInterface
	})
}

// withoutJavaEnclosingMethods drops the methods of the classes around a call.
// A call that names something else is not a call of theirs, however few other
// methods have its name.
func (r *Resolver) withoutJavaEnclosingMethods(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	caller := r.cachedGetNode(e.From)
	class := callerEnclosingClass(caller)
	if class == "" {
		return candidates
	}
	around := map[string]struct{}{}
	for class != "" {
		if _, seen := around[class]; seen {
			break
		}
		around[class] = struct{}{}
		class = r.javaOuterClass(caller, class)
	}
	return slices.DeleteFunc(slices.Clone(candidates), func(c *graph.Node) bool {
		_, enclosing := around[nodeReceiverType(c)]
		return enclosing && c.Kind == graph.KindMethod && c.FilePath == caller.FilePath
	})
}
