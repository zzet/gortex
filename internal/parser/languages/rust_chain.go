package languages

import (
	"slices"
	"strconv"
	"strings"
	"unicode"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Record only receiver operations, never paths inside call arguments.
// A fluent builder may have dozens of setters. Bound the total syntax we
// revisit per selector while retaining the entire chain or none of it.
func rustScopedCallChain(node *sitter.Node, src []byte) string {
	var hops []string
	tryNext := false
	for node != nil && len(hops) < 64 {
		switch node.Type() {
		case "identifier", "self":
			if len(hops) == 0 {
				return ""
			}
			term := node.Content(src)
			if tryNext {
				term += "?"
			}
			hops = append(hops, term)
		case "try_expression":
			tryNext = true
			node = rustInnerExpr(node)
			continue
		case "pointer_expression", "reference_expression", "parenthesized_expression":
			node = rustInnerExpr(node)
			continue
		case "unary_expression":
			if !rustHasToken(node, "*") {
				return ""
			}
			node = rustInnerExpr(node)
			continue
		case "field_expression":
			field := node.ChildByFieldName("field")
			if field == nil || field.Type() != "field_identifier" {
				return ""
			}
			term := field.Content(src) + "#field"
			if tryNext {
				term += "?"
				tryNext = false
			}
			hops = append(hops, term)
			node = node.ChildByFieldName("value")
			continue
		case "call_expression":
			fn := node.ChildByFieldName("function")
			if fn != nil && fn.Type() == "generic_function" {
				fn = fn.ChildByFieldName("function")
			}
			if fn == nil {
				return ""
			}
			switch fn.Type() {
			case "field_expression":
				field := fn.ChildByFieldName("field")
				if field == nil || field.Type() != "field_identifier" {
					return ""
				}
				term := field.Content(src)
				if tryNext {
					term += "?"
					tryNext = false
				}
				hops = append(hops, term)
				node = fn.ChildByFieldName("value")
				continue
			case "scoped_identifier":
				path, name := fn.ChildByFieldName("path"), fn.ChildByFieldName("name")
				if path == nil || name == nil {
					return ""
				}
				owner := strings.Join(strings.Fields(path.Content(src)), "")
				term := owner + "::" + name.Content(src)
				if !plainRustTypeName(rustLastPathSegment(owner)) {
					// An anchored module path names a free factory, not an impl.
					switch head, _, _ := strings.Cut(owner, "::"); head {
					case "crate", "self", "super":
						term += "()"
					default:
						return ""
					}
				}
				if tryNext {
					term += "?"
				}
				hops = append(hops, term)
			case "identifier":
				if rustCallHasLocalBinding(node, fn.Content(src), src) {
					return ""
				}
				term := fn.Content(src) + "()"
				if tryNext {
					term += "?"
				}
				hops = append(hops, term)
			default:
				return ""
			}
		default:
			return ""
		}
		slices.Reverse(hops)
		return strings.Join(hops, ".")
	}
	return ""
}

// Keep the full owner path and trait bounds for dispatch. The ordinary
// type-use canonicalizer intentionally discards this information.
func rustReceiverType(raw string) string {
	raw = strings.TrimSpace(raw)
	if rest, ref := strings.CutPrefix(raw, "&"); ref {
		raw = strings.TrimSpace(rest)
		if strings.HasPrefix(raw, "'") {
			if i := strings.IndexAny(raw, " \t\n"); i >= 0 {
				raw = strings.TrimSpace(raw[i:])
			}
		}
		raw = strings.TrimSpace(strings.TrimPrefix(raw, "mut "))
	}
	if strings.HasPrefix(raw, "dyn ") || strings.HasPrefix(raw, "impl ") {
		return raw
	}
	base, _, _ := strings.Cut(raw, "<")
	base = strings.TrimSpace(base)
	if normalizeRustTypeName(base) == "" || !plainRustTypeName(rustLastPathSegment(base)) {
		return ""
	}
	return base
}

// Self in an annotation denotes the concrete enclosing impl target, not a
// globally named type. Closures inherit a method's Self only until another
// function, impl or trait boundary.
func rustReceiverTypeInFunction(annotation, site *sitter.Node, src []byte) string {
	value := annotation
	for value != nil && value.Type() == "reference_type" {
		value = value.ChildByFieldName("type")
	}
	if value == nil || value.Content(src) != "Self" {
		return rustReceiverType(annotation.Content(src))
	}
	for n := site; n != nil; n = n.Parent() {
		switch n.Type() {
		case "impl_item", "trait_item":
			return ""
		case "function_item":
			parent := n.Parent()
			if parent == nil || parent.Type() != "declaration_list" {
				return ""
			}
			impl := parent.Parent()
			if impl == nil || impl.Type() != "impl_item" {
				return ""
			}
			// Method IDs can hang off a slice's element or a pointer's
			// pointee. That name is not evidence of the receiver's type.
			ty := impl.ChildByFieldName("type")
			for ty != nil && ty.Type() == "reference_type" {
				ty = ty.ChildByFieldName("type")
			}
			if ty != nil {
				switch ty.Type() {
				case "type_identifier", "scoped_type_identifier", "generic_type":
					return rustReceiverType(ty.Content(src))
				}
			}
			return ""
		}
	}
	return ""
}

type rustReceiverKey struct {
	block uint32
	name  string
}

type rustReceiverBindings struct {
	params       map[string]string
	fallible     map[string]string
	locals       map[rustReceiverKey][]*rustDeferredLet
	src          []byte
	moduleConsts rustModuleConstIndex
	blockConsts  map[rustVariantByteRange]map[string]*sitter.Node
	blockImports map[rustVariantByteRange]map[string]string
}

// A pattern shadows an outer binding only in the successful branch or
// loop body. In particular, following a field back to the scrutinee in
// `if let Value::Record { val: row, .. } = row` must find the outer row.
func rustPatternBodyContains(owner, site *sitter.Node) bool {
	field := "body"
	if owner.Type() == "if_expression" {
		field = "consequence"
	}
	body := owner.ChildByFieldName(field)
	return body != nil && body.StartByte() <= site.StartByte() && site.EndByte() <= body.EndByte()
}

// lookup returns either the declared value type or the calls that produced
// it. An untyped shadow must also stop the search for an outer binding.
func (b rustReceiverBindings) lookup(site *sitter.Node, name string) (typ, chain string, at *sitter.Node) {
	if name == "self" {
		return b.params[name], "", site
	}
	// No early return on empty locals/params: pattern bindings (match
	// arms, if-let, for loops) are a third source of receiver evidence.
	for n := site; n != nil; n = n.Parent() {
		switch n.Type() {
		case "block":
			bindings := b.locals[rustReceiverKey{n.StartByte(), name}]
			for i := len(bindings) - 1; i >= 0; i-- {
				l := bindings[i]
				if l.decl.EndByte() > site.StartByte() {
					continue
				}
				if l.typeRaw != "" || l.value == nil {
					return l.explicit, "", site
				}
				if l.part != "" {
					if chain := rustScopedCallChain(l.value, b.src); chain != "" {
						return "", chain + "." + l.part + "#field", l.value
					}
					return "", "", site
				}
				if t := b.fallible[name]; t != "" {
					return t, "", site
				}
				return inferTypeFromRustExpr(l.value, b.src), rustScopedCallChain(l.value, b.src), l.value
			}
		case "closure_expression":
			if params := n.ChildByFieldName("parameters"); params != nil {
				for param := range params.NamedChildren() {
					pattern := param
					if param.Type() == "parameter" {
						pattern = param.ChildByFieldName("pattern")
					}
					if !rustPatternBinds(pattern, name, b.src) {
						continue
					}
					// A destructured binding does not have the type of the
					// entire parameter. Only a simple typed name proves it.
					if pattern.Type() == "identifier" {
						if ty := param.ChildByFieldName("type"); ty != nil {
							return rustReceiverTypeInFunction(ty, n, b.src), "", site
						}
					}
					return "", "", site
				}
			}
		case "for_expression":
			if !rustPatternBodyContains(n, site) {
				continue
			}
			if p := n.ChildByFieldName("pattern"); p != nil && containsRustIdentifier(p.Content(b.src), name) {
				if typ := b.forElementReceiverType(site, n, name); typ != "" {
					return typ, "", site
				}
				return "", "", site
			}
		case "match_arm":
			if p := n.ChildByFieldName("pattern"); p != nil && containsRustIdentifier(p.Content(b.src), name) {
				if typ, chain, at, ok := b.patternBinding(site, p, rustMatchScrutinee(n), name); ok {
					return typ, chain, at
				}
				return "", "", site
			}
		case "if_expression", "while_expression":
			if cond := n.ChildByFieldName("condition"); cond != nil && cond.Type() == "let_condition" && rustPatternBodyContains(n, site) && rustPatternBinds(cond.ChildByFieldName("pattern"), name, b.src) {
				if typ, chain, at, ok := b.patternBinding(site, cond.ChildByFieldName("pattern"), rustLetValue(cond, b.src), name); ok {
					return typ, chain, at
				}
				return "", "", site
			}
		case "function_item":
			if typ, ok := b.params[name]; ok {
				return typ, "", site
			}
			return b.moduleConstType(site, name), "", site
		}
	}
	return "", "", site
}

// rustModuleConstIndex is keyed by name first: ordinary unresolved
// receivers need only a map miss, not an ancestor walk or a module scan.
// Populate it with the extractor's existing const/static declaration query.
type rustModuleConstIndex map[string]map[uint32]string

func (idx rustModuleConstIndex) add(item *sitter.Node, name string, src []byte) {
	module := item.Parent()
	if module == nil || (module.Type() != "source_file" &&
		(module.Type() != "declaration_list" || module.Parent() == nil || module.Parent().Type() != "mod_item")) {
		return
	}
	decls := idx[name]
	if decls == nil {
		decls = make(map[uint32]string)
		idx[name] = decls
	}
	key := module.StartByte()
	if _, duplicate := decls[key]; duplicate {
		decls[key] = ""
		return
	}
	decls[key] = ""
	if ty := item.ChildByFieldName("type"); ty != nil {
		decls[key] = rustReceiverType(ty.Content(src))
	}
}

// moduleConstType supplies receiver evidence only for a written const/static
// declaration in the callee's own module. Local bindings and local items
// take precedence; imported and conditional duplicate declarations stay open.
func (b rustReceiverBindings) moduleConstType(site *sitter.Node, name string) string {
	decls := b.moduleConsts[name]
	if len(decls) == 0 {
		return ""
	}
	module := rustModuleBody(site)
	if module == nil {
		return ""
	}
	typ := decls[module.StartByte()]
	if typ == "" || rustCallHasLocalBinding(site, name, b.src) ||
		rustBlockLocalConstDecl(site, name, b.src, b.blockConsts) != nil || b.blockImportShadows(site, name) {
		return ""
	}
	return typ
}

// Imports are items scoped to the entire block, including sites before the
// use statement and nested functions. A glob might supply this name too;
// without a proven binding, leave the receiver open instead of borrowing the
// module constant's type. Index each block once across all receiver sites.
func (b rustReceiverBindings) blockImportShadows(site *sitter.Node, name string) bool {
	for block := site.Parent(); block != nil; block = block.Parent() {
		if block.Type() == "mod_item" {
			break
		}
		if block.Type() != "block" {
			continue
		}
		key := rustVariantByteRange{start: block.StartByte(), end: block.EndByte()}
		imports, ok := b.blockImports[key]
		if !ok {
			m := rustStdModule{src: b.src, imports: make(map[string]string)}
			for item := range block.NamedChildren() {
				if item.Type() == "use_declaration" && !rustInactiveValueUse(item, b.src) {
					m.addUse(item.ChildByFieldName("argument"), "")
				}
			}
			imports = m.imports
			b.blockImports[key] = imports
		}
		if _, imported := imports[name]; imported {
			return true
		}
		if _, glob := imports[""]; glob {
			return true
		}
	}
	return false
}

func (b rustReceiverBindings) selector(c rustDeferredCall) map[string]any {
	if c.macroReceiverChain != "" {
		return map[string]any{"rust_recv_expr": c.macroReceiverChain, "rust_chain_root": c.macroChainRoot}
	}
	if c.macroReceiverType != "" {
		return map[string]any{"receiver_type": c.macroReceiverType}
	}
	// A direct struct literal is as strong as an annotated binding.
	// Preserve its module qualifier instead of guessing by the leaf name.
	if c.site != nil && c.site.Type() == "struct_expression" {
		if name := c.site.ChildByFieldName("name"); name != nil {
			if typ := rustReceiverType(name.Content(b.src)); typ != "" {
				return map[string]any{"receiver_type": typ}
			}
		}
	}
	chain, site := c.receiverChain, c.site
	var typ string
	if chain == "" {
		typ, chain, site = b.lookup(site, c.receiver)
		if chain == "" {
			if typ == "" {
				// A bare initializer may be a constant or variant. Only the
				// declaration can prove that it constructs a unit struct.
				if site != nil && site != c.site && site.Type() == "identifier" {
					if name := site.Content(b.src); plainRustTypeName(name) && !rustCallHasLocalBinding(site, name, b.src) {
						return map[string]any{"rust_recv_expr": name + "#unit"}
					}
				}
				return nil
			}
			return map[string]any{"receiver_type": typ}
		}
	}
	// Follow the root binding at its initializer, not at a later call that
	// might see a new binding of the same name.
	for depth := 0; depth < 64; depth++ {
		root, tail, _ := strings.Cut(chain, ".")
		if strings.Contains(root, "::") || strings.HasSuffix(strings.TrimSuffix(root, "?"), "()") {
			meta := map[string]any{"rust_recv_expr": chain}
			if typ != "" {
				meta["receiver_type"] = typ
			}
			return meta
		}
		owner, previous, at := b.lookup(site, root)
		if previous == "" {
			if owner == "" {
				return nil
			}
			return map[string]any{"rust_recv_expr": chain, "rust_chain_root": owner}
		}
		chain, site = previous+"."+tail, at
	}
	return nil
}

func plainRustTypeName(value string) bool {
	if value == "" {
		return false
	}
	for i, r := range value {
		if i == 0 && !unicode.IsUpper(r) {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

// rustTupleLets returns one binding for each plain name of a tuple pattern:
// `let (mut app, _) = open();`.
func rustTupleLets(decl, pattern *sitter.Node, typ string, value *sitter.Node, src []byte) []rustDeferredLet {
	types := rustTupleElems(typ)
	if value != nil && value.Type() != "tuple_expression" {
		value = rustStripExpr(value)
	}
	var lets []rustDeferredLet
	place := 0
	for i := range int(pattern.ChildCount()) {
		name := pattern.Child(i)
		if name.Type() == "," {
			place++
			continue
		}
		if name.Type() == "remaining_field_pattern" {
			break // the places behind `..` are unknown
		}
		if name.Type() == "mut_pattern" {
			name = name.NamedChild(int(name.NamedChildCount()) - 1)
		}
		if name == nil || name.Type() != "identifier" {
			continue
		}
		let := rustDeferredLet{decl: decl, name: name.Content(src), value: value, part: strconv.Itoa(place)}
		if place < len(types) {
			let.typeRaw, let.explicit = types[place], rustReceiverType(types[place])
		}
		if value != nil && value.Type() == "tuple_expression" {
			// `let (a, b) = (A::new(), B::new());`
			let.value, let.part = value.NamedChild(place), ""
		}
		lets = append(lets, let)
	}
	return lets
}
