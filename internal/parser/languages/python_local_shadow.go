package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

type pyBareBindingKind uint8

const (
	pyBareUnbound pyBareBindingKind = iota
	pyBareLocalVar
	pyBareLocalAbsImport
	pyBareLocalRelImport
)

type pyFuncLocalScope struct {
	vars       map[string]bool
	imports    map[string]string
	relImports map[string]bool
}

type pyLocalScopeIndex struct {
	src   []byte
	cache map[uint32]*pyFuncLocalScope
}

func newPyLocalScopeIndex(src []byte) *pyLocalScopeIndex {
	return &pyLocalScopeIndex{
		src:   src,
		cache: map[uint32]*pyFuncLocalScope{},
	}
}

func pyInsideFunction(n *sitter.Node) bool {
	if n == nil {
		return false
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type() == "function_definition" {
			return true
		}
	}
	return false
}

func (idx *pyLocalScopeIndex) scopeForFunc(fn *sitter.Node) *pyFuncLocalScope {
	key := fn.StartByte()
	if s, ok := idx.cache[key]; ok {
		return s
	}
	s := buildPyFuncLocalScope(fn, idx.src)
	idx.cache[key] = s
	return s
}

func (idx *pyLocalScopeIndex) lookupImport(callNode *sitter.Node, receiver string, moduleImports map[string]string) (string, bool) {
	if callNode != nil && receiver != "" {
		head, _, _ := strings.Cut(receiver, ".")
		for p := callNode.Parent(); p != nil; p = p.Parent() {
			if p.Type() != "function_definition" {
				continue
			}
			s := idx.scopeForFunc(p)
			if s.vars[head] {
				return "", false
			}
			if imp, ok := lookupPyImport(receiver, s.imports); ok {
				return imp, true
			}
			if s.relImports[head] {
				return "", false
			}
		}
	}
	return lookupPyImport(receiver, moduleImports)
}

func (idx *pyLocalScopeIndex) bareCallBinding(callNode *sitter.Node, name string) (pyBareBindingKind, string) {
	if callNode == nil || name == "" {
		return pyBareUnbound, ""
	}
	for p := callNode.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
			if pyComprehensionBindsName(p, name, idx.src) {
				return pyBareLocalVar, ""
			}
		case "lambda":
			if params := p.ChildByFieldName("parameters"); params != nil && pyParamsBindName(params, name, idx.src) {
				return pyBareLocalVar, ""
			}
		case "function_definition":
			s := idx.scopeForFunc(p)
			if s.vars[name] {
				return pyBareLocalVar, ""
			}
			if imp, ok := s.imports[name]; ok {
				return pyBareLocalAbsImport, imp
			}
			if s.relImports[name] {
				return pyBareLocalRelImport, ""
			}
		}
	}
	return pyBareUnbound, ""
}

func buildPyFuncLocalScope(fn *sitter.Node, src []byte) *pyFuncLocalScope {
	s := &pyFuncLocalScope{
		vars:       map[string]bool{},
		imports:    map[string]string{},
		relImports: map[string]bool{},
	}
	if params := fn.ChildByFieldName("parameters"); params != nil {
		collectPyParamNames(params, src, s.vars)
	}
	body := fn.ChildByFieldName("body")
	if body == nil {
		return s
	}
	globals := map[string]bool{}
	walkPyFuncScopeBody(body, src, s, globals)
	for g := range globals {
		delete(s.vars, g)
	}
	return s
}

func walkPyFuncScopeBody(n *sitter.Node, src []byte, s *pyFuncLocalScope, globals map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "function_definition":
		// Nested `def Name():` binds Name in this enclosing function,
		// but its own body belongs to the nested scope.
		if nameNode := n.ChildByFieldName("name"); nameNode != nil {
			if name := nameNode.Content(src); name != "" && name != "_" {
				s.vars[name] = true
			}
		}
		return
	case "class_definition", "lambda",
		"list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
		// Nested class/lambda/comprehension bodies have their own scopes.
		return
	case "global_statement":
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			c := n.NamedChild(i)
			if c != nil && c.Type() == "identifier" {
				globals[c.Content(src)] = true
			}
		}
		return
	case "assignment":
		if left := n.ChildByFieldName("left"); left != nil {
			collectPyTargetNames(left, src, s.vars)
		}
		// Walk right-hand side for chained assignments (`a = b = ...`) or walrus.
		if right := n.ChildByFieldName("right"); right != nil {
			walkPyFuncScopeBody(right, src, s, globals)
		}
		return
	case "augmented_assignment":
		if left := n.ChildByFieldName("left"); left != nil && left.Type() == "identifier" {
			if name := left.Content(src); name != "" && name != "_" {
				s.vars[name] = true
			}
		}
		if right := n.ChildByFieldName("right"); right != nil {
			walkPyFuncScopeBody(right, src, s, globals)
		}
		return
	case "named_expression":
		if nameNode := n.ChildByFieldName("name"); nameNode != nil && nameNode.Type() == "identifier" {
			if name := nameNode.Content(src); name != "" && name != "_" {
				s.vars[name] = true
			}
		}
	case "for_statement":
		if left := n.ChildByFieldName("left"); left != nil {
			collectPyTargetNames(left, src, s.vars)
		}
	case "as_pattern":
		if alias := n.ChildByFieldName("alias"); alias != nil {
			collectPyTargetNames(alias, src, s.vars)
		}
	case "except_clause":
		for i, cc := 0, int(n.ChildCount()); i < cc; i++ {
			c := n.Child(i)
			if c == nil {
				continue
			}
			if c.Type() == "as_pattern" {
				if alias := c.ChildByFieldName("alias"); alias != nil {
					collectPyTargetNames(alias, src, s.vars)
				}
			} else if c.Type() == "as" && i+1 < cc {
				if next := n.Child(i + 1); next != nil && next.Type() == "identifier" {
					if name := next.Content(src); name != "" && name != "_" {
						s.vars[name] = true
					}
				}
			}
		}
	case "import_statement":
		collectPyLocalImport(n, src, s.imports)
		return
	case "import_from_statement":
		collectPyLocalImportFrom(n, src, s.imports, s.relImports)
		return
	}
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		walkPyFuncScopeBody(n.NamedChild(i), src, s, globals)
	}
}

