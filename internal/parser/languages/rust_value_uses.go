package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Rust resolves use trees at the enclosing block or module, not file-wide.
// Cache each scope once, including declarations after the expression.
type rustValueUses struct {
	src         []byte
	scopes      map[rustVariantByteRange]*rustValueScope
	seen        map[string]bool
	consts      map[rustVariantFunction]string
	locals      map[rustVariantFunction]string
	types       map[rustVariantFunction]string
	members     map[string]bool
	blockConsts map[rustVariantByteRange]map[string]*sitter.Node
	result      *parser.ExtractionResult
}

type rustValueScope struct {
	rustStdModule
	outer *rustValueScope // blocks only; modules do not inherit imports
	globs string
}

// -1 is impossible, +1 is unconditional, 0 depends on the build. In
// particular, a feature predicate is not proof that an import is absent.
func rustValueCfg(expr string) int {
	expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(expr), ","))
	switch expr {
	case "false":
		return -1
	case "true":
		return 1
	}
	op, tail, ok := strings.Cut(expr, "(")
	if !ok || !strings.HasSuffix(tail, ")") {
		return 0
	}
	args := rustSplitTopLevel(strings.TrimSuffix(tail, ")"), ',')
	switch strings.TrimSpace(op) {
	case "not":
		if len(args) == 1 {
			return -rustValueCfg(args[0])
		}
	case "all", "any":
		want := 1
		if strings.TrimSpace(op) == "any" {
			want = -1
		}
		result := want
		for _, arg := range args {
			value := rustValueCfg(arg)
			if value == -want {
				return value
			}
			if value == 0 {
				result = 0
			}
		}
		return result
	}
	return 0
}

