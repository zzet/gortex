package resolver

import (
	"math"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// sameFileParent returns the type of the edge's own file that a class or an interface names as
// its parent, nil if the usual ranking has to decide: an import or a qualifier before the name
// says more, and a type that is declared inside another one can only be meant there.
//
// Several types of a file can have one name, each in its own function. The one of the smallest
// scope around the class is taken, then the last one above the class.
func (r *Resolver) sameFileParent(e *graph.Edge, name string, candidates []*graph.Node) *graph.Node {
	if len(candidates) < 2 || e.Kind != graph.EdgeExtends && e.Kind != graph.EdgeImplements || e.Meta[graph.ParentImportMeta] != nil {
		return nil
	}
	if written, _ := e.Meta["base_path"].(string); written != "" {
		if written, _, _ = strings.Cut(written, "{"); written != name { // Julia: Base{T}
			return nil
		}
	}
	if e.Meta["target_fqn"] != nil && len(phpNarrowByTargetFQN(e, candidates)) != len(candidates) {
		return nil
	}
	var best *graph.Node
	var bestScope int
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface || c.FilePath != e.FilePath || c.ID == e.From ||
			nodeIsSyntheticOrExternal(c) || !edgeShowsParentQualifier(c) {
			continue
		}
		scope, visible := r.scopeOfParent(e, c)
		if visible && (best == nil || scope < bestScope || scope == bestScope && nearerAbove(c, best, e.Line)) {
			best, bestScope = c, scope
		}
	}
	return best
}

// possibleParent returns the type that the usual ranking chose if a hierarchy edge can mean it.
//
// No type is its own parent, and a name behind an imported Python module isn't a class of the
// file. The package can say where it has the name from. Otherwise the parent stays open: the next
// type in the ranking would only be one of that name.
func (r *Resolver) possibleParent(e *graph.Edge, name, repo string, best *graph.Node) *graph.Node {
	if best == nil || e.Kind != graph.EdgeExtends && e.Kind != graph.EdgeImplements && e.Kind != graph.EdgeComposes {
		return best
	}
	var module string
	if isPythonSourcePath(e.FilePath) {
		module, _ = e.Meta[graph.ParentImportMeta].(string)
	}
	behindModule := module != "" && e.Meta["base_path"] != nil
	if best.ID != e.From && (!behindModule || best.FilePath != e.FilePath) {
		return best
	}
	var inits []*graph.Node
	if stem, relative := strings.CutPrefix(module, graph.PyRelativeReexportSource); !relative {
		inits = r.pythonPackageInits(module, repo)
	} else if repo != "" {
		inits = r.pythonInitsAtStem(repo + "/" + stem)
	} else {
		inits = r.pythonInitsAtStem(stem)
	}
	parent, _ := r.pythonReexportedNode(e, inits, name, repo)
	if parent == nil || parent.Kind != graph.KindType || parent.ID == e.From {
		return nil
	}
	return parent
}

// edgeShowsParentQualifier reports whether the extractor of the type's language leaves a trace of
// what stands before the name of a parent, or nothing can stand there.
//
// Dart and Visual Basic drop it, Haskell keeps only the first part of it. Go drops it for a type
// defined by another one. Rust finds a trait by its path. A behaviour in Erlang is a module and
// not a type, and a protocol in Objective-C can have the name of a class or be only announced.
// For Python the extractor itself says which class it is (graph.ParentInOwnFile).
func edgeShowsParentQualifier(declared *graph.Node) bool {
	switch declared.Language {
	case "csharp", "java", "julia", "kotlin", "pascal", "php", "r", "ruby":
		return true
	}
	return isJSTSPath(declared.FilePath)
}

// nearerAbove reports whether a stands nearer above the line than b. Below it the first one counts.
func nearerAbove(a, b *graph.Node, line int) bool {
	above, bAbove := a.StartLine <= line, b.StartLine <= line
	switch {
	case above != bAbove:
		return above
	case a.StartLine != b.StartLine:
		return above == (a.StartLine > b.StartLine)
	}
	return a.ID < b.ID
}

// declSpan is a type or a function of a file, from its first line to its last one.
type declSpan struct {
	id         string
	start, end int
	function   bool
}

// The scopes that scopeOfParent returns for a type outside every other declaration, and for one
// in a function when the class stands in another function.
const (
	fileScope  = math.MaxInt - 1
	otherScope = math.MaxInt
)

// scopeOfParent returns the lines of the declaration around the type c, and whether the class or
// interface that e starts from can mean c by its name alone.
func (r *Resolver) scopeOfParent(e *graph.Edge, c *graph.Node) (int, bool) {
	if c.Language == "csharp" {
		// csharpNestedTypeInScope has looked at the types that e stands in.
		return fileScope, c.Meta[graph.MetaEnclosingType] == nil
	}
	spans := r.declSpans(c.FilePath)
	var around *declSpan
	inFunction := false
	for i := range spans {
		s := &spans[i]
		inFunction = inFunction || s.function && s.start <= e.Line && e.Line <= s.end
		if s.id != c.ID && s.start <= c.StartLine && c.EndLine <= s.end && s.end-s.start > c.EndLine-c.StartLine &&
			(around == nil || s.end-s.start < around.end-around.start) {
			around = s
		}
	}
	switch {
	case around == nil:
		return fileScope, true
	case around.start <= e.Line && e.Line <= around.end:
		if around.id == e.From && !isRubyMixin(e) {
			return 0, false // the head of a type is not inside it
		}
		return around.end - around.start, true
	}
	// Types of one name in several functions share the node of the first one, so the function
	// of the class can have a type of its own that the lines don't show.
	return otherScope, around.function && inFunction
}

// isRubyMixin reports an edge from the body of a module or class: include, extend or prepend.
func isRubyMixin(e *graph.Edge) bool {
	switch e.Meta["via"] {
	case "include", "extend", "prepend":
		return true
	}
	return false
}

func (r *Resolver) declSpans(file string) []declSpan {
	if spans, ok := r.declSpansByFile.Load(file); ok {
		return spans.([]declSpan)
	}
	var spans []declSpan
	for _, n := range r.graph.GetFileNodes(file) {
		if n == nil || n.EndLine <= n.StartLine {
			continue
		}
		switch n.Kind {
		case graph.KindType, graph.KindInterface, graph.KindFunction, graph.KindMethod, graph.KindClosure:
			function := n.Kind != graph.KindType && n.Kind != graph.KindInterface
			spans = append(spans, declSpan{id: n.ID, start: n.StartLine, end: n.EndLine, function: function})
		}
	}
	r.declSpansByFile.Store(file, spans)
	return spans
}