func collectPyParamNames(params *sitter.Node, src []byte, out map[string]bool) {
	for i, nc := 0, int(params.NamedChildCount()); i < nc; i++ {
		c := params.NamedChild(i)
		if c == nil {
			continue
		}
		name, _, _ := pyParamShape(c, src)
		if name != "" && name != "_" && name != "self" && name != "cls" {
			out[name] = true
		}
	}
}

func pyParamsBindName(params *sitter.Node, target string, src []byte) bool {
	for i, nc := 0, int(params.NamedChildCount()); i < nc; i++ {
		c := params.NamedChild(i)
		if c == nil {
			continue
		}
		name, _, _ := pyParamShape(c, src)
		if name == target {
			return true
		}
	}
	return false
}

func pyComprehensionBindsName(comp *sitter.Node, target string, src []byte) bool {
	bound := map[string]bool{}
	for i, nc := 0, int(comp.NamedChildCount()); i < nc; i++ {
		c := comp.NamedChild(i)
		if c == nil || c.Type() != "for_in_clause" {
			continue
		}
		if left := c.ChildByFieldName("left"); left != nil {
			collectPyTargetNames(left, src, bound)
		}
	}
	return bound[target]
}

func collectPyTargetNames(n *sitter.Node, src []byte, out map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "identifier":
		if name := n.Content(src); name != "" && name != "_" {
			out[name] = true
		}
	case "attribute", "subscript":
		return
	case "as_pattern":
		if alias := n.ChildByFieldName("alias"); alias != nil {
			collectPyTargetNames(alias, src, out)
		}
	case "pattern_list", "tuple_pattern", "list_pattern", "list_splat_pattern",
		"parenthesized_expression", "as_pattern_target":
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			collectPyTargetNames(n.NamedChild(i), src, out)
		}
	}
}

func collectPyLocalImport(stmt *sitter.Node, src []byte, imports map[string]string) {
	for i, nc := 0, int(stmt.NamedChildCount()); i < nc; i++ {
		child := stmt.NamedChild(i)
		if child == nil {
			continue
		}
		switch child.Type() {
		case "dotted_name":
			dotted := child.Content(src)
			bind, _, _ := strings.Cut(dotted, ".")
			if bind != "" {
				imports[bind] = dotted
			}
		case "aliased_import":
			var modulePath, alias string
			for j, jc := 0, int(child.NamedChildCount()); j < jc; j++ {
				cc := child.NamedChild(j)
				if cc == nil {
					continue
				}
				switch cc.Type() {
				case "dotted_name":
					modulePath = cc.Content(src)
				case "identifier":
					alias = cc.Content(src)
				}
			}
			if alias != "" && modulePath != "" {
				imports[alias] = modulePath
			}
		}
	}
}

func collectPyLocalImportFrom(stmt *sitter.Node, src []byte, imports map[string]string, relImports map[string]bool) {
	modNode := stmt.ChildByFieldName("module_name")
	isRel := modNode != nil && modNode.Type() == "relative_import"
	modPath := ""
	if modNode != nil && !isRel {
		modPath = modNode.Content(src)
	}
	moduleSeen := false
	for i, nc := 0, int(stmt.NamedChildCount()); i < nc; i++ {
		child := stmt.NamedChild(i)
		if child == nil {
			continue
		}
		if child.Type() == "relative_import" {
			isRel = true
			continue
		}
		switch child.Type() {
		case "dotted_name":
			if !isRel && !moduleSeen {
				moduleSeen = true
				if modPath == "" {
					modPath = child.Content(src)
				}
				continue
			}
			name := child.Content(src)
			if name == "" {
				continue
			}
			if isRel {
				relImports[name] = true
			} else if modPath != "" {
				imports[name] = modPath + "." + name
			}
		case "aliased_import":
			var importedName, alias string
			for j, jc := 0, int(child.NamedChildCount()); j < jc; j++ {
				cc := child.NamedChild(j)
				if cc == nil {
					continue
				}
				switch cc.Type() {
				case "dotted_name":
					importedName = cc.Content(src)
				case "identifier":
					alias = cc.Content(src)
				}
			}
			if importedName == "" || alias == "" {
				continue
			}
			if isRel {
				relImports[alias] = true
			} else if modPath != "" {
				imports[alias] = modPath + "." + importedName
			}
		}
	}
}
