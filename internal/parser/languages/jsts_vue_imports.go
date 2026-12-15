package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// captureVueSFCImportRefs emits or upgrades EdgeReferences for value, shorthand,
// and JSX usages of local bindings that default-import a `.vue` single-file
// component (`import PaymentPage from '.../index.vue'` or
// `import { default as PaymentPage } from '.../index.vue'`).
//
// Each edge carries Meta["ref_context"] = "vue_import" and
// Meta["template_name"] = localName so resolveVueTemplateImport resolves the
// caller's local alias onto the SFC's exported component node (`file::basename`)
// across cold and incremental runs. Non-Vue JS/TS files exit in
// O(top-level statements) without walking the AST.
func captureVueSFCImportRefs(result *parser.ExtractionResult, root *sitter.Node, filePath, fileID string, src []byte) {
	if root == nil || result == nil {
		return
	}
	var vueLocals map[string]bool
	for i, nc := 0, int(root.NamedChildCount()); i < nc; i++ {
		imp := root.NamedChild(i)
		if imp == nil || imp.Type() != "import_statement" {
			continue
		}
		if tsImportStatementTypeOnly(imp, src) {
			continue
		}
		sourceNode := imp.ChildByFieldName("source")
		if sourceNode == nil {
			sourceNode = findChildByType(imp, "string")
		}
		if sourceNode == nil {
			continue
		}
		spec := strings.Trim(sourceNode.Content(src), "\"'`")
		if spec == "" || strings.Contains(spec, "?") || !strings.HasSuffix(strings.ToLower(spec), ".vue") {
			continue
		}
		if clause := findChildByType(imp, "import_clause"); clause != nil {
			for j, cnc := 0, int(clause.NamedChildCount()); j < cnc; j++ {
				c := clause.NamedChild(j)
				if c != nil && c.Type() == "identifier" {
					if local := strings.TrimSpace(c.Content(src)); local != "" {
						if vueLocals == nil {
							vueLocals = make(map[string]bool)
						}
						vueLocals[local] = true
					}
					break
				}
			}
		}
		if named := jsNamedImportsNode(imp); named != nil {
			for _, sp := range jsCollectChildren(named, "import_specifier") {
				if tsSpecifierTypeOnly(sp, src) {
					continue
				}
				orig, alias := jsSpecifierNames(sp, src)
				if orig != "default" {
					continue
				}
				local := alias
				if local == "" {
					local = orig
				}
				if local != "" {
					if vueLocals == nil {
						vueLocals = make(map[string]bool)
					}
					vueLocals[local] = true
				}
			}
		}
	}
	if len(vueLocals) == 0 {
		return
	}

	funcRanges := buildFuncRanges(result)
	seen := make(map[string]bool)
	walkNodes(root, func(n *sitter.Node) {
		nt := n.Type()
		if nt != "identifier" && nt != "shorthand_property_identifier" {
			return
		}
		name := n.Content(src)
		if !vueLocals[name] {
			return
		}
		if vueIdentInSkippedSubtree(n, root) {
			return
		}
		if nt == "identifier" && vueIdentNonValueOrDecl(n) {
			return
		}
		if vueIdentShadowed(n, root, name, src) {
			return
		}
		if byteAfterIdentStartsCall(src, int(n.EndByte())) {
			return
		}
		line := int(n.StartPoint().Row) + 1
		fromID := findEnclosingFunc(funcRanges, line)
		if fromID == "" {
			fromID = fileID
		}
		if fromID == "" {
			return
		}
		target := "unresolved::" + name
		dedupKey := fromID + "\x00" + name
		for _, e := range result.Edges {
			if e == nil || e.Kind != graph.EdgeReferences {
				continue
			}
			if e.From == fromID && e.FilePath == filePath && e.Line == line && e.To == target &&
				(e.Meta == nil || e.Meta["ref_context"] != "vue_import") {
				if e.Meta == nil {
					e.Meta = make(map[string]any, 2)
				}
				e.Meta["ref_context"] = "vue_import"
				e.Meta["template_name"] = name
				seen[dedupKey] = true
				return
			}
		}
		if seen[dedupKey] {
			return
		}
		seen[dedupKey] = true
		result.Edges = append(result.Edges, &graph.Edge{
			From:     fromID,
			To:       target,
			Kind:     graph.EdgeReferences,
			FilePath: filePath,
			Line:     line,
			Origin:   graph.OriginASTResolved,
			Meta:     map[string]any{"ref_context": "vue_import", "template_name": name},
		})
	})
}