func rustInactiveValueUse(item *sitter.Node, src []byte) bool {
	for _, attr := range rustCollectAttributes(item) {
		name, args := rustAttributeNameAndArgs(attr.NamedChild(0), src)
		if name == "cfg" && rustValueCfg(args) < 0 {
			return true
		}
		if name == "cfg_attr" {
			parts := rustSplitTopLevel(args, ',')
			if len(parts) > 1 && rustValueCfg(parts[0]) > 0 {
				for _, part := range parts[1:] {
					if op, tail, ok := strings.Cut(part, "("); ok && strings.TrimSpace(op) == "cfg" && rustValueCfg(strings.TrimSuffix(tail, ")")) < 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

// Follow grouped use trees down to the leaves. Named bindings use the
// ordinary import rules; a wildcard contributes a module, never a name.
func (m *rustValueScope) collectUse(n *sitter.Node, prefix string, globs []string) []string {
	if n == nil {
		return globs
	}
	switch n.Type() {
	case "scoped_use_list":
		prefix += m.text(n.ChildByFieldName("path")) + "::"
		return m.collectUse(n.ChildByFieldName("list"), prefix, globs)
	case "use_list":
		for child := range n.NamedChildren() {
			globs = m.collectUse(child, prefix, globs)
		}
	case "use_wildcard":
		path := strings.TrimSuffix(prefix+m.text(n), "*")
		if strings.ContainsAny(path, " \t\r\n") {
			path = strings.Join(strings.Fields(path), "")
		}
		globs = append(globs, strings.TrimSuffix(path, "::"))
	default:
		m.addUse(n, prefix)
	}
	return globs
}

func (v *rustValueUses) scope(n *sitter.Node) *rustValueScope {
	for ; n != nil; n = n.Parent() {
		switch n.Type() {
		case "source_file", "block":
		case "declaration_list":
			if parent := n.Parent(); parent == nil || parent.Type() != "mod_item" {
				continue
			}
		default:
			continue
		}
		key := rustVariantByteRange{start: n.StartByte(), end: n.EndByte()}
		if m := v.scopes[key]; m != nil {
			return m
		}
		m := &rustValueScope{rustStdModule: rustStdModule{src: v.src, imports: make(map[string]string), decls: make(map[string]string)}}
		if n.Type() == "block" {
			m.outer = v.scope(n.Parent())
		}
		var globs []string
		for item := range n.NamedChildren() {
			switch item.Type() {
			case "use_declaration":
				if !rustInactiveValueUse(item, v.src) {
					globs = m.collectUse(item.ChildByFieldName("argument"), "", globs)
				}
			case "mod_item", "struct_item", "enum_item", "union_item", "type_item", "const_item", "static_item", "function_item":
				m.decls[m.text(item.ChildByFieldName("name"))] = item.Type()
			}
		}
		// An alias or local module naming the glob source may follow the use.
		prefixes := globs[:0]
		for _, path := range globs {
			if path = m.expand(path); path != "" {
				prefixes = append(prefixes, path+"::")
			}
		}
		m.globs = strings.Join(prefixes, " ")
		if v.scopes == nil {
			v.scopes = make(map[rustVariantByteRange]*rustValueScope)
		}
		v.scopes[key] = m
		return m
	}
	return nil
}

func (m *rustValueScope) expand(raw string) string {
	if strings.HasPrefix(raw, "::") {
		return raw
	}
	head, tail, qualified := strings.Cut(raw, "::")
	for ; m != nil; m = m.outer {
		if binding, imported := m.imports[head]; imported {
			if binding == "" || m.decls[head] != "" {
				return ""
			}
			if qualified {
				binding += "::" + tail
			}
			raw = binding
			if strings.ContainsAny(raw, " \t\r\n") {
				raw = strings.Join(strings.Fields(raw), "")
			}
			head, tail, qualified = strings.Cut(raw, "::")
		}
		if m.decls[head] != "" {
			if m.outer != nil {
				return "" // a block-local item cannot name a crate export
			}
			if m.decls[head] == "mod_item" {
				return "self::" + raw
			}
			return raw
		}
	}
	return raw
}

func (v *rustValueUses) path(n *sitter.Node, raw string) (string, string) {
	parent := n.Parent()
	m := v.scope(parent)
	if strings.Contains(raw, "::") {
		return m.expand(raw), ""
	}

	// Normalized paths have no whitespace. A space separates competing
	// prefixes, a newline separates lexical scopes (innermost first).
	var globs string
	for ; m != nil; m = m.outer {
		if _, named := m.imports[raw]; named || m.decls[raw] != "" {
			path := m.expand(raw)
			if globs == "" {
				return path, ""
			}
			if path != "" {
				globs += "\n" + path // explicit outer fallback, not a prefix
			}
			break
		}
		if m.globs != "" {
			if globs != "" {
				globs += "\n"
			}
			globs += m.globs
		}
	}
	if !strings.ContainsAny(globs, " \n") {
		return globs + raw, ""
	}
	return raw, globs
}

// Only expression operands can read a constant. In particular a declaration,
// pattern, path component, field label, or macro token isn't a read.
func rustValueOperand(n *sitter.Node) bool {
	p := n.Parent()
	if p == nil {
		return false
	}
	switch p.Type() {
	case "let_declaration", "let_condition", "const_item", "static_item", "field_initializer", "match_arm":
		value := p.ChildByFieldName("value")
		return value != nil && value.Equal(n)
	case "block", "arguments", "shorthand_field_initializer", "base_field_initializer", "expression_statement",
		"array_expression", "tuple_expression", "binary_expression", "unary_expression", "return_expression",
		"parenthesized_expression", "reference_expression", "field_expression", "index_expression", "range_expression",
		"type_cast_expression", "assignment_expression", "compound_assignment_expr", "if_expression", "while_expression",
		"match_expression", "try_expression", "closure_expression", "array_type", "break_expression":
		return true
	}
	return false
}

// Return true when this spelling belongs to a value, so the static-access
// fallback cannot also resolve its last segment to an unrelated type.
func (v *rustValueUses) emit(n *sitter.Node, kind graph.EdgeKind, owner string, line int) bool {
	if n.Type() == "scoped_identifier" && !rustValueOperand(n) {
		return false
	}
	raw := n.Content(v.src)
	if kind == graph.EdgeInstantiates {
		raw, _, _ = strings.Cut(raw, "<")
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "::")
		if raw == "Self" {
			return true
		}
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		raw = strings.Join(strings.Fields(raw), "")
	}
	// A function-local const is a real declaration node, but the file-wide
	// value-ref pass deliberately ignores block locals (a same-named
	// crate const must not win). The lexical ancestor chain decides here:
	// the innermost enclosing block declaring the name owns the read.
	if kind == graph.EdgeReferences && n.Type() == "identifier" && !strings.Contains(raw, "::") {
		if id, ok := v.localConstTarget(n, raw); ok {
			key := owner + "\x00local_read\x00" + id + "\x00" + strconv.Itoa(line)
			if v.seen != nil && !v.seen[key] {
				v.seen[key] = true
				v.result.Edges = append(v.result.Edges, &graph.Edge{
					From: owner, To: id, Kind: graph.EdgeReads,
					FilePath: v.result.Nodes[0].FilePath, Line: line, Origin: graph.OriginASTResolved,
				})
			}
			return true
		}
	}
	resolved, globs := v.path(n, raw)
	if resolved == "" {
		v.emitLocalType(n, raw, kind, owner, line)
		return true
	}
	if kind == graph.EdgeReferences {
		// Bare reads need an explicit import. Same-file reads have their
		// own value-ref pass. A Type::MEMBER still names its receiver type.
		// A glob import is an explicit import too: competing glob prefixes
		// travel in Meta and the resolver chooses between them.
		head, _, qualified := strings.Cut(resolved, "::")
		if globs == "" && (!qualified || isRustCapitalized(head) || head == "std" || head == "core" || head == "alloc") {
			return false
		}
		if head != "" && isRustPrimitive(head) {
			return true // u32::MAX is neither a crate lookup nor a type named MAX
		}
		if !isRustCapitalized(rustLastPathSegment(resolved)) {
			return false
		}
		if n.Type() == "identifier" && rustCallHasLocalBinding(n, raw, v.src) {
			return true
		}
	}
	file := v.result.Nodes[0].FilePath
	if owner == file {
		if item := findEnclosingRustContainer(n, "const_item"); item != nil {
			if v.consts == nil {
				v.consts = make(map[rustVariantFunction]string)
				for _, decl := range v.result.Nodes {
					if decl.Kind == graph.KindConstant {
						v.consts[rustVariantFunction{name: decl.Name, start: decl.StartLine, end: decl.EndLine}] = decl.ID
					}
				}
			}
			if name := item.ChildByFieldName("name"); name != nil {
				key := rustVariantFunction{name: name.Content(v.src), start: int(item.StartPoint().Row) + 1, end: int(item.EndPoint().Row) + 1}
				if id := v.consts[key]; id != "" {
					owner = id
				}
			}
		}
	}
	key := rustValueSite(owner, resolved, globs, line, kind)
	if !v.seen[key] {
		v.seen[key] = true
		below := resolved
		for strings.HasPrefix(below, "super::") {
			below = strings.TrimPrefix(below, "super::")
		}
		if _, _, shape := rustVariantPathShape(below); shape {
			parent, _, _ := splitRustLastPath(resolved)
			spelling, _, qualified := splitRustLastPath(raw)
			if !qualified {
				spelling = parent // a directly imported variant
			}
			v.emitParent(owner, spelling, parent, globs, line, "")
		}
		// Keep the spelling used at the site until binding. An imported alias
		// and its declaration can have different names; the path in Meta
		// carries the expanded import for the resolver.
		if resolved == raw {
			resolved = "" // use the path already in the unresolved target
		}
		meta := map[string]any{"rust_value_path": resolved}
		if globs != "" {
			meta["rust_value_globs"] = globs
		}
		v.result.Edges = append(v.result.Edges, &graph.Edge{
			From: owner, To: graph.UnresolvedMarker + raw, Kind: kind,
			FilePath: file, Line: line, Origin: graph.OriginASTResolved,
			Meta: meta,
		})
	}
	return true
}

// rustBlockLocalConstDecl returns the innermost enclosing block's
// const/static declaration of name, using cache for per-block indexes.
// Blocks are searched outward through nested fn items too: an item
// declared in a block is visible inside a nested fn item in the same
// block, so crossing function_item does not end the search. A mod_item
// does: a module is a new scope, and its items never see the enclosing
// block's declarations. Bindings inside the innermost function shadow
// separately (callers check rustCallHasLocalBinding); let and parameter
// bindings are not considered here.
func rustBlockLocalConstDecl(n *sitter.Node, name string, src []byte, cache map[rustVariantByteRange]map[string]*sitter.Node) *sitter.Node {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type() == "mod_item" {
			return nil
		}
		if p.Type() != "block" {
			continue
		}
		if decl := rustBlockConstDecls(p, src, cache)[name]; decl != nil {
			return decl
		}
	}
	return nil
}

// rustBlockConstDecls indexes one block's const/static declarations by
// name. The cache keeps long functions linear: without it every
// candidate read rescans every enclosing block's children.
func rustBlockConstDecls(block *sitter.Node, src []byte, cache map[rustVariantByteRange]map[string]*sitter.Node) map[string]*sitter.Node {
	key := rustVariantByteRange{start: block.StartByte(), end: block.EndByte()}
	if decls, ok := cache[key]; ok {
		return decls
	}
	decls := make(map[string]*sitter.Node)
	for item := range block.NamedChildren() {
		if item.Type() != "const_item" && item.Type() != "static_item" {
			continue
		}
		if nm := item.ChildByFieldName("name"); nm != nil {
			if name := nm.Content(src); decls[name] == nil {
				decls[name] = item
			}
		}
	}
	if cache != nil {
		cache[key] = decls
	}
	return decls
}

// localConstTarget returns the block-local const/static node that owns a
// bare read at n. A preceding let or parameter binding with the same
// name shadows the const.
func (v *rustValueUses) localConstTarget(n *sitter.Node, name string) (string, bool) {
	if rustCallHasLocalBinding(n, name, v.src) {
		return "", false
	}
	if v.blockConsts == nil {
		v.blockConsts = make(map[rustVariantByteRange]map[string]*sitter.Node)
	}
	item := rustBlockLocalConstDecl(n, name, v.src, v.blockConsts)
	if item == nil {
		return "", false
	}
	if v.locals == nil {
		v.locals = make(map[rustVariantFunction]string)
		for _, decl := range v.result.Nodes {
			if decl.Meta["rust_block_local"] != true {
				continue
			}
			if decl.Kind == graph.KindConstant || decl.Meta["decl"] == "static" {
				v.locals[rustVariantFunction{name: decl.Name, start: decl.StartLine, end: decl.EndLine}] = decl.ID
			}
		}
	}
	key := rustVariantFunction{name: name, start: int(item.StartPoint().Row) + 1, end: int(item.EndPoint().Row) + 1}
	id := v.locals[key]
	return id, id != ""
}

// emitLocalType links a use of a type that a block around it declares: the
// type itself, and the variant or constant the path names.
func (v *rustValueUses) emitLocalType(n *sitter.Node, raw string, kind graph.EdgeKind, owner string, line int) {
	head, member, qualified := strings.Cut(raw, "::")
	var item *sitter.Node
	for p := n.Parent(); p != nil && p.Type() != "mod_item" && item == nil; p = p.Parent() {
		if p.Type() != "block" || v.scope(p).decls[head] == "" {
			continue
		}
		for decl := range p.NamedChildren() {
			switch decl.Type() {
			case "struct_item", "enum_item", "union_item":
				if name := decl.ChildByFieldName("name"); name != nil && name.Content(v.src) == head {
					item = decl
				}
			}
		}
		if item == nil {
			return // an alias, a function or a module
		}
	}
	if item == nil {
		return
	}
	if v.types == nil {
		v.types = make(map[rustVariantFunction]string)
		v.members = make(map[string]bool)
		for _, decl := range v.result.Nodes {
			switch decl.Kind {
			case graph.KindType:
				v.types[rustVariantFunction{name: decl.Name, start: decl.StartLine, end: decl.EndLine}] = decl.ID
			case graph.KindVariable, graph.KindConstant:
				v.members[decl.ID] = true
			}
		}
	}
	id := v.types[rustVariantFunction{name: head, start: int(item.StartPoint().Row) + 1, end: int(item.EndPoint().Row) + 1}]
	if id == "" {
		return
	}
	targets := []string{id}
	if qualified && v.members[id+"."+member] {
		targets = append(targets, id+"."+member)
	}
	for _, to := range targets {
		key := owner + "\x00local_type\x00" + to + "\x00" + strconv.Itoa(line) + "\x00" + string(kind)
		if v.seen == nil || v.seen[key] {
			continue
		}
		v.seen[key] = true
		v.result.Edges = append(v.result.Edges, &graph.Edge{
			From: owner, To: to, Kind: kind,
			FilePath: v.result.Nodes[0].FilePath, Line: line, Origin: graph.OriginASTResolved,
		})
	}
}

func rustValueSite(owner, path, globs string, line int, kind graph.EdgeKind) string {
	return owner + "\x00" + path + "\x00" + globs + "\x00" + strconv.Itoa(line) + "\x00" + string(kind)
}

func (v *rustValueUses) emitParent(owner, spelling, path, globs string, line int, prefix string) {
	key := rustValueSite(owner, path, globs, line, graph.EdgeReferences)
	if v.seen[key] {
		return
	}
	v.seen[key] = true
	meta := map[string]any{"rust_value_path": path, "rust_type_reference": true, "ref_context": "static_access"}
	if globs != "" {
		meta["rust_value_globs"] = globs
	}
	v.result.Edges = append(v.result.Edges, &graph.Edge{
		From: owner, To: graph.UnresolvedMarker + prefix + spelling, Kind: graph.EdgeReferences,
		FilePath: v.result.Nodes[0].FilePath, Line: line, Origin: graph.OriginASTResolved, Meta: meta,
	})
}

type rustUseLeaf struct {
	path string
	node *sitter.Node
}

// emitUseReferences records an actual reference from the enclosing owner
// (the file node, or the enclosing function for a function-local use) to
// every capitalized leaf a use tree binds: types, enums, variants and
// constants, including grouped and aliased bindings. The full written
// path travels in Meta so the resolver walks modules instead of matching
// a bare name anywhere in the graph. Wildcards bind no specific name and
// emit nothing; lowercase leaves (functions, modules) are owned by the
// import and call passes.
func (v *rustValueUses) emitUseReferences(decl *sitter.Node, owner string) {
	if rustInactiveValueUse(decl, v.src) {
		return
	}
	file := v.result.Nodes[0].FilePath
	for _, leaf := range collectRustUseLeaves(decl.ChildByFieldName("argument"), "", v.src) {
		path := strings.Join(strings.Fields(leaf.path), "")
		last := rustLastPathSegment(path)
		if path == "" || !isRustCapitalized(last) || last == "Self" || strings.ContainsAny(path, "<>[]()") {
			continue
		}
		// std/core/alloc leaves can never bind to a graph type; emitting
		// them would leave a permanent unresolved row per leaf.
		if head, _, _ := strings.Cut(strings.TrimPrefix(path, "::"), "::"); head == "std" || head == "core" || head == "alloc" {
			continue
		}
		line := int(leaf.node.StartPoint().Row) + 1
		key := owner + "\x00use\x00" + path + "\x00" + strconv.Itoa(line)
		if v.seen != nil && v.seen[key] {
			continue
		}
		if v.seen != nil {
			v.seen[key] = true
		}
		v.result.Edges = append(v.result.Edges, &graph.Edge{
			From: owner, To: graph.UnresolvedMarker + path, Kind: graph.EdgeReferences,
			FilePath: file, Line: line, Origin: graph.OriginASTResolved,
			Meta: map[string]any{"rust_value_path": path, "ref_context": "use", "rust_type_reference": true},
		})
	}
}

func collectRustUseLeaves(n *sitter.Node, prefix string, src []byte) []rustUseLeaf {
	if n == nil {
		return nil
	}
	text := func(c *sitter.Node) string {
		if c == nil {
			return ""
		}
		return strings.TrimSpace(c.Content(src))
	}
	switch n.Type() {
	case "scoped_use_list":
		return collectRustUseLeaves(n.ChildByFieldName("list"), prefix+text(n.ChildByFieldName("path"))+"::", src)
	case "use_list":
		var out []rustUseLeaf
		for child := range n.NamedChildren() {
			out = append(out, collectRustUseLeaves(child, prefix, src)...)
		}
		return out
	case "use_wildcard":
		return nil
	case "use_as_clause":
		return []rustUseLeaf{{path: prefix + text(n.ChildByFieldName("path")), node: n}}
	case "identifier", "type_identifier", "scoped_identifier", "scoped_type_identifier":
		path := text(n)
		if path == "self" {
			path = strings.TrimSuffix(prefix, "::")
		} else {
			path = prefix + path
		}
		return []rustUseLeaf{{path: path, node: n}}
	default:
		path := text(n)
		if path == "self" {
			path = strings.TrimSuffix(prefix, "::")
		} else if path != "" {
			path = prefix + path
		}
		return []rustUseLeaf{{path: path, node: n}}
	}
}
