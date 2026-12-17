package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// paramTypeDecls records whether a name has a single file-scope declaration.
// Record query matches, not emitted IDs: the extractor can fold a nested class
// and a top-level class with the same name into one graph node.
type paramTypeDecls map[string]bool

func (d paramTypeDecls) record(name *parser.CapturedNode) {
	scope := name.Node.Parent().Parent()
	for scope != nil && (scope.Type() == "export_statement" || scope.Type() == "decorated_definition" || scope.Type() == "ambient_declaration") {
		scope = scope.Parent()
	}
	_, duplicate := d[name.Text]
	d[name.Text] = !duplicate && scope != nil && (scope.Type() == "program" || scope.Type() == "module")
}

// bindParams runs after the file query, so declaration order is irrelevant.
// A normalized typed_as name alone is not evidence: require a verbatim type
// or an unqualified identifier seen in the annotation tree.
func (d paramTypeDecls) bindParams(result *parser.ExtractionResult, imports map[string]string, pkg string) {
	for _, n := range result.Nodes {
		if n.Language == "java" && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) && d[n.Name] {
			n.Meta[graph.MetaFileScopeType] = true
		}
		if n.Kind != graph.KindParam {
			continue
		}
		raw, _ := n.Meta["type"].(string)
		if raw == "" {
			continue
		}
		if refs, ok := n.Meta[graph.MetaParamTypeRefs].(map[string]any); ok {
			for name, local := range refs {
				if local == true && (!d[name] || imports[name] != "") {
					delete(refs, name)
				}
			}
			if len(refs) == 0 {
				delete(n.Meta, graph.MetaParamTypeRefs)
			}
			continue
		}
		if unique, declared := d[raw]; declared {
			if !unique || imports[raw] != "" {
				// An explicit inconclusive result supersedes the simple-name
				// evidence available on older TypeScript and Python graphs.
				n.Meta[graph.MetaParamTypeRefs] = map[string]any{}
			} else if n.Language == "java" {
				n.Meta[graph.MetaParamTypeRefs] = map[string]any{raw: true}
			}
			continue
		}
		// A direct imported qualifier (or a different Java package) cannot
		// refer to the unqualified declaration in this file. Don't guess
		// about arbitrary dotted names, aliases, or nested declarations.
		if i := strings.LastIndexByte(raw, '.'); i > 0 {
			qualifier, name := raw[:i], raw[i+1:]
			if !d[name] {
				continue
			}
			switch n.Language {
			case "java":
				if qualifier == pkg || strings.ContainsAny(qualifier, " \t\r\n") {
					continue
				}
			case "typescript", "tsx":
				if !isExternalTSImport(imports[qualifier]) {
					continue
				}
			case "python":
				if imports[qualifier] == "" {
					continue
				}
			}
			n.Meta[graph.MetaParamTypeRefs] = map[string]any{name: false}
		}
	}
}

// Java and TypeScript method parameters can see generics of the enclosing
// class as well as the method. Those are not all in the method's metadata.
func enclosingTypeParams(params *sitter.Node, src []byte) map[string]bool {
	var names map[string]bool
	for scope := params.Parent(); scope != nil; scope = scope.Parent() {
		list := scope.ChildByFieldName("type_parameters")
		if list == nil && scope.Type() == "method_declaration" {
			list = firstChildOfType(scope, "type_parameters")
		}
		if list == nil {
			continue
		}
		for i, count := 0, int(list.NamedChildCount()); i < count; i++ {
			tp := list.NamedChild(i)
			if tp.Type() != "type_parameter" {
				continue
			}
			if id := firstChildOfType(tp, "type_identifier"); id != nil {
				if names == nil {
					names = make(map[string]bool)
				}
				names[id.Content(src)] = true
			}
		}
	}
	return names
}

// tsTypeRefs intentionally strips qualifiers. Keep only type identifiers in
// transparent syntax here: e.g. Partial<User> contains a local candidate,
// Partial<vendor.User> and typeof User do not. Don't descend into constructs
// introducing new bindings (mapped types, function types, etc.).
func tsParamTypeRefs(n *sitter.Node, src []byte, generics map[string]bool, meta map[string]any) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "type_identifier":
		name := n.Content(src)
		if tsBuiltinGenerics[name] {
			return
		}
		refs, _ := meta[graph.MetaParamTypeRefs].(map[string]any)
		if refs == nil {
			refs = make(map[string]any)
			meta[graph.MetaParamTypeRefs] = refs
		}
		refs[name] = !generics[name]
	case "type_annotation", "array_type", "readonly_type", "union_type", "intersection_type", "parenthesized_type", "generic_type", "type_arguments":
		for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
			tsParamTypeRefs(n.NamedChild(i), src, generics, meta)
		}
	}
}