func vueIdentInSkippedSubtree(n, root *sitter.Node) bool {
	for cur := n.Parent(); cur != nil && !cur.Equal(root); cur = cur.Parent() {
		switch cur.Type() {
		case "import_statement", "jsx_closing_element":
			return true
		case "variable_declarator":
			if declName := cur.ChildByFieldName("name"); declName != nil &&
				n.StartByte() >= declName.StartByte() && n.EndByte() <= declName.EndByte() {
				return true
			}
		case "required_parameter", "optional_parameter":
			if pat := cur.ChildByFieldName("pattern"); pat != nil &&
				n.StartByte() >= pat.StartByte() && n.EndByte() <= pat.EndByte() {
				return true
			}
		case "catch_clause":
			if param := cur.ChildByFieldName("parameter"); param != nil &&
				n.StartByte() >= param.StartByte() && n.EndByte() <= param.EndByte() {
				return true
			}
		}
	}
	return false
}

func vueIdentNonValueOrDecl(n *sitter.Node) bool {
	parent := n.Parent()
	if parent == nil {
		return false
	}
	switch parent.Type() {
	case "member_expression":
		return n.Equal(parent.ChildByFieldName("property"))
	case "pair":
		return n.Equal(parent.ChildByFieldName("key"))
	case "variable_declarator":
		return n.Equal(parent.ChildByFieldName("name"))
	case "jsx_attribute", "formal_parameters":
		return true
	case "required_parameter", "optional_parameter":
		return n.Equal(parent.ChildByFieldName("pattern")) || n.Equal(parent.ChildByFieldName("name"))
	case "catch_clause":
		return n.Equal(parent.ChildByFieldName("parameter"))
	case "type_alias_declaration", "interface_declaration", "class_declaration", "abstract_class_declaration":
		return n.Equal(parent.ChildByFieldName("name"))
	case "call_expression":
		if n.Equal(parent.ChildByFieldName("function")) {
			return true
		}
	}
	return fnRefIsCallableDeclName(n)
}

func vueIdentShadowed(n, root *sitter.Node, target string, src []byte) bool {
	patternBinds := func(pat *sitter.Node) bool {
		found := false
		visitJSPattern(pat, src, func(bound string) {
			if bound == target {
				found = true
			}
		})
		return found
	}
	declListBinds := func(decl *sitter.Node) bool {
		if decl == nil {
			return false
		}
		if decl.Type() == "export_statement" {
			decl = decl.ChildByFieldName("declaration")
			if decl == nil {
				return false
			}
		}
		switch decl.Type() {
		case "lexical_declaration", "variable_declaration":
			for i, nc := 0, int(decl.NamedChildCount()); i < nc; i++ {
				d := decl.NamedChild(i)
				if d != nil && d.Type() == "variable_declarator" && patternBinds(d.ChildByFieldName("name")) {
					return true
				}
			}
		case "function_declaration", "generator_function_declaration":
			if fnName := decl.ChildByFieldName("name"); fnName != nil && fnName.Content(src) == target {
				return true
			}
		}
		return false
	}

	for cur := n.Parent(); cur != nil && !cur.Equal(root); cur = cur.Parent() {
		switch cur.Type() {
		case "function_declaration", "generator_function_declaration",
			"function_expression", "function", "generator_function",
			"arrow_function", "method_definition":
			if patternBinds(cur.ChildByFieldName("parameters")) || patternBinds(cur.ChildByFieldName("parameter")) {
				return true
			}
			switch cur.Type() {
			case "function_expression", "function", "generator_function":
				if fnName := cur.ChildByFieldName("name"); fnName != nil && fnName.Content(src) == target {
					return true
				}
			}
		case "catch_clause":
			if patternBinds(cur.ChildByFieldName("parameter")) {
				return true
			}
		case "for_statement":
			if declListBinds(cur.ChildByFieldName("initializer")) {
				return true
			}
		case "for_in_statement":
			if patternBinds(cur.ChildByFieldName("left")) || declListBinds(cur.ChildByFieldName("left")) {
				return true
			}
		case "statement_block", "switch_body", "switch_case", "switch_default":
			for i, nc := 0, int(cur.NamedChildCount()); i < nc; i++ {
				if declListBinds(cur.NamedChild(i)) {
					return true
				}
			}
		}
	}
	return false
}
