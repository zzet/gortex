package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// pyClassNamedCallTargets returns the IDs of the methods a call naming a
// class of this file (`Pos.from_dict(d)`) can bind to exactly: methods
// declared directly in a class that is defined once, at module level, and
// whose name the file binds to nothing else. A parameter, assignment, loop,
// with/except/comprehension target, lambda parameter, import, match capture,
// type parameter or alias, nested or second class of the same name may hold
// any object at the call, so any such binding leaves the name's calls alone.
func pyClassNamedCallTargets(root *sitter.Node, src []byte, filePath string, nodes []*graph.Node) map[string]bool {
	classes := map[string]int{}
	rebound := map[string]bool{}
	pyCollectNameBindings(root, src, true, classes, rebound)

	targets := map[string]bool{}
	prefix := filePath + "::"
	for _, n := range nodes {
		if n.Kind != graph.KindMethod || n.FilePath != filePath || !strings.HasPrefix(n.ID, prefix) {
			continue
		}
		class, _, ok := strings.Cut(strings.TrimPrefix(n.ID, prefix), ".")
		if ok && classes[class] == 1 && !rebound[class] {
			targets[n.ID] = true
		}
	}
	return targets
}

// pyCollectNameBindings counts the classes defined directly at module
// level (atModule) and records every other name the subtree binds.
func pyCollectNameBindings(n *sitter.Node, src []byte, atModule bool, classes map[string]int, rebound map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "class_definition":
		if name := n.ChildByFieldName("name"); name != nil {
			if atModule {
				classes[name.Content(src)]++
			} else {
				rebound[name.Content(src)] = true
			}
		}
	case "function_definition":
		pyBindingTargets(n.ChildByFieldName("name"), src, rebound)
		pyBindingParams(n.ChildByFieldName("parameters"), src, rebound)
	case "lambda":
		pyBindingParams(n.ChildByFieldName("parameters"), src, rebound)
	case "assignment", "augmented_assignment", "for_statement", "for_in_clause":
		pyBindingTargets(n.ChildByFieldName("left"), src, rebound)
	case "named_expression":
		pyBindingTargets(n.ChildByFieldName("name"), src, rebound)
	case "as_pattern", "aliased_import", "except_clause":
		pyBindingTargets(n.ChildByFieldName("alias"), src, rebound)
	case "import_statement", "import_from_statement":
		// `import Pos`, `from .other import Pos`: the first name of each
		// imported (non-aliased) path is bound in this scope.
		module := n.ChildByFieldName("module_name")
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			c := n.NamedChild(i)
			if c == nil || c.Type() != "dotted_name" || c.NamedChildCount() == 0 || (module != nil && c.Equal(module)) {
				continue
			}
			pyBindingTargets(c.NamedChild(0), src, rebound)
		}
	case "case_pattern":
		// Any name in a match pattern may be a capture; treat all as such.
		pyAllIdentifiers(n, src, rebound)
	case "type_alias_statement":
		pyAllIdentifiers(n.ChildByFieldName("left"), src, rebound)
	}
	// PEP 695 type parameters (`def f[T]`, `class C[T]`, `type A[T] = …`).
	// Read only this field: the grammar also uses type_parameter nodes for
	// the arguments of an annotation such as `dict[str, Pos]`.
	switch n.Type() {
	case "function_definition", "class_definition", "type_alias_statement":
		pyAllIdentifiers(n.ChildByFieldName("type_parameters"), src, rebound)
	}
	childAtModule := n.Type() == "module" || (atModule && n.Type() == "decorated_definition")
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		pyCollectNameBindings(n.NamedChild(i), src, childAtModule, classes, rebound)
	}
}

// pyAllIdentifiers records every identifier in the subtree.
func pyAllIdentifiers(n *sitter.Node, src []byte, out map[string]bool) {
	if n == nil {
		return
	}
	if n.Type() == "identifier" {
		out[n.Content(src)] = true
		return
	}
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		pyAllIdentifiers(n.NamedChild(i), src, out)
	}
}

// pyBindingTargets records the names an assignment-style target binds,
// unpacking tuples and lists; attribute and subscript targets bind none.
func pyBindingTargets(n *sitter.Node, src []byte, out map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "identifier":
		out[n.Content(src)] = true
	case "pattern_list", "tuple_pattern", "list_pattern", "tuple", "list", "expression_list",
		"parenthesized_expression", "list_splat_pattern", "dictionary_splat_pattern", "as_pattern_target":
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			pyBindingTargets(n.NamedChild(i), src, out)
		}
	}
}

// pyBindingParams records the names a parameter list binds.
func pyBindingParams(params *sitter.Node, src []byte, out map[string]bool) {
	if params == nil {
		return
	}
	for i, nc := 0, int(params.NamedChildCount()); i < nc; i++ {
		p := params.NamedChild(i)
		if p == nil {
			continue
		}
		if name := p.ChildByFieldName("name"); name != nil {
			pyBindingTargets(name, src, out)
			continue
		}
		switch p.Type() {
		case "identifier", "list_splat_pattern", "dictionary_splat_pattern":
			pyBindingTargets(p, src, out)
		case "typed_parameter":
			if p.NamedChildCount() > 0 {
				pyBindingTargets(p.NamedChild(0), src, out)
			}
		}
	}
}
